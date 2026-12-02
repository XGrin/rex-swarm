package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"rex-swarm/internal/board"
	"rex-swarm/internal/git"
)

// integrationWorktree is not a valid member id, so it never collides with a
// member's worktree.
const integrationWorktree = "_integration"

func integrationBranch(sw *board.Swarm) string { return "swarm/" + sw.ID + "/integration" }

// integrationTree returns the managed worktree of the integration branch,
// creating it at the swarm base the first time.
func (c *cli) integrationTree(sw *board.Swarm) (git.Repo, error) {
	path := c.worktreePath(sw, integrationWorktree)
	if !exists(path) {
		if err := (git.Repo{Dir: sw.Repo}).AddWorktree(path, integrationBranch(sw), sw.BaseCommit); err != nil {
			return git.Repo{}, gitErr(err)
		}
	}
	wt := git.Repo{Dir: path}
	branch, err := wt.CurrentBranch()
	if err != nil {
		return git.Repo{}, gitErr(err)
	}
	if branch != integrationBranch(sw) {
		return git.Repo{}, conflict("integration worktree %s is on %q, not %s", path, branch, integrationBranch(sw))
	}
	dirty, err := wt.Dirty(false)
	if err != nil {
		return git.Repo{}, gitErr(err)
	}
	if len(dirty) > 0 {
		return git.Repo{}, conflict("integration worktree %s has modified files: %v", path, dirty)
	}
	return wt, nil
}

// runTests runs the swarm's integration test in dir and writes its output to
// log. It returns the exit code.
func runTests(dir, command, log string) (int, error) {
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		return 0, err
	}
	f, err := os.Create(log)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	fmt.Fprintf(f, "$ %s\n", command)
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, f, f
	err = cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}

func (c *cli) integrationLog(name string) (string, error) {
	dir, err := filepath.Abs(c.dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "logs", "integration", name+".log"), nil
}

