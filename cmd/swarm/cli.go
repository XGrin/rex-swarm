package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/git"
	"rex-swarm/internal/monitor"
	"rex-swarm/internal/registry"
	"rex-swarm/internal/sidebar/tui"
	"rex-swarm/internal/task"
)

// Exit codes are part of the CLI contract (appendix B).
var exitCodes = map[board.Code]int{
	board.InvalidArgument: 2,
	board.Unauthorized:    3,
	board.StaleEpoch:      4,
	board.StaleEvidence:   4,
	board.StaleBase:       4,
	board.StateConflict:   5,
	board.LockTimeout:     6,
	board.IOError:         7,
	board.BoardCorrupt:    8,
}

type cli struct {
	getenv    func(string) string
	out, eout io.Writer
	json      bool
	dir       string
	requestID string
}

type command struct {
	usage string
	run   func(c *cli, fs *flag.FlagSet, args []string) error
}

var commands map[string]command

func init() {
	commands = map[string]command{
		"init":                 {"init --goal G --base REV --target BRANCH --test CMD [--repo DIR] [--registry FILE]", cmdInit},
		"doctor":               {"doctor [--registry FILE] [--repo DIR]", cmdDoctor},
		"registry":             {"registry [--registry FILE] [--repo DIR]", cmdRegistry},
		"task create":          {"task create --task T --spec FILE", cmdTaskCreate},
		"task update":          {"task update --task T [--spec FILE] [--max-rework N --max-handoffs N --max-restarts N]", cmdTaskUpdate},
		"task start":           {"task start --task T", cmdTaskStart},
		"assign":               {"assign --task T --worker W --agent ID --base REV|integration [--fallback A,B] [--auto-rework=false] [--allow-pool-override] [--reason R]", cmdAssign},
		"evidence":             {"evidence --task T --commit REV --file FILE", cmdEvidence},
		"review assign":        {"review assign --task T --verifier V", cmdReviewAssign},
		"review start":         {"review start --task T", cmdReviewStart},
		"review handoff":       {"review handoff --task T --reason R", cmdReviewHandoff},
		"verdict":              {"verdict --evidence N --result pass|changes --file FILE [--log PATH] [--ref N]", cmdVerdict},
		"question":             {"question --body-file FILE [--task T] [--blocking]", cmdQuestion},
		"answer":               {"answer --question N --body-file FILE", cmdAnswer},
		"post":                 {"post --body-file FILE [--task T] [--to M,N]", cmdPost},
		"block":                {"block --task T --reason R", cmdBlock},
		"resume":               {"resume --task T | --member M   (no flags: resume scheduling)", cmdResume},
		"pause":                {"pause --member M", cmdPause},
		"member register":      {"member register --member M --role worker|verifier|coordinator --agent ID --block B [--session S] --pid N", cmdMemberRegister},
		"coordinator join":     {"coordinator join [--agent ID|HARNESS]", cmdCoordinatorJoin},
		"member start":         {"member start --member M --role worker|verifier|coordinator [--agent ID|HARNESS] [--allow-pool-override --reason R] [--retry-launch] [-- HARNESS_ARGS...]", cmdMemberStart},
		"member launch-cancel": {"member launch-cancel --member M", cmdMemberLaunchCancel},
		"member stop":          {"member stop --member M [--reason R]", cmdMemberStop},
		"inbox":                {"inbox --delivery N [--full]", cmdInbox},
		"ack":                  {"ack --delivery N", cmdAck},
		"delivery expire":      {"delivery expire --delivery N --reason R", cmdDeliveryExpire},
		"delivery retry":       {"delivery retry --delivery N", cmdDeliveryRetry},
		"monitor":              {"monitor [--interval 2s] [--rex-interval 5s] [--health-interval 30s] [--stall-after 60s] [--ack-timeout 60s] [--once]", cmdMonitor},
		"monitor start":        {"monitor start [--interval 2s] [--rex-interval 5s] [--health-interval 30s] [--stall-after 60s] [--ack-timeout 60s] [--no-join] [--coordinator-agent ID|HARNESS]", cmdMonitorStart},
		"handoff":              {"handoff --task T --worker W --agent ID --base SHA [--allow-pool-override] [--reason R]", cmdHandoff},
		"restart":              {"restart --task T --reason R", cmdRestart},
		"integrate":            {"integrate --task T", cmdIntegrate},
		"gate":                 {"gate", cmdGate},
		"approve":              {"approve --commit REV   (SWARM_MEMBER=user)", cmdApprove},
		"merge":                {"merge --commit REV", cmdMerge},
		"invalidate":           {"invalidate --task T --mode review|rework --reason R", cmdInvalidate},
		"cancel":               {"cancel [--task T] [--reason R]", cmdCancel},
		"fail":                 {"fail [--task T] --reason R", cmdFail},
		"stop":                 {"stop", cmdStop},
		"teardown":             {"teardown", cmdTeardown},
		"board":                {"board [--after N] [--task T]", cmdBoard},
		"status":               {"status", cmdStatus},
		"sidebar":              {"sidebar", cmdSidebar},
		"sidebar view":         {"sidebar view [--view board|members|graph]", cmdSidebarView},
	}
}

