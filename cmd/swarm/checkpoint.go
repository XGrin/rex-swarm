package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"rex-swarm/internal/board"
	"rex-swarm/internal/git"
)

// A checkpoint keeps at most this much of the old worktree (§8.3): files up to
// one MiB each, ten MiB in total. Anything larger is listed on the board, not
// copied.
const (
	maxCheckpointFile  = 1 << 20
	maxCheckpointTotal = 10 << 20
)

// checkpointCapture is one directory being written. It remembers whether the
// directory predates this invocation so a rejected request never deletes a
// checkpoint an earlier request already recorded.
type checkpointCapture struct {
	dir     string
	existed bool
}

func (c *checkpointCapture) discardIfNew() {
	if c.existed {
		return
	}
	_ = os.RemoveAll(c.dir)
}

func checkpointPath(swarmDir, task string, attempt, epoch int) string {
	return filepath.Join(swarmDir, "artifacts", fmt.Sprintf("checkpoint-%s-a%d-e%d", task, attempt, epoch))
}

func checkpointIO(err error) error {
	return &board.Error{Code: board.IOError, Msg: err.Error()}
}

// cmdRestart freezes the outgoing process's worktree before Core gives the
// same attempt a new epoch (§8.3, T17).
func cmdRestart(c *cli, fs *flag.FlagSet, args []string) error {
	id := fs.String("task", "", "")
	reason := fs.String("reason", "", "")
	if err := parse(fs, args, "task", "reason"); err != nil {
		return err
	}
	store, s, err := c.state()
	if err != nil {
		return err
	}
	if ev, err := c.replayedRequest(s, store, "restart", *id, func(ev *board.Event) bool {
		return ev.Body == *reason
	}); err != nil || ev != nil {
		if err != nil {
			return err
		}
		c.printSubmit(board.Result{EventID: ev.ID, Duplicate: true}, nil, nil)
		return nil
	}
	t, err := preflightRestart(s, *id)
	if err != nil {
		return err
	}
	cp, capture, err := c.captureCheckpoint(s, t, currentAttempt(t).Worker)
	if err != nil {
		return err
	}
	return c.submitCheckpoint(store, board.Request{Type: "restart", Task: *id, Body: *reason},
		map[string]any{"reason": *reason, "checkpoint": cp}, capture)
}

// handoff is cmdHandoff's commit step: it saves the outgoing worker's scene,
// then records the handoff with the checkpoint's path and summary.
func (c *cli) handoff(store *board.Store, s *board.State, task, worker, agent, base, reason string) error {
	if ev, err := c.replayedRequest(s, store, "handoff", task, func(ev *board.Event) bool {
		var d struct {
			Worker     string `json:"worker"`
			Agent      string `json:"agent"`
			BaseCommit string `json:"base_commit"`
			Reason     string `json:"reason"`
		}
		if json.Unmarshal(ev.Data, &d) != nil {
			return false
		}
		return d.Worker == worker && d.Agent == agent && d.BaseCommit == base && d.Reason == reason
	}); err != nil || ev != nil {
		if err != nil {
			return err
		}
		c.printSubmit(board.Result{EventID: ev.ID, Duplicate: true}, nil, nil)
		return nil
	}
	t, err := preflightHandoff(s, task)
	if err != nil {
		return err
	}
	cp, capture, err := c.captureCheckpoint(s, t, currentAttempt(t).Worker)
	if err != nil {
		return err
	}
	return c.submitCheckpoint(store, board.Request{Type: "handoff", Task: task}, map[string]any{
		"worker": worker, "agent": agent, "base_commit": base, "reason": reason, "checkpoint": cp,
	}, capture)
}

func (c *cli) submitCheckpoint(store *board.Store, req board.Request, data map[string]any, capture *checkpointCapture) error {
	res, err := c.appendReq(store, req, data, "")
	if err != nil {
		capture.discardIfNew()
		return err
	}
	c.printSubmit(res, nil, nil)
	return nil
}

// replayedRequest returns the event an explicit --request-id already committed,
// so a retry does not write a second checkpoint. The store would report a
// reused id with different content as an error only after a checkpoint
// existed, so the same comparison happens here first.
func (c *cli) replayedRequest(s *board.State, store *board.Store, typ, task string, same func(*board.Event) bool) (*board.Event, error) {
	if c.requestID == "" {
		return nil, nil
	}
	from, err := c.member()
	if err != nil {
		return nil, err
	}
	rec, ok := s.Requests[c.requestID]
	if !ok {
		return nil, nil
	}
	events, err := store.Events(0)
	if err != nil {
		return nil, err
	}
	for _, ev := range events {
		if ev.ID != rec.EventID {
			continue
		}
		if ev.From != from || ev.Type != typ || ev.Task != task || !same(&ev) {
			return nil, &board.Error{Code: board.InvalidArgument,
				Msg: fmt.Sprintf("request_id %s was already used for different content", c.requestID)}
		}
		return &ev, nil
	}
	return nil, nil
}

