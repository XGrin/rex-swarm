package main

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"rex-swarm/internal/board"
	"rex-swarm/internal/git"
	"rex-swarm/internal/runtime"
)

// schedulingActor checks that the caller may stop or tear down this swarm.
// Teardown performs filesystem and terminal side effects before it writes the
// audit event, so the check has to happen before any of them.
func schedulingActor(c *cli) (string, error) {
	from, err := c.member()
	if err != nil {
		return "", err
	}
	if from != board.ActorCoordinator && from != board.ActorUser {
		return "", &board.Error{Code: board.Unauthorized, Msg: fmt.Sprintf("%s may not stop or tear down a swarm", from)}
	}
	return from, nil
}

func cmdStop(c *cli, fs *flag.FlagSet, args []string) error {
	if err := parse(fs, args); err != nil {
		return err
	}
	if _, err := schedulingActor(c); err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	return c.submit(store, board.Request{Type: "stop"}, nil, "")
}

// cmdSwarmResume clears the stop-scheduling control bit. It is what
// `swarm resume` runs when no --task or --member is given.
func cmdSwarmResume(c *cli, fs *flag.FlagSet, args []string) error {
	if err := parse(fs, args); err != nil {
		return err
	}
	if _, err := schedulingActor(c); err != nil {
		return err
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	return c.submit(store, board.Request{Type: "resume_scheduling"}, nil, "")
}

// cmdTeardown reclaims only the resources this swarm registered: the windows
// of its workers, verifiers and Monitor, their clean worktrees, the clean
// integration worktree, and task branches already merged into the integration
// or target branch. Anything else is kept and reported with its reason.
func cmdTeardown(c *cli, fs *flag.FlagSet, args []string) error {
	if err := parse(fs, args); err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	if _, err := schedulingActor(c); err != nil {
		return err
	}
	unlock, err := lockMemberLaunch(store)
	if err != nil {
		return err
	}
	defer unlock()
	s, err = store.State()
	if err != nil {
		return err
	}
	if s.Swarm == nil {
		return conflict("swarm is not initialized")
	}
	if !s.Control.Stopped && !board.TerminalPhase(s.Phase) {
		return conflict("teardown requires stopped scheduling or a completed, failed or cancelled swarm")
	}
	resources := c.reclaim(s.Swarm, s, newTerminals(c.getenv("SWARM_REX_BIN")))
	res, err := c.appendReq(store, board.Request{Type: "teardown"},
		map[string]any{"resources": resources}, "")
	if err != nil {
		return err
	}
	if c.json {
		c.print(map[string]any{"ok": true, "event_id": res.EventID, "duplicate": res.Duplicate, "resources": resources})
		return nil
	}
	for _, r := range resources {
		if r.Reason != "" {
			fmt.Fprintf(c.out, "%s %s %s: %s\n", r.Action, r.Kind, r.Name, r.Reason)
			continue
		}
		fmt.Fprintf(c.out, "%s %s %s\n", r.Action, r.Kind, r.Name)
	}
	fmt.Fprintf(c.out, "event %d\n", res.EventID)
	return nil
}

// reclaim walks the swarm's resource inventory. It never forces: a dirty
// worktree, an unmerged branch and a window that now belongs to another
// process are all left in place.
func (c *cli) reclaim(sw *board.Swarm, s *board.State, rt terminals) []board.TeardownResource {
	ctx := context.Background()
	repo := git.Repo{Dir: sw.Repo}
	session := "swarm-" + sw.ID
	var out []board.TeardownResource
	kept := map[string]bool{}
	worktrees := map[string]string{}
	for path := range s.CancelledLaunchWorktrees {
		worktrees[path] = ""
	}
	for _, id := range slices.Sorted(maps.Keys(s.MemberLaunches)) {
		launch := s.MemberLaunches[id]
		const why = "member launch is pending verification"
		kept[id] = true
		out = append(out, board.TeardownResource{Kind: "window", Name: id, Action: board.TeardownKept, Reason: why})
		if launch.Role != board.RoleCoordinator {
			worktrees[launch.Worktree] = why
		}
	}

	for _, m := range sortedMembers(s) {
		if m.BlockID == "" || kept[m.ID] {
			continue
		}
		if m.Role == board.RoleCoordinator {
			// Closing the coordinator's window would kill the process running
			// teardown itself, before the result is recorded.
			out = append(out, board.TeardownResource{Kind: "window", Name: m.ID, Action: board.TeardownKept,
				Reason: "the coordinator's terminal is never closed by teardown"})
			kept[m.ID] = true
			continue
		}
		if why := foreignProcess(ctx, rt, m); why != "" {
			out = append(out, board.TeardownResource{Kind: "window", Name: m.ID, Action: board.TeardownKept, Reason: why})
			kept[m.ID] = true
			continue
		}
		closed, err := rt.Stop(ctx, memberWindow(s, m.Role, m.ID), m.BlockID)
		if err != nil {
			out = append(out, board.TeardownResource{Kind: "window", Name: m.ID, Action: board.TeardownKept,
				Reason: "closing the window failed: " + err.Error()})
			kept[m.ID] = true
			continue
		}
		if closed {
			out = append(out, board.TeardownResource{Kind: "window", Name: m.ID, Action: board.TeardownClosed})
		}
	}

	root := filepath.Dir(c.worktreePath(sw, integrationWorktree))
	refs := branchRefs(sw, sortedTasks(s), repo)
	for _, m := range sortedMembers(s) {
		if m.Role == board.RoleCoordinator || m.Worktree == "" {
			continue
		}
		if worktrees[m.Worktree] == "" {
			worktrees[m.Worktree] = ""
			if kept[m.ID] {
				worktrees[m.Worktree] = "its window was not closed"
			}
		}
	}
	for _, path := range slices.Sorted(maps.Keys(worktrees)) {
		if !exists(path) {
			continue
		}
		reason := worktrees[path]
		if reason == "" && !insideDir(root, path) {
			reason = "not a worktree this swarm created"
		}
		if reason != "" {
			out = append(out, board.TeardownResource{Kind: "worktree", Name: path, Action: board.TeardownKept, Reason: reason})
			continue
		}
		if r, ok := reclaimWorktree(repo, path, refs); ok {
			out = append(out, r)
		}
	}
	integrationPath := c.worktreePath(sw, integrationWorktree)
	if r, ok := reclaimWorktree(repo, integrationPath, refs); ok {
		out = append(out, r)
	}
	// Remove empty parent directories left behind after reclaiming worktrees
	// (os.Remove only removes empty directories, so kept worktrees stay safe).
	_ = os.Remove(root)
	_ = os.Remove(filepath.Dir(root))

	out = append(out, reclaimBranches(sw, sortedTasks(s), repo)...)

	// The Monitor goes last: nothing schedules while its window closes.
	closed, err := rt.Stop(ctx, runtime.LaunchSpec{Session: session, Name: board.ActorMonitor}, "")
	if err != nil {
		out = append(out, board.TeardownResource{Kind: "window", Name: board.ActorMonitor, Action: board.TeardownKept,
			Reason: "closing the window failed: " + err.Error()})
	} else if closed {
		out = append(out, board.TeardownResource{Kind: "window", Name: board.ActorMonitor, Action: board.TeardownClosed})
	}
	return out
}

// foreignProcess reports why the block of m must not be closed, or "" when it
// is safe. A block whose foreground program changed belongs to somebody else.
// An inconclusive Locate is still safe to follow: Stop itself closes only the
// window that holds m's registered block, so a recreated window is untouched.
func foreignProcess(ctx context.Context, rt terminals, m *board.Member) string {
	term, err := rt.Locate(ctx, m.BlockID)
	if err != nil {
		return ""
	}
	if term.PID != m.PID {
		return fmt.Sprintf("the window now runs pid %d, not the registered pid %d", term.PID, m.PID)
	}
	return ""
}

// reclaimWorktree removes path when it exists, has no changes and holds no
// commit that would become unreachable without it. It reports false when
// there is nothing left to do.
func reclaimWorktree(repo git.Repo, path string, refs []string) (board.TeardownResource, bool) {
	if !exists(path) {
		return board.TeardownResource{}, false
	}
	wt := git.Repo{Dir: path}
	head, err := wt.Head()
	if err != nil {
		return board.TeardownResource{Kind: "worktree", Name: path, Action: board.TeardownKept,
			Reason: "cannot read its HEAD: " + err.Error()}, true
	}
	reachable := false
	for _, ref := range refs {
		if ref == "" {
			continue
		}
		ok, err := repo.IsAncestor(head, ref)
		if err != nil {
			return board.TeardownResource{Kind: "worktree", Name: path, Action: board.TeardownKept,
				Reason: "cannot tell whether " + head + " is kept by a branch: " + err.Error()}, true
		}
		if ok {
			reachable = true
			break
		}
	}
	if !reachable {
		return board.TeardownResource{Kind: "worktree", Name: path, Action: board.TeardownKept,
			Reason: head + " is not referenced by any branch"}, true
	}
	dirty, err := wt.Dirty(true)
	if err != nil {
		return board.TeardownResource{Kind: "worktree", Name: path, Action: board.TeardownKept,
			Reason: "cannot inspect it: " + err.Error()}, true
	}
	if len(dirty) > 0 {
		return board.TeardownResource{Kind: "worktree", Name: path, Action: board.TeardownKept,
			Reason: "uncommitted changes: " + strings.Join(dirty, "; ")}, true
	}
	if err := repo.RemoveWorktree(path); err != nil {
		return board.TeardownResource{Kind: "worktree", Name: path, Action: board.TeardownKept,
			Reason: "Git refused to remove it: " + err.Error()}, true
	}
	return board.TeardownResource{Kind: "worktree", Name: path, Action: board.TeardownRemoved}, true
}

// branchRefs lists every existing branch tip that keeps a commit reachable:
// the integration branch, the target branch and every task branch. A tip that
// cannot be resolved is skipped, which only makes teardown keep more.
func branchRefs(sw *board.Swarm, tasks []*board.Task, repo git.Repo) []string {
	var refs []string
	for _, name := range []string{integrationBranch(sw), sw.TargetBranch} {
		if tip, err := repo.Branch(name); err == nil && tip != "" {
			refs = append(refs, tip)
		}
	}
	for _, t := range tasks {
		if tip, err := repo.Branch(taskBranch(sw, t.ID)); err == nil && tip != "" {
			refs = append(refs, tip)
		}
	}
	return refs
}

// mergeRef is a branch the task branch has to be merged into, with the tip
// actually present in the repository rather than a remembered commit id.
type mergeRef struct{ name, tip string }

// mergeRefs resolves the integration and target branches that exist now. A
// board commit that no longer has a branch is not a merge target: deleting a
// task branch against it could leave those commits unreferenced.
func mergeRefs(sw *board.Swarm, repo git.Repo) ([]mergeRef, error) {
	var refs []mergeRef
	for _, name := range []string{integrationBranch(sw), sw.TargetBranch} {
		tip, err := repo.Branch(name)
		if err != nil {
			return nil, fmt.Errorf("cannot resolve %s: %w", name, err)
		}
		if tip != "" {
			refs = append(refs, mergeRef{name, tip})
		}
	}
	return refs, nil
}

// reclaimBranches deletes task branches whose tip is already reachable from
// the integration branch or the target branch, and keeps the rest.
func reclaimBranches(sw *board.Swarm, tasks []*board.Task, repo git.Repo) []board.TeardownResource {
	refs, refsErr := mergeRefs(sw, repo)
	var out []board.TeardownResource
	for _, t := range tasks {
		name := taskBranch(sw, t.ID)
		tip, err := repo.Branch(name)
		if err != nil {
			out = append(out, board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
				Reason: "cannot resolve it: " + err.Error()})
			continue
		}
		if tip == "" {
			continue
		}
		if refsErr != nil {
			out = append(out, board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
				Reason: "cannot determine the merge targets: " + refsErr.Error()})
			continue
		}
		if len(refs) == 0 {
			out = append(out, board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
				Reason: "neither the integration branch nor the target branch exists"})
			continue
		}
		merged, why := mergedInto(repo, tip, refs)
		if why != "" {
			out = append(out, board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept, Reason: why})
			continue
		}
		if !merged {
			out = append(out, board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
				Reason: "its commits are not merged into " + mergeRefNames(refs)})
			continue
		}
		checkedOut, err := repo.CheckedOut(name)
		if err != nil {
			out = append(out, board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
				Reason: "cannot tell whether a worktree still has it checked out: " + err.Error()})
			continue
		}
		if checkedOut != "" {
			out = append(out, board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
				Reason: "still checked out in " + checkedOut})
			continue
		}
		if err := repo.DeleteBranch(name, tip); err != nil {
			out = append(out, board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
				Reason: "Git refused to delete it: " + err.Error()})
			continue
		}
		out = append(out, board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownRemoved})
	}
	if r, ok := reclaimIntegrationBranch(sw, repo); ok {
		out = append(out, r)
	}
	return out
}