func run(args []string, getenv func(string) string, out, eout io.Writer) int {
	c := &cli{getenv: getenv, out: out, eout: eout, dir: getenv("SWARM_DIR")}
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		printUsage(out)
		return 0
	}
	for len(args) > 0 && strings.HasPrefix(args[0], "--") {
		switch {
		case args[0] == "--json":
			c.json = true
			args = args[1:]
		case (args[0] == "--swarm" || args[0] == "--request-id") && len(args) > 1:
			if args[0] == "--swarm" {
				c.dir = args[1]
			} else {
				c.requestID = args[1]
			}
			args = args[2:]
		default:
			return c.fail(&board.Error{Code: board.InvalidArgument, Msg: "unknown global option " + args[0]})
		}
	}
	name, rest := "", args
	if len(args) >= 2 {
		if _, ok := commands[args[0]+" "+args[1]]; ok {
			name, rest = args[0]+" "+args[1], args[2:]
		}
	}
	if name == "" && len(args) >= 1 {
		if _, ok := commands[args[0]]; ok {
			name, rest = args[0], args[1:]
		}
	}
	if name == "" {
		printUsage(eout)
		return 2
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(eout)
	if err := commands[name].run(c, fs, rest); err != nil {
		var se *silentExit
		if errors.As(err, &se) {
			return exitCodes[se.code]
		}
		return c.fail(err)
	}
	return 0
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: swarm [--swarm DIR] [--json] [--request-id ID] COMMAND")
	names := make([]string, 0, len(commands))
	for name := range commands {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintln(w, "  swarm "+commands[name].usage)
	}
}

func (c *cli) fail(err error) int {
	var be *board.Error
	if !errors.As(err, &be) {
		be = &board.Error{Code: board.InvalidArgument, Msg: err.Error()}
	}
	if c.json {
		c.print(map[string]any{"ok": false, "code": be.Code, "message": be.Msg})
	} else {
		fmt.Fprintln(c.eout, "swarm:", be.Error())
	}
	return exitCodes[be.Code]
}

func (c *cli) print(v any) {
	enc := json.NewEncoder(c.out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func usageErr(format string, args ...any) error {
	return &board.Error{Code: board.InvalidArgument, Msg: fmt.Sprintf(format, args...)}
}

func parse(fs *flag.FlagSet, args []string, required ...string) error {
	if err := fs.Parse(args); err != nil {
		return usageErr("%v", err)
	}
	if fs.NArg() > 0 {
		return usageErr("unexpected argument %q", fs.Arg(0))
	}
	for _, name := range required {
		if fs.Lookup(name).Value.String() == "" {
			return usageErr("--%s is required", name)
		}
	}
	return nil
}

// member is the caller's identity. It comes from the launch environment, never
// from a flag, so an agent cannot claim another role on the command line.
func (c *cli) member() (string, error) {
	m := c.getenv("SWARM_MEMBER")
	if m == "" {
		return "", &board.Error{Code: board.Unauthorized, Msg: "SWARM_MEMBER is not set"}
	}
	return m, nil
}

func (c *cli) open() (*board.Store, error) {
	if c.dir == "" {
		return nil, usageErr("no swarm selected; pass --swarm DIR or set SWARM_DIR")
	}
	return board.Open(c.dir)
}

func (c *cli) state() (*board.Store, *board.State, error) {
	st, err := c.open()
	if err != nil {
		return nil, nil, err
	}
	s, err := st.State()
	return st, s, err
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "req-" + hex.EncodeToString(b)
}

// submit sends one request. stableID is used as the idempotency key when the
// caller did not pass --request-id; empty means a random key.
func (c *cli) submit(store *board.Store, req board.Request, data any, stableID string) error {
	res, err := c.appendReq(store, req, data, stableID)
	if err != nil {
		return err
	}
	c.printSubmit(res, nil, nil)
	return nil
}

func (c *cli) appendReq(store *board.Store, req board.Request, data any, stableID string) (board.Result, error) {
	from, err := c.member()
	if err != nil {
		return board.Result{}, err
	}
	req.From = from
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			return board.Result{}, usageErr("encode data: %v", err)
		}
		req.Data = raw
	}
	switch {
	case c.requestID != "":
		req.RequestID = c.requestID
	case stableID != "":
		// Scoped by sender so another member's attempt is judged on its own
		// merits instead of colliding with an existing key.
		req.RequestID = from + ":" + stableID
	default:
		req.RequestID = randomID()
	}
	return store.Append(req)
}

func (c *cli) printSubmit(res board.Result, warnings []string, extra map[string]any) {
	if c.json {
		out := map[string]any{"ok": true, "event_id": res.EventID, "duplicate": res.Duplicate, "snapshot_stale": res.SnapshotStale}
		if len(warnings) > 0 {
			out["warnings"] = warnings
		}
		for k, v := range extra {
			out[k] = v
		}
		c.print(out)
		return
	}
	for _, w := range warnings {
		fmt.Fprintf(c.eout, "swarm: warning: %s\n", w)
	}
	msg := fmt.Sprintf("event %d", res.EventID)
	if res.Duplicate {
		msg += " (already committed)"
	}
	if res.SnapshotStale {
		msg += " (committed; snapshot will be rebuilt on next read)"
	}
	fmt.Fprintln(c.out, msg)
}

func readFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, usageErr("read %s: %v", path, err)
	}
	return b, nil
}

func readJSON(path string, v any) error {
	b, err := readFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return usageErr("%s is not valid JSON: %v", path, err)
	}
	return nil
}