// cmdIntegrate merges a verified task into the integration branch, runs the
// integration test there and records the result (T11, §12.3). A conflict or
// a failing test leaves the branch where it was and the board unchanged.
func cmdIntegrate(c *cli, fs *flag.FlagSet, args []string) error {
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
	if t.State != board.Verified || t.AcceptedCommit == "" {
		return conflict("task %s is %s, not verified", t.ID, t.State)
	}
	sw := s.Swarm
	wt, err := c.integrationTree(sw)
	if err != nil {
		return err
	}
	prev, accepted := sw.IntegrationHead, t.AcceptedCommit
	head, err := wt.Head()
	if err != nil {
		return gitErr(err)
	}
	if head == prev {
		conflicts, err := wt.Merge(accepted, fmt.Sprintf("swarm: integrate %s (%.12s)", t.ID, accepted))
		if err != nil {
			return gitErr(err)
		}
		if conflicts != nil {
			return conflict("%s conflicts with the integration branch in %v; the branch is unchanged", t.ID, conflicts)
		}
		if head, err = wt.Head(); err != nil {
			return gitErr(err)
		}
	} else if ok, err := resumable(wt, prev, head, accepted); err != nil {
		return err
	} else if !ok {
		return conflict("integration branch is at %s but the board records %s; inspect %s", head, prev, wt.Dir)
	}

	log, err := c.integrationLog(fmt.Sprintf("%s-%d", t.ID, t.Integrations+1))
	if err != nil {
		return err
	}
	code, err := runTests(wt.Dir, sw.TestCommand, log)
	if err != nil {
		return &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	if code != 0 {
		if err := wt.ResetHard(prev); err != nil {
			return gitErr(err)
		}
		return conflict("integration tests failed with exit code %d (log %s); the branch is back at %s", code, log, prev)
	}
	return c.submit(store, board.Request{Type: "integration", Task: t.ID}, map[string]any{
		"integration_commit": head, "previous_commit": prev, "test_exit_code": 0, "test_log": log,
	}, fmt.Sprintf("integration:%s:%s", t.ID, prev))
}

// resumable reports whether head is what merging accepted onto prev
// produced, i.e. an earlier integrate stopped before recording its result.
func resumable(wt git.Repo, prev, head, accepted string) (bool, error) {
	for _, anc := range []string{prev, accepted} {
		ok, err := wt.IsAncestor(anc, head)
		if err != nil {
			return false, gitErr(err)
		}
		if !ok {
			return false, nil
		}
	}
	if head == accepted {
		return true, nil
	}
	parent, err := wt.FirstParent(head)
	if err != nil {
		return false, gitErr(err)
	}
	return parent == prev, nil
}

// cmdGate runs the full integration test on the integration head and, when
// every task is integrated, proposes that commit for delivery (§12.4).
func cmdGate(c *cli, fs *flag.FlagSet, args []string) error {
	if err := parse(fs, args); err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	sw := s.Swarm
	if sw == nil {
		return conflict("swarm is not initialized")
	}
	for _, t := range sortedTasks(s) {
		if t.State != board.Integrated && t.State != board.Cancelled {
			return conflict("task %s is %s; every task must be integrated or cancelled", t.ID, t.State)
		}
	}
	wt, err := c.integrationTree(sw)
	if err != nil {
		return err
	}
	head, err := wt.Head()
	if err != nil {
		return gitErr(err)
	}
	if head != sw.IntegrationHead {
		return conflict("integration branch is at %s but the board records %s", head, sw.IntegrationHead)
	}
	repo := git.Repo{Dir: sw.Repo}
	target, err := repo.Branch(sw.TargetBranch)
	if err != nil {
		return gitErr(err)
	}
	if target == "" {
		return usageErr("target branch %s does not exist", sw.TargetBranch)
	}
	ff, err := repo.IsAncestor(target, head)
	if err != nil {
		return gitErr(err)
	}
	if !ff {
		return conflict("%s moved to %s, which the integration branch does not contain; delivery would not be a fast-forward", sw.TargetBranch, target)
	}
	log, err := c.integrationLog("gate-" + head[:12])
	if err != nil {
		return err
	}
	code, err := runTests(wt.Dir, sw.TestCommand, log)
	if err != nil {
		return &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	if code != 0 {
		return conflict("integration tests failed with exit code %d (log %s)", code, log)
	}
	// Keyed by the gate it replaces, so gating the same commit again after
	// another gate records a new one instead of returning the old.
	prevGate := int64(0)
	if sw.Gate != nil {
		prevGate = sw.Gate.EventID
	}
	return c.submit(store, board.Request{Type: "gate"}, map[string]any{
		"commit": head, "target_head": target, "test_exit_code": 0, "test_log": log,
	}, fmt.Sprintf("gate:%s:%s:%d", head, target, prevGate))
}

func cmdApprove(c *cli, fs *flag.FlagSet, args []string) error {
	commit := fs.String("commit", "", "")
	if err := parse(fs, args, "commit"); err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	full, err := resolveBase(s, *commit)
	if err != nil {
		return err
	}
	gate := int64(0)
	if s.Swarm.Gate != nil {
		gate = s.Swarm.Gate.EventID
	}
	return c.submit(store, board.Request{Type: "approve"}, map[string]any{"commit": full}, fmt.Sprintf("approve:%s:%d", full, gate))
}

// cmdMerge delivers the approved commit by fast-forwarding the target branch.
// It never pushes. Running it again after a crash only records the result.
func cmdMerge(c *cli, fs *flag.FlagSet, args []string) error {
	commit := fs.String("commit", "", "")
	if err := parse(fs, args, "commit"); err != nil {
		return err
	}
	from, err := c.member()
	if err != nil {
		return err
	}
	if from != board.ActorCore && from != board.ActorCoordinator {
		return &board.Error{Code: board.Unauthorized, Msg: fmt.Sprintf("%s may not merge a swarm", from)}
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	full, err := resolveBase(s, *commit)
	if err != nil {
		return err
	}
	sw := s.Swarm
	a := sw.Approval
	if a == nil || s.Phase != board.PhaseAwaitingApproval {
		return conflict("delivery has not been approved; the user runs swarm approve --commit %s", full)
	}
	if full != a.Commit {
		return &board.Error{Code: board.StaleEvidence, Msg: fmt.Sprintf("the approved commit is %s", a.Commit)}
	}
	repo := git.Repo{Dir: sw.Repo}
	tip, err := repo.Branch(sw.TargetBranch)
	if err != nil {
		return gitErr(err)
	}
	if tip != full {
		if tip != a.TargetHead {
			return conflict("%s moved from %s to %s since the approval; run swarm gate again", sw.TargetBranch, a.TargetHead, tip)
		}
		if path, err := repo.CheckedOut(sw.TargetBranch); err != nil {
			return gitErr(err)
		} else if path != "" {
			wt := git.Repo{Dir: path}
			dirty, err := wt.Dirty(false)
			if err != nil {
				return gitErr(err)
			}
			if len(dirty) > 0 {
				return conflict("%s is checked out in %s with modified files: %v", sw.TargetBranch, path, dirty)
			}
			if err := wt.FastForward(full); err != nil {
				return gitErr(err)
			}
		} else if err := repo.UpdateBranch(sw.TargetBranch, full, tip); err != nil {
			return gitErr(err)
		}
		if tip, err = repo.Branch(sw.TargetBranch); err != nil {
			return gitErr(err)
		}
		if tip != full {
			return conflict("%s is at %s after the fast-forward, not %s", sw.TargetBranch, tip, full)
		}
	}
	return c.submit(store, board.Request{Type: "merged"}, map[string]any{"commit": full, "previous_target_head": a.TargetHead},
		"merged:"+full)
}