// preflightHandoff mirrors the reducer's handoff preconditions that would
// otherwise be discovered only after a checkpoint existed.
func preflightHandoff(s *board.State, id string) (*board.Task, error) {
	t, err := findTask(s, id)
	if err != nil {
		return nil, err
	}
	switch t.State {
	case board.Assigned, board.Running, board.ChangesRequested, board.Blocked:
	default:
		return nil, conflict("handoff is not allowed while task %s is %s", t.ID, t.State)
	}
	if t.HandoffCount >= t.Limits.MaxHandoffs {
		return nil, conflict("task %s reached its handoff limit", t.ID)
	}
	cur := currentAttempt(t)
	if cur == nil {
		return nil, conflict("task %s has no attempt", t.ID)
	}
	if err := requireStopped(s, cur.Worker); err != nil {
		return nil, err
	}
	return t, nil
}

func preflightRestart(s *board.State, id string) (*board.Task, error) {
	t, err := findTask(s, id)
	if err != nil {
		return nil, err
	}
	if t.State != board.Assigned && t.State != board.Running {
		return nil, conflict("restart is not allowed while task %s is %s", t.ID, t.State)
	}
	if t.RestartCount >= t.Limits.MaxRestarts {
		return nil, conflict("task %s reached its restart limit", t.ID)
	}
	cur := currentAttempt(t)
	if cur == nil {
		return nil, conflict("task %s has no attempt", t.ID)
	}
	if err := requireStopped(s, cur.Worker); err != nil {
		return nil, err
	}
	return t, nil
}

// requireStopped enforces §8.3 before the new epoch: Core never hands a
// worktree to somebody else while the old process may still write it.
func requireStopped(s *board.State, member string) error {
	if s.MemberLaunches[member] != nil {
		return conflict("member %s has an unresolved launch; inspect it in Rex first", member)
	}
	m := s.Members[member]
	if m == nil || m.Stopped || m.RuntimeState == "exited" {
		return nil
	}
	return conflict("member %s is still running (runtime state %s); stop it with swarm member stop --member %s first",
		member, m.RuntimeState, member)
}

// captureCheckpoint copies what the outgoing worker has not committed. The old
// worktree is only read: no reset, no checkout and no cleanup.
func (c *cli) captureCheckpoint(s *board.State, t *board.Task, worker string) (board.Checkpoint, *checkpointCapture, error) {
	swarmDir, err := filepath.Abs(c.dir)
	if err != nil {
		return board.Checkpoint{}, nil, checkpointIO(err)
	}
	cur := currentAttempt(t)
	dir := checkpointPath(swarmDir, t.ID, cur.No, t.Epoch)
	_, statErr := os.Stat(dir)
	capture := &checkpointCapture{dir: dir, existed: statErr == nil}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return board.Checkpoint{}, nil, checkpointIO(err)
	}
	fail := func(err error) (board.Checkpoint, *checkpointCapture, error) {
		capture.discardIfNew()
		return board.Checkpoint{}, nil, err
	}

	cp := board.Checkpoint{Path: dir, Task: t.ID, Attempt: cur.No, Epoch: t.Epoch, Worker: worker}
	cp.Worktree = c.outgoingWorktree(s, worker)
	if cp.Worktree == "" {
		cp.Restore = "The previous member had no readable worktree."
		if err := writeCheckpointFiles(dir, cp, ""); err != nil {
			return fail(checkpointIO(err))
		}
		return cp, capture, nil
	}

	wt := git.Repo{Dir: cp.Worktree}
	head, err := wt.Head()
	if err != nil {
		return fail(gitErr(err))
	}
	cp.Head = head
	if err := os.WriteFile(filepath.Join(dir, "head"), []byte(head+"\n"), 0o600); err != nil {
		return fail(checkpointIO(err))
	}
	status, err := wt.Status()
	if err != nil {
		return fail(gitErr(err))
	}
	cp.StatusEntries = statusEntries(status)
	if cp.StatusEntries > 0 {
		status += "\n"
	}
	tracked, err := wt.TrackedChanges()
	if err != nil {
		return fail(gitErr(err))
	}
	sort.Strings(tracked)
	cp.TrackedFiles = tracked
	patch, err := wt.Patch()
	if err != nil {
		return fail(gitErr(err))
	}
	if len(patch) > 0 {
		if err := os.WriteFile(filepath.Join(dir, "tracked.patch"), patch, 0o600); err != nil {
			return fail(checkpointIO(err))
		}
	}
	untracked, err := wt.Untracked()
	if err != nil {
		return fail(gitErr(err))
	}
	sort.Strings(untracked)
	cp.Untracked = copyUntracked(dir, cp.Worktree, untracked)
	cp.Restore = restoreInstructions(cp)
	if err := writeCheckpointFiles(dir, cp, status); err != nil {
		return fail(checkpointIO(err))
	}
	return cp, capture, nil
}