func findTask(s *board.State, id string) (*board.Task, error) {
	t, ok := s.Tasks[id]
	if !ok {
		return nil, usageErr("unknown task %s", id)
	}
	return t, nil
}

// resolveBase turns a revision into the full commit id in the swarm's
// repository; "integration" names the current integration head.
func resolveBase(s *board.State, rev string) (string, error) {
	if s.Swarm == nil {
		return "", conflict("swarm is not initialized")
	}
	if rev == "integration" {
		return s.Swarm.IntegrationHead, nil
	}
	full, err := git.Repo{Dir: s.Swarm.Repo}.Commit(rev)
	if err != nil {
		return "", usageErr("unknown base %q", rev)
	}
	return full, nil
}

// checkDepsInBase requires the base of a task to contain the integrated
// commit of every dependency, so the worker builds on them (§12.3).
func checkDepsInBase(s *board.State, id, base string) error {
	t, ok := s.Tasks[id]
	if !ok {
		return nil
	}
	repo := git.Repo{Dir: s.Swarm.Repo}
	for _, dep := range t.Spec.Deps() {
		d := s.Tasks[dep]
		if d == nil || d.IntegrationCommit == "" {
			continue
		}
		ok, err := repo.IsAncestor(d.IntegrationCommit, base)
		if err != nil {
			return gitErr(err)
		}
		if !ok {
			return &board.Error{Code: board.StaleBase, Msg: fmt.Sprintf("base %s does not contain %s of dependency %s; use --base integration", base, d.IntegrationCommit, dep)}
		}
	}
	return nil
}

func cmdInit(c *cli, fs *flag.FlagSet, args []string) error {
	goal := fs.String("goal", "", "")
	base := fs.String("base", "", "")
	target := fs.String("target", "", "")
	rework := fs.Int("max-rework", 3, "")
	handoffs := fs.Int("max-handoffs", 2, "")
	restarts := fs.Int("max-restarts", 2, "")
	repoDir := fs.String("repo", ".", "")
	test := fs.String("test", "", "")
	regPath := fs.String("registry", "", "")
	if err := parse(fs, args, "goal", "base", "target", "test"); err != nil {
		return err
	}
	set := visitedFlags(fs)
	if c.dir == "" {
		return usageErr("no swarm selected; pass --swarm DIR or set SWARM_DIR")
	}
	from, err := c.member()
	if err != nil {
		return err
	}
	if from != board.ActorCoordinator {
		return &board.Error{Code: board.Unauthorized, Msg: from + " may not send init"}
	}
	dir, err := filepath.Abs(c.dir)
	if err != nil {
		return err
	}
	swarmID := filepath.Base(dir)
	if !task.ValidID(swarmID) {
		return usageErr("invalid swarm id %q", swarmID)
	}
	repo, err := git.TopLevel(*repoDir)
	if err != nil {
		return usageErr("%s is not inside a Git repository", *repoDir)
	}
	baseCommit, err := git.Repo{Dir: repo}.Commit(*base)
	if err != nil {
		return usageErr("unknown base %q", *base)
	}
	adDir, err := adaptersDir(c)
	if err != nil {
		return err
	}
	loaded, err := registry.Discover(*regPath, repo, c.homeDir(), adDir)
	if err != nil {
		return discoverErr(err)
	}
	if loaded != nil {
		if !set["max-rework"] && loaded.Config.Limits.MaxRework != nil {
			*rework = *loaded.Config.Limits.MaxRework
		}
		if !set["max-handoffs"] && loaded.Config.Limits.MaxHandoffs != nil {
			*handoffs = *loaded.Config.Limits.MaxHandoffs
		}
		if !set["max-restarts"] && loaded.Config.Limits.MaxRestarts != nil {
			*restarts = *loaded.Config.Limits.MaxRestarts
		}
	}
	if *rework < 0 || *handoffs < 0 || *restarts < 0 {
		return usageErr("limits must not be negative")
	}
	store, err := board.Create(dir)
	if err != nil {
		return err
	}
	rollback := func() {
		_ = os.Remove(filepath.Join(dir, "board.jsonl"))
		_ = os.Remove(registry.SnapshotPath(dir))
	}
	// Git reports the repository with symlinks resolved (/private/var on
	// macOS), so compare it with the resolved swarm directory.
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		rollback()
		return err
	}
	if err := excludeFromGit(repo, resolved); err != nil {
		rollback()
		return err
	}
	if loaded != nil {
		if err := registry.WriteSnapshot(dir, loaded.Raw); err != nil {
			rollback()
			return &board.Error{Code: board.IOError, Msg: "write registry snapshot: " + err.Error()}
		}
	}
	// The directory name is the swarm id; it names branches and worktrees.
	res, err := c.appendReq(store, board.Request{Type: "init"}, map[string]any{
		"swarm_id": swarmID, "repo": repo,
		"goal": *goal, "base_commit": baseCommit, "target_branch": *target, "test_command": *test,
		"limits": board.Limits{MaxRework: *rework, MaxHandoffs: *handoffs, MaxRestarts: *restarts},
	}, "init")
	if err != nil {
		rollback()
		return err
	}
	var warnings []string
	var extra map[string]any
	if loaded != nil {
		warnings = loaded.Warnings
		extra = map[string]any{"registry_source": loaded.Source}
	}
	c.printSubmit(res, warnings, extra)
	if !c.json && loaded != nil {
		fmt.Fprintf(c.out, "registry: %s\n", loaded.Source)
	}
	return nil
}