// reclaimIntegrationBranch deletes swarm/<id>/integration once every commit on
// it is already reachable from the target branch and no worktree checks it out.
func reclaimIntegrationBranch(sw *board.Swarm, repo git.Repo) (board.TeardownResource, bool) {
	name := integrationBranch(sw)
	tip, err := repo.Branch(name)
	if err != nil {
		return board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
			Reason: "cannot resolve it: " + err.Error()}, true
	}
	if tip == "" {
		return board.TeardownResource{}, false
	}
	targetTip, err := repo.Branch(sw.TargetBranch)
	if err != nil {
		return board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
			Reason: "cannot resolve " + sw.TargetBranch + ": " + err.Error()}, true
	}
	if targetTip == "" {
		return board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
			Reason: "target branch " + sw.TargetBranch + " does not exist"}, true
	}
	merged, err := repo.IsAncestor(tip, targetTip)
	if err != nil {
		return board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
			Reason: fmt.Sprintf("cannot compare it with %s: %v", sw.TargetBranch, err)}, true
	}
	if !merged {
		return board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
			Reason: "its commits are not merged into " + sw.TargetBranch}, true
	}
	checkedOut, err := repo.CheckedOut(name)
	if err != nil {
		return board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
			Reason: "cannot tell whether a worktree still has it checked out: " + err.Error()}, true
	}
	if checkedOut != "" {
		return board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
			Reason: "still checked out in " + checkedOut}, true
	}
	if err := repo.DeleteBranch(name, tip); err != nil {
		return board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownKept,
			Reason: "Git refused to delete it: " + err.Error()}, true
	}
	return board.TeardownResource{Kind: "branch", Name: name, Action: board.TeardownRemoved}, true
}

// mergedInto reports whether tip is reachable from any merge target. A
// comparison error is returned as the reason to keep the branch.
func mergedInto(repo git.Repo, tip string, refs []mergeRef) (bool, string) {
	for _, ref := range refs {
		ok, err := repo.IsAncestor(tip, ref.tip)
		if err != nil {
			return false, fmt.Sprintf("cannot compare it with %s: %v", ref.name, err)
		}
		if ok {
			return true, ""
		}
	}
	return false, ""
}

func mergeRefNames(refs []mergeRef) string {
	names := make([]string, len(refs))
	for i, ref := range refs {
		names[i] = ref.name
	}
	return strings.Join(names, " or ")
}

// insideDir reports whether path lies strictly below dir.
func insideDir(dir, path string) bool {
	rel, err := filepath.Rel(dir, filepath.Clean(path))
	if err != nil || rel == "." || rel == ".." {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
