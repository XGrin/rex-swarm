package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"rex-swarm/internal/adapter"
	"rex-swarm/internal/board"
	"rex-swarm/internal/git"
	"rex-swarm/internal/registry"
	"rex-swarm/internal/runtime"
	"rex-swarm/internal/runtime/rex"
	"rex-swarm/internal/task"
)

// terminals is what Core needs from the terminal runtime. Tests replace
// newTerminals with an in-memory runtime.
type terminals interface {
	runtime.Runtime
	runtime.Launcher
}

var newTerminals = func(bin string) terminals { return rex.New(bin) }

func gitErr(err error) error { return &board.Error{Code: board.IOError, Msg: err.Error()} }

func conflict(format string, args ...any) error {
	return &board.Error{Code: board.StateConflict, Msg: fmt.Sprintf(format, args...)}
}

// taskBranch is the branch every attempt of a task commits to (§12.2).
func taskBranch(sw *board.Swarm, id string) string { return "swarm/" + sw.ID + "/" + id }

// repoWorktreeKey scopes managed worktrees per repository path without
// colliding when two repositories share a basename.
func repoWorktreeKey(repo string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(repo)))
	return fmt.Sprintf("%s-%x", filepath.Base(repo), sum[:4])
}

func resolveDir(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return dir
}

// worktreePath places managed worktrees under ~/.swarm/worktrees/<repo>-<hash>/
// (or SWARM_WORKTREE_ROOT when set), keeping them out of the repository and
// its parent directory (such as Desktop). When neither env var is set it falls
// back to a sibling directory.
func (c *cli) worktreePath(sw *board.Swarm, member string) string {
	if root := c.getenv("SWARM_WORKTREE_ROOT"); root != "" {
		return filepath.Join(resolveDir(root), repoWorktreeKey(sw.Repo), sw.ID, member)
	}
	if home := c.homeDir(); home != "" {
		return filepath.Join(resolveDir(home), ".swarm", "worktrees", repoWorktreeKey(sw.Repo), sw.ID, member)
	}
	return filepath.Join(filepath.Dir(sw.Repo), filepath.Base(sw.Repo)+".swarm", sw.ID, member)
}

func logsDir(swarmDir, member string) string { return filepath.Join(swarmDir, "logs", member) }

// excludeFromGit adds the swarm directory to the repository's local exclude
// file when it lies inside the repository.
func excludeFromGit(repo, dir string) error {
	rel, err := filepath.Rel(repo, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}
	common, err := git.Repo{Dir: repo}.CommonDir()
	if err != nil {
		return gitErr(err)
	}
	path := filepath.Join(common, "info", "exclude")
	line := "/" + filepath.ToSlash(rel) + "/"
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return gitErr(err)
	}
	if slices.Contains(strings.Split(string(old), "\n"), line) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return gitErr(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return gitErr(err)
	}
	defer f.Close()
	if len(old) > 0 && !strings.HasSuffix(string(old), "\n") {
		line = "\n" + line
	}
	_, err = f.WriteString(line + "\n")
	return err
}

// workerTask is the one task member currently holds as a worker.
func workerTask(s *board.State, member string) (*board.Task, error) {
	var held []*board.Task
	for _, t := range sortedTasks(s) {
		if len(t.Attempts) == 0 || t.Attempts[len(t.Attempts)-1].Worker != member {
			continue
		}
		switch t.State {
		case board.Assigned, board.Running, board.ChangesRequested, board.Blocked:
			held = append(held, t)
		}
	}
	if len(held) != 1 {
		return nil, conflict("%s must hold exactly one active task to start as a worker, holds %d", member, len(held))
	}
	return held[0], nil
}