func cmdTaskCreate(c *cli, fs *flag.FlagSet, args []string) error {
	id := fs.String("task", "", "")
	specPath := fs.String("spec", "", "")
	if err := parse(fs, args, "task", "spec"); err != nil {
		return err
	}
	var spec json.RawMessage
	if err := readJSON(*specPath, &spec); err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	return c.submit(store, board.Request{Type: "task_create", Task: *id}, map[string]any{"spec": spec}, "task_create:"+*id)
}

func cmdTaskUpdate(c *cli, fs *flag.FlagSet, args []string) error {
	id := fs.String("task", "", "")
	specPath := fs.String("spec", "", "")
	rework := fs.String("max-rework", "", "")
	handoffs := fs.String("max-handoffs", "", "")
	restarts := fs.String("max-restarts", "", "")
	if err := parse(fs, args, "task"); err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	t, err := findTask(s, *id)
	if err != nil {
		return err
	}
	data := map[string]any{}
	if *specPath != "" {
		var spec json.RawMessage
		if err := readJSON(*specPath, &spec); err != nil {
			return err
		}
		data["spec"] = spec
	}
	if *rework != "" || *handoffs != "" || *restarts != "" {
		l := t.Limits
		for _, f := range []struct {
			v   string
			dst *int
		}{{*rework, &l.MaxRework}, {*handoffs, &l.MaxHandoffs}, {*restarts, &l.MaxRestarts}} {
			if f.v == "" {
				continue
			}
			n, err := strconv.Atoi(f.v)
			if err != nil {
				return usageErr("limit %q is not a number", f.v)
			}
			*f.dst = n
		}
		data["limits"] = l
	}
	return c.submit(store, board.Request{Type: "task_update", Task: *id}, data, "")
}

func cmdTaskStart(c *cli, fs *flag.FlagSet, args []string) error {
	id := fs.String("task", "", "")
	if err := parse(fs, args, "task"); err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	t, err := findTask(s, *id)
	if err != nil {
		return err
	}
	attempt := 0
	if len(t.Attempts) > 0 {
		attempt = t.Attempts[len(t.Attempts)-1].No
	}
	if me, err := c.member(); err == nil && t.State == board.Assigned && len(t.Attempts) > 0 && t.Attempts[len(t.Attempts)-1].Worker == me {
		if s.MemberLaunches[me] != nil {
			return conflict("member %s has an unresolved launch", me)
		}
		if m := s.Members[me]; m != nil && m.Worktree != "" && exists(m.Worktree) {
			if err := c.ensureWorkerBranch(s, t, m.Worktree); err != nil {
				return err
			}
		}
	}
	return c.submit(store, board.Request{Type: "task_start", Task: *id, Attempt: attempt},
		map[string]any{"assignment_epoch": t.Epoch, "spec_version": t.SpecVersion},
		fmt.Sprintf("task_start:%s:%d", *id, t.Epoch))
}

func assignFlags(fs *flag.FlagSet) (task, worker, agent, base, reason *string) {
	return fs.String("task", "", ""), fs.String("worker", "", ""), fs.String("agent", "", ""), fs.String("base", "", ""), fs.String("reason", "", "")
}

func cmdAssign(c *cli, fs *flag.FlagSet, args []string) error {
	id, worker, agent, base, reason := assignFlags(fs)
	fallback := fs.String("fallback", "", "")
	auto := fs.Bool("auto-rework", true, "")
	allowOverride := fs.Bool("allow-pool-override", false, "")
	if err := parse(fs, args, "task", "worker", "agent", "base"); err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	baseCommit, err := resolveBase(s, *base)
	if err != nil {
		return err
	}
	if err := checkDepsInBase(s, *id, baseCommit); err != nil {
		return err
	}
	if err := checkWorkerTaskSlot(s, *id, *worker); err != nil {
		return err
	}
	var fb []string
	if *fallback != "" {
		fb = strings.Split(*fallback, ",")
	}
	if cfg, err := c.snapshot(); err != nil {
		return err
	} else if cfg != nil {
		if _, err := checkAgentPolicy(cfg, s, *worker, board.RoleWorker, *agent, "", *allowOverride, *reason); err != nil {
			return err
		}
		for _, f := range fb {
			if _, ok := cfg.AgentByID(f); !ok {
				return usageErr("fallback agent %q is not defined in registry.yaml", f)
			}
		}
	}
	return c.submit(store, board.Request{Type: "assign", Task: *id}, map[string]any{
		"worker": *worker, "agent": *agent, "base_commit": baseCommit,
		"fallback_agents": fb, "auto_rework": *auto, "reason": *reason,
	}, "")
}

func cmdEvidence(c *cli, fs *flag.FlagSet, args []string) error {
	id := fs.String("task", "", "")
	commit := fs.String("commit", "", "")
	file := fs.String("file", "", "")
	if err := parse(fs, args, "task", "commit", "file"); err != nil {
		return err
	}
	var data map[string]any
	if err := readJSON(*file, &data); err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	t, err := findTask(s, *id)
	if err != nil {
		return err
	}
	if len(t.Attempts) == 0 {
		return &board.Error{Code: board.StateConflict, Msg: "task " + *id + " has no attempt"}
	}
	cur := t.Attempts[len(t.Attempts)-1]
	base, ok := data["base_commit"].(string)
	if !ok {
		base = attemptBase(t)
	}
	head, files, err := checkWorkerCommit(s, t, *commit, base)
	if err != nil {
		return err
	}
	data["base_commit"] = base
	data["head_commit"] = head
	data["changed_files"] = files
	data["assignment_epoch"] = t.Epoch
	data["spec_version"] = t.SpecVersion
	return c.submit(store, board.Request{Type: "evidence", Task: *id, Attempt: cur.No}, data,
		fmt.Sprintf("evidence:%s:%d:%d:%s", *id, cur.No, t.Epoch, head))
}

