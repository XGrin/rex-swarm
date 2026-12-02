package acceptance

import (
	"testing"

	"rex-swarm/internal/board"
)

// TestA08_CommitLevelVerdictRejection covers A08. Verdicts bound to an old
// evidence, a stale epoch or another head commit are rejected, and a verifier
// editing its review tree cannot pass or change the worker's tree.
func TestA08_CommitLevelVerdictRejection(t *testing.T) {
	e := newSwarm(t)
	coord := e.cli("coordinator")
	e.createTask("T1")
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	coord.must("member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	coord.must("member", "start", "--member", "v1", "--role", "verifier", "--agent", "agy")
	e.cli("w1").must("task", "start", "--task", "T1")
	head := e.commitWork("w1", "src/one.go", "package src\n\nfunc One() {}\n", "T1")
	ev1 := e.submitEvidence("w1", "T1")
	coord.must("review", "assign", "--task", "T1", "--verifier", "v1")
	e.cli("v1").must("review", "start", "--task", "T1")

	st := e.state()
	t1 := taskOf(t, st, "T1")
	epoch, spec, evHead := t1.Epoch, t1.SpecVersion, t1.Evidence.HeadCommit
	note := writeFile(t, e.tmp, "note.md", "looks fine")

	// Wrong epoch and wrong commit never reach Apply.
	data := map[string]any{
		"evidence_id": ev1, "assignment_epoch": epoch + 1, "spec_version": spec,
		"head_commit": evHead, "result": "pass", "log": "logs/r.log",
	}
	if _, err := appendEvent(t, e.dir, board.Request{From: "v1", Type: "verdict", Task: "T1",
		Body: "pass", Refs: []int64{ev1}, Data: rawJSON(t, data)}); board.CodeOf(err) != board.StaleEpoch {
		t.Fatalf("verdict with a stale epoch: %v", err)
	}
	data["assignment_epoch"] = epoch
	data["head_commit"] = "0000000000000000000000000000000000000000"
	if _, err := appendEvent(t, e.dir, board.Request{From: "v1", Type: "verdict", Task: "T1",
		Body: "pass", Refs: []int64{ev1}, Data: rawJSON(t, data)}); board.CodeOf(err) != board.StaleEvidence {
		t.Fatalf("verdict for another commit: %v", err)
	}
	if got := e.taskState("T1"); got != board.Reviewing {
		t.Fatalf("a rejected verdict changed T1 to %s", got)
	}

	// The previous worker cannot review itself.
	e.cli("w1").wantExit(3, "verdict", "--evidence", intString(ev1), "--result", "pass", "--file", note)

	// A verifier editing tracked files cannot pass, and the worker tree is
	// untouched.
	rt := e.worktree("v1")
	writeFile(t, rt, "src/a.go", "package src\n// edited by the verifier\n")
	e.cli("v1").wantExit(5, "verdict", "--evidence", intString(ev1), "--result", "pass", "--file", note)
	if got := gitIn(t, e.worktree("w1"), "rev-parse", "HEAD"); got != head {
		t.Fatalf("the review moved the worker to %s", got)
	}
	if dirty := gitIn(t, e.worktree("w1"), "status", "--porcelain"); dirty != "" {
		t.Fatalf("the review dirtied the worker: %s", dirty)
	}
	if got := e.taskState("T1"); got != board.Reviewing {
		t.Fatalf("a dirty review tree changed T1 to %s", got)
	}
	gitIn(t, rt, "checkout", "--", ".")
	e.cli("v1").must("verdict", "--evidence", intString(ev1), "--result", "pass", "--file", note)
	t1 = taskOf(t, e.state(), "T1")
	if t1.State != board.Verified || t1.AcceptedCommit != head {
		t.Fatalf("T1 after pass: state=%s accepted=%s", t1.State, t1.AcceptedCommit)
	}

	// After new evidence, the old verdict is stale.
	coord.must("invalidate", "--task", "T1", "--mode", "rework", "--reason", "more work")
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	e.cli("w1").must("task", "start", "--task", "T1")
	head2 := e.commitWork("w1", "src/one.go", "package src\n\nfunc One() {}\n\nfunc More() {}\n", "T1 more")
	ev2 := e.submitEvidence("w1", "T1")
	coord.must("review", "assign", "--task", "T1", "--verifier", "v1")
	e.cli("v1").must("review", "start", "--task", "T1")
	if ev2 == ev1 {
		t.Fatal("no new evidence after rework")
	}
	e.cli("v1").wantExit(4, "verdict", "--evidence", intString(ev1), "--result", "pass", "--file", note)
	if got := e.taskState("T1"); got != board.Reviewing {
		t.Fatalf("a stale verdict changed T1 to %s", got)
	}
	// A direct append against the old evidence is rejected as well.
	data = map[string]any{
		"evidence_id": ev1, "assignment_epoch": t1.Epoch, "spec_version": t1.SpecVersion,
		"head_commit": evHead, "result": "pass", "log": "logs/r.log",
	}
	if _, err := appendEvent(t, e.dir, board.Request{From: "v1", Type: "verdict", Task: "T1",
		Body: "pass", Refs: []int64{ev1}, Data: rawJSON(t, data)}); board.CodeOf(err) != board.StaleEvidence {
		t.Fatalf("verdict against old evidence: %v", err)
	}
	e.cli("v1").must("verdict", "--evidence", intString(ev2), "--result", "pass", "--file", note)
	t1 = taskOf(t, e.state(), "T1")
	if t1.State != board.Verified || t1.AcceptedCommit != head2 {
		t.Fatalf("T1 after the second pass: state=%s accepted=%s want %s", t1.State, t1.AcceptedCommit, head2)
	}
}