// Keep the worker's worktree available for rework, including after a review
// passes while the task is still waiting for integration.
func checkWorkerTaskSlot(s *board.State, task, worker string) error {
	for _, other := range sortedTasks(s) {
		if other.ID == task || len(other.Attempts) == 0 || other.Attempts[len(other.Attempts)-1].Worker != worker {
			continue
		}
		switch other.State {
		case board.Assigned, board.Running, board.ReviewPending, board.Reviewing, board.ChangesRequested, board.Blocked, board.Verified:
			return conflict("worker %s still holds task %s (%s); wait for integration or use another worker", worker, other.ID, other.State)
		}
	}
	return nil
}

// attemptBase is the commit the current attempt of t must build on.
func attemptBase(t *board.Task) string {
	if t.BaseStale {
		return t.RequiredBase
	}
	return t.Attempts[len(t.Attempts)-1].BaseCommit
}

func adaptersDir(c *cli) (string, error) {
	if d := c.getenv("SWARM_ADAPTERS"); d != "" {
		return d, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(exe), "..", "adapters"), nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func numericMemberID(id string) bool {
	return id != "" && strings.Trim(id, "0123456789") == ""
}

// windowLabel reserves bare numeric suffixes for wN/vN. The underscore
// distinguishes numeric member IDs and cannot begin a valid member ID.
func windowLabel(role, member string) string {
	var prefix string
	switch role {
	case board.RoleWorker:
		prefix = "w"
	case board.RoleVerifier:
		prefix = "v"
	default:
		return member
	}
	if suffix, ok := strings.CutPrefix(member, prefix); ok && numericMemberID(suffix) {
		return role + "@" + suffix
	}
	if numericMemberID(member) {
		return role + "@_" + member
	}
	return role + "@" + member
}

func memberWindow(s *board.State, role, member string) runtime.LaunchSpec {
	spec := runtime.LaunchSpec{Session: "swarm-" + s.Swarm.ID, Name: windowLabel(role, member)}
	if m := s.Members[member]; m != nil {
		spec.RegisteredBlock = m.BlockID
		if numericMemberID(member) && (role == board.RoleWorker || role == board.RoleVerifier) {
			spec.LegacyName = role + "@" + member
		}
	}
	return spec
}

// releaseBranchHolder detaches a stopped member's managed worktree from branch
// without modifying any working tree files, so a handed-off or reused worker
// can check out the task branch in its own worktree (A11).
func (c *cli) releaseBranchHolder(s *board.State, branch, targetPath string) error {
	sw := s.Swarm
	repo := git.Repo{Dir: sw.Repo}
	holder, err := repo.CheckedOut(branch)
	if err != nil {
		return gitErr(err)
	}
	if holder == "" || filepath.Clean(holder) == filepath.Clean(targetPath) {
		return nil
	}
	root := filepath.Dir(c.worktreePath(sw, integrationWorktree))
	if !insideDir(root, holder) {
		return conflict("branch %s is checked out in %s, outside this swarm's managed worktrees", branch, holder)
	}
	for _, m := range s.Members {
		if m.Worktree != "" && filepath.Clean(m.Worktree) == filepath.Clean(holder) && !m.Stopped {
			return conflict("branch %s is still checked out by active member %s in %s; stop %s first", branch, m.ID, holder, m.ID)
		}
	}
	for _, launch := range s.MemberLaunches {
		if filepath.Clean(launch.Worktree) == filepath.Clean(holder) {
			return conflict("branch %s is checked out in %s by an unresolved launch for %s", branch, holder, launch.Member)
		}
	}
	if err := (git.Repo{Dir: holder}).Detach("HEAD"); err != nil {
		return gitErr(err)
	}
	return nil
}

// ensureWorkerBranch switches an existing clean worker worktree to t's task
// branch when reusing an idle worker across tasks (§8.2). Dirty worktrees are
// never modified.
func (c *cli) ensureWorkerBranch(s *board.State, t *board.Task, wtPath string) error {
	branch := taskBranch(s.Swarm, t.ID)
	wt := git.Repo{Dir: wtPath}
	got, err := wt.CurrentBranch()
	if err != nil {
		return gitErr(err)
	}
	if got == branch {
		return nil
	}
	dirty, err := wt.Dirty(true)
	if err != nil {
		return gitErr(err)
	}
	if len(dirty) > 0 {
		return conflict("worktree %s is on %q with uncommitted changes (%s); commit or clean before switching to %s",
			wtPath, got, strings.Join(dirty, "; "), branch)
	}
	if err := c.releaseBranchHolder(s, branch, wtPath); err != nil {
		return err
	}
	if err := wt.SwitchBranch(branch, attemptBase(t)); err != nil {
		return gitErr(err)
	}
	return nil
}

// prepareWorktree creates or checks the managed worktree of a member.
func (c *cli) prepareWorktree(s *board.State, member, role string) (string, error) {
	sw := s.Swarm
	repo := git.Repo{Dir: sw.Repo}
	path := c.worktreePath(sw, member)
	switch role {
	case board.RoleWorker:
		t, err := workerTask(s, member)
		if err != nil {
			return "", err
		}
		branch := taskBranch(sw, t.ID)
		if exists(path) {
			if err := c.ensureWorkerBranch(s, t, path); err != nil {
				return "", err
			}
			return path, nil
		}
		if err := c.releaseBranchHolder(s, branch, path); err != nil {
			return "", err
		}
		if err := repo.AddWorktree(path, branch, attemptBase(t)); err != nil {
			return "", gitErr(err)
		}
	case board.RoleVerifier:
		if !exists(path) {
			if err := repo.AddDetachedWorktree(path, sw.BaseCommit); err != nil {
				return "", gitErr(err)
			}
		}
	case board.RoleCoordinator:
		// The coordinator reads the whole repository and writes no code, so
		// it runs in the main checkout under its reserved identity.
		if member != board.ActorCoordinator {
			return "", usageErr("the coordinator must be started as --member %s", board.ActorCoordinator)
		}
		return sw.Repo, nil
	default:
		return "", usageErr("--role must be worker, verifier or coordinator")
	}
	return path, nil
}

// launch starts a member's program in its Rex window or finds it already running.
// beforeLaunch, when non-nil, runs only if a new window is about to be launched.
func (c *cli) launch(s *board.State, identity, role, dir string, program []string, keepOpen bool, beforeLaunch func() error) (runtime.Terminal, error) {
	spec, err := c.launchSpec(s, identity, role, dir, program, keepOpen)
	if err != nil {
		return runtime.Terminal{}, err
	}
	rt := newTerminals(c.getenv("SWARM_REX_BIN"))
	ctx := context.Background()
	term, found, err := rt.Find(ctx, spec)
	if err != nil {
		return runtime.Terminal{}, &board.Error{Code: board.StateConflict, Msg: err.Error()}
	}
	if found {
		for _, m := range s.Members {
			if m.ID != identity && m.BlockID == term.Block {
				return runtime.Terminal{}, conflict("window %s holds a block registered to member %s", spec.Name, m.ID)
			}
		}
		return term, nil
	}
	if beforeLaunch != nil {
		if err := beforeLaunch(); err != nil {
			return runtime.Terminal{}, err
		}
	}
	if term, err = rt.Launch(ctx, spec); err != nil {
		return runtime.Terminal{}, &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	return term, nil
}

func (c *cli) launchSpec(s *board.State, identity, role, dir string, program []string, keepOpen bool) (runtime.LaunchSpec, error) {
	swarmDir, err := filepath.Abs(c.dir)
	if err != nil {
		return runtime.LaunchSpec{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return runtime.LaunchSpec{}, err
	}
	// env replaces itself with the program, so the registered pid is the
	// harness pid the Monitor later checks.
	cmd := []string{"env", "SWARM_DIR=" + swarmDir, "SWARM_MEMBER=" + identity, "PATH=" + filepath.Dir(exe) + string(os.PathListSeparator) + c.getenv("PATH")}
	if bin := c.getenv("SWARM_REX_BIN"); bin != "" {
		cmd = append(cmd, "SWARM_REX_BIN="+bin)
	}
	spec := memberWindow(s, role, identity)
	spec.Dir, spec.Command, spec.KeepOpen = dir, append(cmd, program...), keepOpen
	return spec, nil
}

// cmdMonitorStart runs the Monitor in its own window of the swarm session.
// The Monitor's lock keeps a second copy from running. When invoked by
// coordinator inside a Rex terminal running a configured harness and no active
// coordinator is registered yet, it automatically joins that terminal so the
// Monitor can wake it without requiring a separate step.
func cmdMonitorStart(c *cli, fs *flag.FlagSet, args []string) error {
	interval := fs.Duration("interval", 2*time.Second, "")
	rexInterval := fs.Duration("rex-interval", 5*time.Second, "")
	healthInterval := fs.Duration("health-interval", 30*time.Second, "")
	stallAfter := fs.Duration("stall-after", 60*time.Second, "")
	ackTimeout := fs.Duration("ack-timeout", 60*time.Second, "")
	noJoin := fs.Bool("no-join", false, "")
	coordAgent := fs.String("coordinator-agent", "", "")
	if err := parse(fs, args); err != nil {
		return err
	}
	if err := applyMonitorDefaults(c, fs, interval, rexInterval, healthInterval, stallAfter, ackTimeout); err != nil {
		return err
	}
	if *interval <= 0 || *rexInterval <= 0 || *healthInterval <= 0 || *stallAfter <= 0 || *ackTimeout <= 0 {
		return usageErr("--interval, --rex-interval, --health-interval, --stall-after and --ack-timeout must be positive")
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	if s.Swarm == nil {
		return conflict("swarm is not initialized")
	}
	var (
		joinedTerm  runtime.Terminal
		joinedAgent string
		joined      bool
	)
	if !*noJoin && c.getenv("SWARM_MEMBER") == board.ActorCoordinator && c.getenv("REX_BLOCK") != "" {
		existing := s.Members[board.ActorCoordinator]
		if existing == nil || existing.Stopped {
			if *coordAgent != "" {
				joinedTerm, joinedAgent, err = c.joinCoordinatorTerminal(store, s, *coordAgent)
				if err != nil {
					return err
				}
				joined = true
			} else {
				var note string
				joinedTerm, joinedAgent, joined, note = c.autoJoinCoordinator(store, s)
				if note != "" {
					fmt.Fprintln(c.eout, note)
				}
			}
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmdArgs := []string{exe, "monitor", "--interval", interval.String(), "--ack-timeout", ackTimeout.String()}
	set := visitedFlags(fs)
	if set["rex-interval"] {
		cmdArgs = append(cmdArgs, "--rex-interval", rexInterval.String())
	}
	if set["health-interval"] {
		cmdArgs = append(cmdArgs, "--health-interval", healthInterval.String())
	}
	if set["stall-after"] {
		cmdArgs = append(cmdArgs, "--stall-after", stallAfter.String())
	}
	unlock, err := lockMemberLaunch(store)
	if err != nil {
		return err
	}
	term, err := c.launch(s, board.ActorMonitor, board.ActorMonitor, s.Swarm.Repo, cmdArgs, true, nil)
	unlock()
	if err != nil {
		return err
	}
	if c.json {
		out := map[string]any{
			"ok":                 true,
			"session_id":         term.Session,
			"block_id":           term.Block,
			"pid":                term.PID,
			"coordinator_joined": joined,
		}
		if joined {
			out["coordinator_agent"] = joinedAgent
			out["coordinator_session_id"] = joinedTerm.Session
			out["coordinator_block_id"] = joinedTerm.Block
			out["coordinator_pid"] = joinedTerm.PID
		}
		c.print(out)
		return nil
	}
	if joined {
		fmt.Fprintf(c.out, "coordinator joined %s (agent %s, pid %d)\n", joinedTerm.Block, joinedAgent, joinedTerm.PID)
	}
	fmt.Fprintf(c.out, "monitor running in %s (pid %d)\n", term.Block, term.PID)
	return nil
}

// joinCoordinatorTerminal registers the caller's REX_BLOCK as coordinator.
// When agent is empty it detects the foreground program from Rex.
func (c *cli) joinCoordinatorTerminal(store *board.Store, s *board.State, agent string) (runtime.Terminal, string, error) {
	block := c.getenv("REX_BLOCK")
	if block == "" {
		return runtime.Terminal{}, "", usageErr("REX_BLOCK is not set; run this inside a Rex terminal")
	}
	term, err := newTerminals(c.getenv("SWARM_REX_BIN")).Locate(context.Background(), block)
	if err != nil {
		return runtime.Terminal{}, "", &board.Error{Code: board.StateConflict, Msg: err.Error()}
	}
	if agent == "" {
		agent = term.Program
		if agent == "" {
			return runtime.Terminal{}, "", usageErr("--agent is required (could not detect foreground program from Rex)")
		}
	}
	if cfg, err := c.snapshot(); err != nil {
		return runtime.Terminal{}, "", err
	} else if err := resolveCoordinatorAgent(c, cfg, agent); err != nil {
		return runtime.Terminal{}, "", err
	}
	if _, err := c.appendReq(store, board.Request{Type: "member_register"}, map[string]any{
		"member": board.ActorCoordinator, "role": board.RoleCoordinator, "agent": agent,
		"session_id": term.Session, "block_id": term.Block, "pid": term.PID, "worktree": s.Swarm.Repo,
	}, fmt.Sprintf("coordinator_join:%s:%d", term.Block, term.PID)); err != nil {
		return runtime.Terminal{}, "", err
	}
	return term, agent, nil
}

// autoJoinCoordinator registers REX_BLOCK during monitor start only when the
// foreground program is a configured harness adapter, avoiding registering a
// plain shell such as zsh. Non-harness terminals are skipped with a note.
func (c *cli) autoJoinCoordinator(store *board.Store, s *board.State) (runtime.Terminal, string, bool, string) {
	block := c.getenv("REX_BLOCK")
	term, err := newTerminals(c.getenv("SWARM_REX_BIN")).Locate(context.Background(), block)
	if err != nil {
		return runtime.Terminal{}, "", false, fmt.Sprintf("note: skipped auto coordinator join (%v); run swarm coordinator join or swarm member start --member coordinator --role coordinator --agent <agent>", err)
	}
	if term.Program == "" {
		return runtime.Terminal{}, "", false, "note: skipped auto coordinator join (could not detect foreground harness); run swarm coordinator join --agent <harness>"
	}
	adDir, err := adaptersDir(c)
	if err != nil {
		return runtime.Terminal{}, "", false, fmt.Sprintf("note: skipped auto coordinator join (%v)", err)
	}
	if _, err := adapter.Load(adDir, term.Program); err != nil {
		return runtime.Terminal{}, "", false, fmt.Sprintf("note: skipped auto coordinator join (foreground %q is not a configured harness); run swarm coordinator join --agent <harness> or start a dedicated coordinator", term.Program)
	}
	if cfg, err := c.snapshot(); err != nil {
		return runtime.Terminal{}, "", false, fmt.Sprintf("note: skipped auto coordinator join (%v)", err)
	} else if err := resolveCoordinatorAgent(c, cfg, term.Program); err != nil {
		return runtime.Terminal{}, "", false, fmt.Sprintf("note: skipped auto coordinator join (%v)", err)
	}
	if _, err := c.appendReq(store, board.Request{Type: "member_register"}, map[string]any{
		"member": board.ActorCoordinator, "role": board.RoleCoordinator, "agent": term.Program,
		"session_id": term.Session, "block_id": term.Block, "pid": term.PID, "worktree": s.Swarm.Repo,
	}, fmt.Sprintf("coordinator_join:%s:%d", term.Block, term.PID)); err != nil {
		return runtime.Terminal{}, "", false, fmt.Sprintf("note: skipped auto coordinator join (%v)", err)
	}
	return term, term.Program, true, ""
}

// cmdCoordinatorJoin registers the Rex terminal it runs in as the
// coordinator, so the session that set up the swarm is woken for its events.
// The registered pid is the program in front of that terminal: the harness
// whose tool runs this command.
func cmdCoordinatorJoin(c *cli, fs *flag.FlagSet, args []string) error {
	agent := fs.String("agent", "", "")
	if err := parse(fs, args); err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	if s.Swarm == nil {
		return conflict("swarm is not initialized")
	}
	block := c.getenv("REX_BLOCK")
	if block == "" {
		return usageErr("REX_BLOCK is not set; run this inside a Rex terminal")
	}
	term, err := newTerminals(c.getenv("SWARM_REX_BIN")).Locate(context.Background(), block)
	if err != nil {
		return &board.Error{Code: board.StateConflict, Msg: err.Error()}
	}
	resolved := *agent
	if resolved == "" {
		resolved = term.Program
		if resolved == "" {
			return usageErr("--agent is required (could not detect foreground program from Rex)")
		}
	}
	if cfg, err := c.snapshot(); err != nil {
		return err
	} else if err := resolveCoordinatorAgent(c, cfg, resolved); err != nil {
		return err
	}
	return c.submit(store, board.Request{Type: "member_register"}, map[string]any{
		"member": board.ActorCoordinator, "role": board.RoleCoordinator, "agent": resolved,
		"session_id": term.Session, "block_id": term.Block, "pid": term.PID, "worktree": s.Swarm.Repo,
	}, fmt.Sprintf("coordinator_join:%s:%d", term.Block, term.PID))
}

// cmdMemberStart prepares a member's worktree, starts its harness in a Rex
// window and registers it (§8.1). Running it again for a member whose
// harness is still running registers nothing new.
func cmdMemberStart(c *cli, fs *flag.FlagSet, args []string) error {
	member := fs.String("member", "", "")
	role := fs.String("role", "", "")
	agent := fs.String("agent", "", "")
	allowOverride := fs.Bool("allow-pool-override", false, "")
	retryLaunch := fs.Bool("retry-launch", false, "")
	reason := fs.String("reason", "", "")
	var extra []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, extra = args[:i], args[i+1:]
	}
	if err := parse(fs, args, "member", "role"); err != nil {
		return err
	}
	if !task.ValidID(*member) {
		return usageErr("invalid member id %q", *member)
	}
	switch *role {
	case board.RoleWorker, board.RoleVerifier, board.RoleCoordinator:
	default:
		return usageErr("--role must be worker, verifier or coordinator")
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	if s.Swarm == nil {
		return conflict("swarm is not initialized")
	}
	cfg, err := c.snapshot()
	if err != nil {
		return err
	}
	return c.startMember(store, *member, *role, *agent, *allowOverride, *retryLaunch, *reason, extra, cfg)
}

// startMember resolves the agent, prepares the member's worktree, launches its
// harness in the swarm's Rex session and registers it (§8.1). cmdMemberStart and
// the Monitor's rate-limit fallback share these steps so an automatic handoff
// cannot diverge from a manual start.
func (c *cli) startMember(store *board.Store, member, role, agentID string, allowOverride, retryLaunch bool,
	reason string, extra []string, cfg *registry.Config) error {
	actor, err := c.member()
	if err != nil {
		return err
	}
	if actor != board.ActorCoordinator && actor != board.ActorCore {
		return &board.Error{Code: board.Unauthorized, Msg: "member start requires coordinator or core"}
	}
	unlock, err := lockMemberLaunch(store)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := store.State()
	if err != nil {
		return err
	}
	if s.Swarm == nil {
		return conflict("swarm is not initialized")
	}
	dir, err := adaptersDir(c)
	if err != nil {
		return err
	}
	var assignedTask *board.Task
	if role == board.RoleWorker {
		t, err := workerTask(s, member)
		if err != nil {
			return err
		}
		assignedTask = t
	}
	if agentID == "" {
		if cfg != nil && assignedTask != nil && len(assignedTask.Attempts) > 0 {
			agentID = assignedTask.Attempts[len(assignedTask.Attempts)-1].Agent
		} else {
			return usageErr("--agent is required")
		}
	}
	if ev, err := c.replayedRequest(s, store, "member_register", "", func(ev *board.Event) bool {
		return matchesRegistration(ev, member, role, agentID)
	}); err != nil || ev != nil {
		if err != nil {
			return err
		}
		if current := s.Members[member]; current == nil || current.Stopped || current.RegisterEventID != ev.ID {
			return conflict("request %s already registered an earlier launch; use a new request ID", c.requestID)
		}
		c.printSubmit(board.Result{EventID: ev.ID, Duplicate: true}, nil, nil)
		return nil
	}
	var (
		ad       *adapter.Adapter
		regAgent *registry.Agent
	)
	if cfg != nil {
		if role == board.RoleCoordinator {
			if ag, ok := cfg.AgentByID(agentID); ok {
				regAgent = ag
				ad, err = adapter.Load(dir, ag.Harness)
			} else {
				ad, err = adapter.Load(dir, agentID)
			}
			if err != nil {
				return usageErr("%v", err)
			}
		} else {
			override := allowOverride
			overrideReason := reason
			if !override && assignedTask != nil && len(assignedTask.Attempts) > 0 && assignedTask.Attempts[len(assignedTask.Attempts)-1].Agent == agentID {
				// The worker's agent was already authorized and recorded on assign/handoff.
				override = true
				overrideReason = "authorized on assign"
			}
			regAgent, err = checkAgentPolicy(cfg, s, member, role, agentID, "", override, overrideReason)
			if err != nil {
				return err
			}
			ad, err = adapter.Load(dir, regAgent.Harness)
			if err != nil {
				return usageErr("%v", err)
			}
		}
	} else {
		ad, err = adapter.Load(dir, agentID)
		if err != nil {
			return usageErr("%v", err)
		}
	}
	swarmDir, err := filepath.Abs(c.dir)
	if err != nil {
		return err
	}
	cmdArgs := slices.Clone(ad.Launch.Command)
	var beforeLaunch func() error
	var expandedAgentArgs []string
	if regAgent != nil {
		if regAgent.Model != "" {
			settingsPath := filepath.Join(swarmDir, "artifacts", "settings-"+member+".json")
			modelArgs, settingsJSON, err := ad.ModelLaunch(regAgent.Model, settingsPath)
			if err != nil {
				return usageErr("%v", err)
			}
			if len(settingsJSON) > 0 {
				beforeLaunch = func() error {
					return writeSettingsFile(settingsPath, settingsJSON)
				}
			}
			cmdArgs = append(cmdArgs, modelArgs...)
		}
		expandedAgentArgs = registry.ExpandArgs(regAgent.Args, swarmDir)
	}
	if role != board.RoleCoordinator {
		if dirArgs := ad.SwarmDirLaunch(swarmDir); len(dirArgs) > 0 &&
			!slices.Contains(expandedAgentArgs, swarmDir) && !slices.Contains(extra, swarmDir) {
			cmdArgs = append(cmdArgs, dirArgs...)
		}
	}
	cmdArgs = append(cmdArgs, expandedAgentArgs...)
	cmdArgs = append(cmdArgs, extra...)
	launch := board.MemberLaunch{Member: member, Role: role, Agent: agentID, Reason: reason, Generation: 1}
	if m := s.Members[member]; m != nil {
		launch.Generation = m.Generation + 1
	}
	if assignedTask != nil {
		launch.Task, launch.Epoch = assignedTask.ID, assignedTask.Epoch
	}
	return c.launchMember(store, s, launch, cmdArgs, ad.Launch.KeepOpen, retryLaunch, beforeLaunch)
}

// checkWorkerCommit applies the Git conditions of T5 to the commit a worker
// submits and returns its full id and changed files.
func checkWorkerCommit(s *board.State, t *board.Task, commit, base string) (string, []string, error) {
	cur := t.Attempts[len(t.Attempts)-1]
	mem := s.Members[cur.Worker]
	if mem == nil || mem.Worktree == "" {
		return "", nil, conflict("%s has no managed worktree; start it with swarm member start", cur.Worker)
	}
	wt := git.Repo{Dir: mem.Worktree}
	head, err := wt.Commit(commit)
	if err != nil {
		return "", nil, usageErr("unknown commit %q in %s", commit, mem.Worktree)
	}
	branch := taskBranch(s.Swarm, t.ID)
	tip, err := wt.Branch(branch)
	if err != nil {
		return "", nil, gitErr(err)
	}
	if tip != head {
		return "", nil, conflict("%s is not the tip of %s (%s)", head, branch, tip)
	}
	dirty, err := wt.Dirty(true)
	if err != nil {
		return "", nil, gitErr(err)
	}
	if len(dirty) > 0 {
		return "", nil, conflict("worktree %s has uncommitted changes: %s", mem.Worktree, strings.Join(dirty, "; "))
	}
	ok, err := wt.IsAncestor(base, head)
	if err != nil {
		return "", nil, gitErr(err)
	}
	if !ok {
		return "", nil, &board.Error{Code: board.StaleBase, Msg: fmt.Sprintf("%s is not based on %s", head, base)}
	}
	files, err := wt.ChangedFiles(base, head)
	if err != nil {
		return "", nil, gitErr(err)
	}
	if len(t.Spec.Paths) > 0 {
		for _, f := range files {
			if !task.MatchPath(t.Spec.Paths, f) {
				return "", nil, usageErr("%s changes %s, outside the task paths %v", head, f, t.Spec.Paths)
			}
		}
	}
	return head, files, nil
}

// reviewTree returns the worktree of a registered verifier.
func reviewTree(s *board.State, verifier string) (git.Repo, error) {
	mem := s.Members[verifier]
	if mem == nil || mem.Role != board.RoleVerifier || mem.Worktree == "" {
		return git.Repo{}, conflict("%s is not a verifier with a managed worktree; start it with swarm member start", verifier)
	}
	return git.Repo{Dir: mem.Worktree}, nil
}

// prepareReview checks out the evidence commit in the verifier's worktree.
func prepareReview(s *board.State, verifier, head string) error {
	if s.MemberLaunches[verifier] != nil {
		return conflict("verifier %s has an unresolved launch", verifier)
	}
	wt, err := reviewTree(s, verifier)
	if err != nil {
		return err
	}
	dirty, err := wt.Dirty(false)
	if err != nil {
		return gitErr(err)
	}
	if len(dirty) > 0 {
		return conflict("review worktree has modified files: %s (in %s)", strings.Join(dirty, "; "), wt.Dir)
	}
	if err := wt.Detach(head); err != nil {
		return gitErr(err)
	}
	return nil
}

// checkReviewed confirms the verifier tested the evidence commit unchanged.
func checkReviewed(s *board.State, verifier, head string) error {
	wt, err := reviewTree(s, verifier)
	if err != nil {
		return err
	}
	got, err := wt.Head()
	if err != nil {
		return gitErr(err)
	}
	if got != head {
		return conflict("review worktree is at %s, not the evidence commit %s", got, head)
	}
	dirty, err := wt.Dirty(false)
	if err != nil {
		return gitErr(err)
	}
	if len(dirty) > 0 {
		return conflict("review worktree has modified files: %s", strings.Join(dirty, "; "))
	}
	return nil
}