func currentEvidence(s *board.State, id string) (*board.Task, error) {
	t, err := findTask(s, id)
	if err != nil {
		return nil, err
	}
	if t.Evidence == nil {
		return nil, &board.Error{Code: board.StateConflict, Msg: "task " + id + " has no evidence"}
	}
	return t, nil
}

func cmdReviewAssign(c *cli, fs *flag.FlagSet, args []string) error {
	id := fs.String("task", "", "")
	verifier := fs.String("verifier", "", "")
	if err := parse(fs, args, "task", "verifier"); err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	return c.assignReview(context.Background(), store, *id, board.ReviewAssignment{Verifier: *verifier})
}

func cmdReviewStart(c *cli, fs *flag.FlagSet, args []string) error {
	id := fs.String("task", "", "")
	if err := parse(fs, args, "task"); err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	t, err := currentEvidence(s, *id)
	if err != nil {
		return err
	}
	if t.Review == nil {
		return &board.Error{Code: board.Unauthorized, Msg: "task " + *id + " has no assigned verifier"}
	}
	me, err := c.member()
	if err != nil {
		return err
	}
	requestID, reviewID := c.reviewCommandID(s, t, me, "review_start")
	data := map[string]any{"evidence_id": t.Evidence.ID}
	if reviewID != 0 {
		data["review_id"] = reviewID
	}
	return c.submit(store, board.Request{Type: "review_start", Task: *id}, data, requestID)
}

func reasonCommand(typ string, actorReq bool) func(c *cli, fs *flag.FlagSet, args []string) error {
	return func(c *cli, fs *flag.FlagSet, args []string) error {
		id := fs.String("task", "", "")
		reason := fs.String("reason", "", "")
		required := []string{"task"}
		if actorReq {
			required = append(required, "reason")
		}
		if err := parse(fs, args, required...); err != nil {
			return err
		}
		store, err := c.open()
		if err != nil {
			return err
		}
		var data any
		if *reason != "" {
			data = map[string]any{"reason": *reason}
		}
		return c.submit(store, board.Request{Type: typ, Task: *id}, data, "")
	}
}

var (
	cmdReviewHandoff = reasonCommand("review_handoff", true)
	cmdBlock         = reasonCommand("block", true)
	cmdTaskResume    = reasonCommand("resume", false)
)

func cmdVerdict(c *cli, fs *flag.FlagSet, args []string) error {
	evID := fs.Int64("evidence", 0, "")
	result := fs.String("result", "", "")
	file := fs.String("file", "", "")
	logPath := fs.String("log", "", "")
	ref := fs.Int64("ref", 0, "")
	if err := parse(fs, args, "result", "file"); err != nil {
		return err
	}
	if *evID == 0 {
		return usageErr("--evidence is required")
	}
	body, err := readFile(*file)
	if err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	var t *board.Task
	for _, cand := range s.Tasks {
		if cand.Evidence != nil && cand.Evidence.ID == *evID {
			t = cand
		}
	}
	if t == nil {
		return &board.Error{Code: board.StaleEvidence, Msg: fmt.Sprintf("evidence %d is not current for any task", *evID)}
	}
	me, err := c.member()
	if err != nil {
		return err
	}
	if t.Review == nil || t.Review.Verifier != me {
		return &board.Error{Code: board.Unauthorized, Msg: fmt.Sprintf("%s is not the assigned verifier of %s", me, t.ID)}
	}
	if err := checkReviewed(s, me, t.Evidence.HeadCommit); err != nil {
		return err
	}
	req := board.Request{Type: "verdict", Task: t.ID, Attempt: t.Evidence.Attempt, Body: string(body), Refs: []int64{*evID}}
	if *ref != 0 {
		req.Refs = append(req.Refs, *ref)
	}
	requestID, reviewID := c.reviewCommandID(s, t, me, "verdict")
	data := map[string]any{
		"evidence_id": *evID, "assignment_epoch": t.Evidence.Epoch, "spec_version": t.Evidence.SpecVersion,
		"head_commit": t.Evidence.HeadCommit, "result": *result, "log": *logPath,
	}
	if reviewID != 0 {
		data["review_id"] = reviewID
	}
	return c.submit(store, req, data, requestID)
}

func cmdQuestion(c *cli, fs *flag.FlagSet, args []string) error {
	id := fs.String("task", "", "")
	file := fs.String("body-file", "", "")
	blocking := fs.Bool("blocking", false, "")
	if err := parse(fs, args, "body-file"); err != nil {
		return err
	}
	body, err := readFile(*file)
	if err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	return c.submit(store, board.Request{Type: "question", Task: *id, Body: string(body)}, map[string]any{"blocking": *blocking}, "")
}