// outgoingWorktree is the worktree the outgoing worker was registered with,
// falling back to the conventional location before it ever registered.
func (c *cli) outgoingWorktree(s *board.State, worker string) string {
	if m := s.Members[worker]; m != nil && m.Worktree != "" && exists(m.Worktree) {
		return m.Worktree
	}
	if s.Swarm == nil {
		return ""
	}
	if p := c.worktreePath(s.Swarm, worker); exists(p) {
		return p
	}
	return ""
}

func statusEntries(status string) int {
	n := 0
	for _, line := range strings.Split(status, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// copyUntracked copies the small untracked files into dir/untracked and
// returns one entry per file, including the skipped ones with their reason.
func copyUntracked(dir, worktree string, files []string) []board.CheckpointUntracked {
	out := make([]board.CheckpointUntracked, 0, len(files))
	var total int64
	for _, rel := range files {
		entry := board.CheckpointUntracked{Path: rel}
		src := filepath.Join(worktree, rel)
		skip := func(reason string) {
			entry.Reason = reason
			out = append(out, entry)
		}
		if !insideDir(worktree, src) {
			skip("path escapes the worktree")
			continue
		}
		info, err := os.Lstat(src)
		if err != nil {
			skip("cannot read it: " + err.Error())
			continue
		}
		entry.Size = info.Size()
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			skip("symbolic link, not copied")
			continue
		case !info.Mode().IsRegular():
			skip("not a regular file, not copied")
			continue
		case info.Size() > maxCheckpointFile:
			skip(fmt.Sprintf("%d bytes exceeds the %d byte per-file limit", info.Size(), maxCheckpointFile))
			continue
		case total+info.Size() > maxCheckpointTotal:
			skip(fmt.Sprintf("the %d byte total limit is reached", maxCheckpointTotal))
			continue
		}
		dst := filepath.Join(dir, "untracked", rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			skip("cannot create its directory: " + err.Error())
			continue
		}
		if err := copyFile(src, dst, info.Mode().Perm()); err != nil {
			skip("cannot copy it: " + err.Error())
			continue
		}
		total += info.Size()
		entry.Copied = true
		out = append(out, entry)
	}
	return out
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func restoreInstructions(cp board.Checkpoint) string {
	var parts []string
	if len(cp.TrackedFiles) > 0 {
		parts = append(parts, fmt.Sprintf(
			"From the new worktree, run git apply --binary %s/tracked.patch to restore uncommitted tracked changes.", cp.Path))
	}
	copied := 0
	for _, u := range cp.Untracked {
		if u.Copied {
			copied++
		}
	}
	if copied > 0 {
		parts = append(parts, fmt.Sprintf(
			"Copy the files under %s/untracked/ back into the worktree using their relative paths.", cp.Path))
	}
	if len(parts) == 0 {
		parts = append(parts, "The previous worktree had no uncommitted changes.")
	}
	parts = append(parts, "The previous worktree was preserved as-is.")
	return strings.Join(parts, " ")
}

func untrackedManifest(entries []board.CheckpointUntracked) string {
	var b strings.Builder
	for _, u := range entries {
		if u.Copied {
			fmt.Fprintf(&b, "copied %s\n", u.Path)
			continue
		}
		fmt.Fprintf(&b, "skipped %s: %s\n", u.Path, u.Reason)
	}
	return b.String()
}

func writeCheckpointFiles(dir string, cp board.Checkpoint, status string) error {
	files := []struct {
		name string
		data []byte
	}{
		{"status", []byte(status)},
		{"untracked.txt", []byte(untrackedManifest(cp.Untracked))},
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f.name), f.data, 0o600); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "checkpoint.json"), append(raw, '\n'), 0o600)
}

func currentAttempt(t *board.Task) *board.Attempt {
	if len(t.Attempts) == 0 {
		return nil
	}
	return t.Attempts[len(t.Attempts)-1]
}