func cmdAnswer(c *cli, fs *flag.FlagSet, args []string) error {
	q := fs.Int64("question", 0, "")
	file := fs.String("body-file", "", "")
	if err := parse(fs, args, "body-file"); err != nil {
		return err
	}
	if *q == 0 {
		return usageErr("--question is required")
	}
	body, err := readFile(*file)
	if err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	return c.submit(store, board.Request{Type: "answer", Body: string(body), Refs: []int64{*q}},
		map[string]any{"question_id": *q}, fmt.Sprintf("answer:%d", *q))
}

func cmdPost(c *cli, fs *flag.FlagSet, args []string) error {
	id := fs.String("task", "", "")
	file := fs.String("body-file", "", "")
	to := fs.String("to", "", "")
	if err := parse(fs, args, "body-file"); err != nil {
		return err
	}
	body, err := readFile(*file)
	if err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	var recipients []string
	if *to != "" {
		recipients = strings.Split(*to, ",")
	}
	return c.submit(store, board.Request{Type: "note", Task: *id, Body: string(body), To: recipients}, nil, "")
}

func cmdHandoff(c *cli, fs *flag.FlagSet, args []string) error {
	id, worker, agent, base, reason := assignFlags(fs)
	allowOverride := fs.Bool("allow-pool-override", false, "")
	if err := parse(fs, args, "task", "worker", "agent", "base"); err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	baseCommit, err := resolveBase(s, *base)
	if err != nil {
		return err
	}
	if err := checkDepsInBase(s, *id, baseCommit); err != nil {
		return err
	}
	if err := checkWorkerTaskSlot(s, *id, *worker); err != nil {
		return err
	}
	if cfg, err := c.snapshot(); err != nil {
		return err
	} else if cfg != nil {
		if _, err := checkAgentPolicy(cfg, s, *worker, board.RoleWorker, *agent, *id, *allowOverride, *reason); err != nil {
			return err
		}
	}
	return c.handoff(store, s, *id, *worker, *agent, baseCommit, *reason)
}

func cmdInvalidate(c *cli, fs *flag.FlagSet, args []string) error {
	id := fs.String("task", "", "")
	mode := fs.String("mode", "", "")
	reason := fs.String("reason", "", "")
	if err := parse(fs, args, "task", "mode", "reason"); err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	return c.submit(store, board.Request{Type: "invalidate", Task: *id}, map[string]any{"mode": *mode, "reason": *reason}, "")
}

func terminalCommand(typ string, reasonRequired bool) func(c *cli, fs *flag.FlagSet, args []string) error {
	return func(c *cli, fs *flag.FlagSet, args []string) error {
		id := fs.String("task", "", "")
		reason := fs.String("reason", "", "")
		var required []string
		if reasonRequired {
			required = []string{"reason"}
		}
		if err := parse(fs, args, required...); err != nil {
			return err
		}
		store, err := c.open()
		if err != nil {
			return err
		}
		return c.submit(store, board.Request{Type: typ, Task: *id, Body: *reason}, nil, "")
	}
}

var (
	cmdCancel = terminalCommand("cancel", false)
	cmdFail   = terminalCommand("fail", true)
)

func cmdBoard(c *cli, fs *flag.FlagSet, args []string) error {
	after := fs.Int64("after", 0, "")
	id := fs.String("task", "", "")
	if err := parse(fs, args); err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	events, err := store.Events(*after)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(c.out)
	for _, ev := range events {
		if *id != "" && ev.Task != *id {
			continue
		}
		if err := enc.Encode(ev); err != nil {
			return err
		}
	}
	return nil
}

func cmdStatus(c *cli, fs *flag.FlagSet, args []string) error {
	if err := parse(fs, args); err != nil {
		return err
	}
	_, s, err := c.state()
	if err != nil {
		return err
	}
	if c.json {
		c.print(s)
		return nil
	}
	fmt.Fprintf(c.out, "phase %s, last event %d\n", s.Phase, s.LastEventID)
	writeTasks(c.out, s)
	if len(s.Members) > 0 {
		fmt.Fprintln(c.out, "members")
		writeMembers(c.out, s)
	}
	return nil
}

func sortedTasks(s *board.State) []*board.Task {
	out := make([]*board.Task, 0, len(s.Tasks))
	for _, t := range s.Tasks {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func sortedMembers(s *board.State) []*board.Member {
	out := make([]*board.Member, 0, len(s.Members))
	for _, m := range s.Members {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// writeTasks prints one line per task: state, current worker and rework use.
func writeTasks(w io.Writer, s *board.State) {
	for _, t := range sortedTasks(s) {
		worker := "-"
		if len(t.Attempts) > 0 {
			worker = t.Attempts[len(t.Attempts)-1].Worker
		}
		line := fmt.Sprintf("  %-12s %-18s %-12s rework %d/%d", t.ID, t.State, worker, t.ReworkCount, t.Limits.MaxRework)
		if t.Reason != "" {
			line += "  (" + tui.Summarize(t.Reason) + ")"
		}
		fmt.Fprintln(w, tui.Plain(line))
	}
}

// writeMembers prints one line per member with its runtime state and the
// deliveries it has not acknowledged yet.
func writeMembers(w io.Writer, s *board.State) {
	for _, m := range sortedMembers(s) {
		open := 0
		for _, d := range s.MemberDeliveries(m.ID) {
			switch d.State {
			case board.DeliveryPending, board.DeliveryIntent, board.DeliverySent, board.DeliveryUncertain:
				open++
			}
		}
		line := fmt.Sprintf("  %-12s %-11s %-8s %-18s Unacknowledged deliveries: %d", m.ID, m.Role, m.Agent, m.RuntimeState, open)
		if m.Paused {
			line += "  (paused)"
		}
		if m.Stopped {
			line += "  (stopped)"
		}
		fmt.Fprintln(w, tui.Plain(line))
	}
}

func cmdResume(c *cli, fs *flag.FlagSet, args []string) error {
	if len(args) >= 1 && strings.HasPrefix(strings.TrimLeft(args[0], "-"), "member") {
		return memberCommand("member_resume")(c, fs, args)
	}
	if len(args) == 0 {
		return cmdSwarmResume(c, fs, args)
	}
	return cmdTaskResume(c, fs, args)
}

var cmdPause = memberCommand("member_pause")

func memberCommand(typ string) func(c *cli, fs *flag.FlagSet, args []string) error {
	return func(c *cli, fs *flag.FlagSet, args []string) error {
		member := fs.String("member", "", "")
		if err := parse(fs, args, "member"); err != nil {
			return err
		}
		store, err := c.open()
		if err != nil {
			return err
		}
		return c.submit(store, board.Request{Type: typ}, map[string]any{"member": *member}, "")
	}
}

func cmdMemberRegister(c *cli, fs *flag.FlagSet, args []string) error {
	member := fs.String("member", "", "")
	role := fs.String("role", "", "")
	agent := fs.String("agent", "", "")
	block := fs.String("block", "", "")
	session := fs.String("session", "", "")
	pid := fs.Int("pid", 0, "")
	if err := parse(fs, args, "member", "role", "agent", "block"); err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	return c.submit(store, board.Request{Type: "member_register"}, map[string]any{
		"member": *member, "role": *role, "agent": *agent, "block_id": *block, "session_id": *session, "pid": *pid,
	}, "")
}

func cmdMemberStop(c *cli, fs *flag.FlagSet, args []string) error {
	member := fs.String("member", "", "")
	reason := fs.String("reason", "", "")
	if err := parse(fs, args, "member"); err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	return c.submit(store, board.Request{Type: "member_stop"}, map[string]any{"member": *member, "reason": *reason}, "")
}

func deliveryFlag(fs *flag.FlagSet, args []string, required ...string) (int64, error) {
	id := fs.Int64("delivery", 0, "")
	if err := parse(fs, args, required...); err != nil {
		return 0, err
	}
	if *id == 0 {
		return 0, usageErr("--delivery is required")
	}
	return *id, nil
}

// coordinatorTaskSummary is the compact task view returned to the coordinator
// by default in `swarm inbox`, omitting full task specs that the coordinator
// wrote itself. Pass `--full` to include full specs.
type coordinatorTaskSummary struct {
	ID                string          `json:"id"`
	State             string          `json:"state"`
	Reason            string          `json:"reason,omitempty"`
	SpecVersion       int             `json:"spec_version"`
	DependsOn         []string        `json:"depends_on,omitempty"`
	Worker            string          `json:"worker,omitempty"`
	Agent             string          `json:"agent,omitempty"`
	ReworkCount       int             `json:"rework_count"`
	HandoffCount      int             `json:"handoff_count"`
	RestartCount      int             `json:"restart_count"`
	Evidence          *board.Evidence `json:"evidence,omitempty"`
	Review            *board.Review   `json:"review,omitempty"`
	AcceptedCommit    string          `json:"accepted_commit,omitempty"`
	IntegrationCommit string          `json:"integration_commit,omitempty"`
	BaseStale         bool            `json:"base_stale,omitempty"`
}

func summarizeTask(t *board.Task) coordinatorTaskSummary {
	sum := coordinatorTaskSummary{
		ID:                t.ID,
		State:             t.State,
		Reason:            t.Reason,
		SpecVersion:       t.SpecVersion,
		DependsOn:         t.Spec.Deps(),
		ReworkCount:       t.ReworkCount,
		HandoffCount:      t.HandoffCount,
		RestartCount:      t.RestartCount,
		Evidence:          t.Evidence,
		Review:            t.Review,
		AcceptedCommit:    t.AcceptedCommit,
		IntegrationCommit: t.IntegrationCommit,
		BaseStale:         t.BaseStale,
	}
	if len(t.Attempts) > 0 {
		cur := t.Attempts[len(t.Attempts)-1]
		sum.Worker = cur.Worker
		sum.Agent = cur.Agent
	}
	return sum
}

// cmdInbox returns what a woken member needs: the messages of the delivery,
// its current tasks with their briefs, and its unanswered questions. It does
// not acknowledge the delivery. For the coordinator, tasks omit full specs by
// default and repeat wakeups within the same generation use a compact prompt
// without repeating the registry unless --full is passed.
func cmdInbox(c *cli, fs *flag.FlagSet, args []string) error {
	idFlag := fs.Int64("delivery", 0, "")
	full := fs.Bool("full", false, "")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *idFlag == 0 {
		return usageErr("--delivery is required")
	}
	id := *idFlag
	me, err := c.member()
	if err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	d, ok := s.Deliveries[id]
	if !ok {
		return usageErr("unknown delivery %d", id)
	}
	if d.Member != me {
		return &board.Error{Code: board.Unauthorized, Msg: fmt.Sprintf("delivery %d is addressed to %s", id, d.Member)}
	}
	events, err := store.Events(0)
	if err != nil {
		return err
	}
	var messages []board.Event
	for _, ev := range events {
		for _, src := range d.Sources {
			if ev.ID == src {
				messages = append(messages, ev)
			}
		}
	}
	repeat := false
	for _, prev := range s.MemberDeliveries(me) {
		if prev.ID != d.ID && prev.State == board.DeliveryAcked {
			repeat = true
			break
		}
	}
	var tasksField any
	if me == board.ActorCoordinator && !*full {
		var summaries []coordinatorTaskSummary
		for _, t := range sortedTasks(s) {
			if t.State != board.Cancelled && t.State != board.Failed {
				summaries = append(summaries, summarizeTask(t))
			}
		}
		tasksField = summaries
	} else {
		var tasks []*board.Task
		for _, t := range sortedTasks(s) {
			worker := len(t.Attempts) > 0 && t.Attempts[len(t.Attempts)-1].Worker == me
			verifier := t.Review != nil && t.Review.Verifier == me
			if (worker || verifier || me == board.ActorCoordinator) && t.State != board.Cancelled && t.State != board.Failed {
				tasks = append(tasks, t)
			}
		}
		tasksField = tasks
	}
	var questions []*board.Question
	for _, q := range s.Questions {
		if q.From == me && q.AnswerID == 0 {
			questions = append(questions, q)
		}
	}
	sort.Slice(questions, func(i, j int) bool { return questions[i].ID < questions[j].ID })
	out := map[string]any{"delivery": d, "messages": messages, "tasks": tasksField, "open_questions": questions}
	if m := s.Members[me]; m != nil {
		dir, err := filepath.Abs(c.dir)
		if err != nil {
			return err
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if me == board.ActorCoordinator && repeat && !*full {
			out["role_prompt"] = compactCoordinatorPrompt(id, logsDir(dir, me), exe)
		} else {
			out["role_prompt"] = rolePrompt(s, m, id, logsDir(dir, me), exe)
		}
		out["worktree"] = m.Worktree
		if m.Role == board.RoleVerifier {
			if reviews := verifierInboxReviews(s, me, events); len(reviews) > 0 {
				out["reviews"] = reviews
			}
		}
	}
	if me == board.ActorCoordinator && (!repeat || *full) {
		if cfg, err := c.snapshot(); err != nil {
			return err
		} else if cfg != nil {
			out["registry"] = cfg
		}
	}
	c.print(out)
	return nil
}

func cmdAck(c *cli, fs *flag.FlagSet, args []string) error {
	id, err := deliveryFlag(fs, args)
	if err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	return c.submit(store, board.Request{Type: "ack"}, map[string]any{"delivery_id": id}, fmt.Sprintf("ack:%d", id))
}

func cmdDeliveryExpire(c *cli, fs *flag.FlagSet, args []string) error {
	reason := fs.String("reason", "", "")
	id, err := deliveryFlag(fs, args, "reason")
	if err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	return c.submit(store, board.Request{Type: "delivery_expire"}, map[string]any{"delivery_id": id, "reason": *reason}, "")
}

func cmdMonitor(c *cli, fs *flag.FlagSet, args []string) error {
	interval := fs.Duration("interval", 2*time.Second, "")
	rexInterval := fs.Duration("rex-interval", 5*time.Second, "")
	healthInterval := fs.Duration("health-interval", 30*time.Second, "")
	stallAfter := fs.Duration("stall-after", 60*time.Second, "")
	ackTimeout := fs.Duration("ack-timeout", 60*time.Second, "")
	once := fs.Bool("once", false, "")
	if err := parse(fs, args); err != nil {
		return err
	}
	if err := applyMonitorDefaults(c, fs, interval, rexInterval, healthInterval, stallAfter, ackTimeout); err != nil {
		return err
	}
	if *interval <= 0 || *rexInterval <= 0 || *healthInterval <= 0 || *stallAfter <= 0 || *ackTimeout <= 0 {
		return usageErr("--interval, --rex-interval, --health-interval, --stall-after and --ack-timeout must be positive")
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cfg, err := c.snapshot()
	if err != nil {
		return err
	}
	adapters, err := c.rateLimitAdapters()
	if err != nil {
		return err
	}
	rt := newTerminals(c.getenv("SWARM_REX_BIN"))
	m, err := monitor.Acquire(store, rt, monitor.Config{
		AckTimeout:     *ackTimeout,
		RexInterval:    *rexInterval,
		HealthInterval: *healthInterval,
		StallAfter:     *stallAfter,
		Command:        exe,
		Registry:       cfg,
		Adapters:       adapters,
		Fallback:       c.fallbackHandoff,
		AssignReview: func(ctx context.Context, task string, d board.ReviewAssignment) error {
			return c.actingAs(board.ActorMonitor).assignReview(ctx, store, task, d)
		},
		RecoverLaunches: func(ctx context.Context) (bool, error) {
			return c.recoverMemberLaunches(ctx, store, rt)
		},
	})
	if err != nil {
		return err
	}
	defer m.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *once {
		return m.Tick(ctx)
	}
	return c.runMonitorPresentation(ctx, store, cfg, monitorScreen, func(ctx context.Context, after func(error)) {
		m.Run(ctx, *interval, after)
	})
}

func cmdDeliveryRetry(c *cli, fs *flag.FlagSet, args []string) error {
	id, err := deliveryFlag(fs, args)
	if err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	return c.submit(store, board.Request{Type: "delivery_retry"}, map[string]any{"delivery_id": id}, "")
}
