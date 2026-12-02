package monitor

import (
	"context"
	"testing"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
)

func (e *env) submitReviewEvidence(epoch int, head string) int64 {
	e.t.Helper()
	e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": epoch, "spec_version": 1}, "")
	return e.ok("w1", "evidence", "T1", map[string]any{"assignment_epoch": epoch, "spec_version": 1,
		"base_commit": "base0", "head_commit": head, "tests": []map[string]any{{"command": "test", "exit_code": 0, "log": "l"}}}, "")
}

func (e *env) registerReviewVerifier(id string, pid int) {
	e.t.Helper()
	e.ok(board.ActorCore, "member_register", "", map[string]any{"member": id, "role": board.RoleVerifier,
		"agent": "droid-a", "block_id": "block:" + id, "pid": pid, "worktree": e.t.TempDir()}, "")
	e.rt.Idle("block:"+id, pid)
}

func TestReviewPreparationCooldown(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.assign("w1")
	e.submitReviewEvidence(1, "h1")
	e.registerReviewVerifier("v1", 201)
	attempts := 0
	m := e.monitorWithCfg(Config{
		HealthInterval: 30 * time.Second,
		AssignReview: func(context.Context, string, board.ReviewAssignment) error {
			attempts++
			return &ReviewPreparationError{Err: &board.Error{Code: board.StateConflict, Msg: "dirty worktree"}}
		},
	})
	e.tick(m)
	e.now = e.now.Add(29 * time.Second)
	e.tick(m)
	if attempts != 1 {
		t.Fatalf("%d preparation attempts before cooldown finished, want 1", attempts)
	}
	e.now = e.now.Add(time.Second)
	e.tick(m)
	if attempts != 2 {
		t.Fatalf("%d preparation attempts after cooldown, want 2", attempts)
	}
	events, err := e.s.Events(0)
	if err != nil {
		t.Fatal(err)
	}
	notes := 0
	for _, ev := range events {
		if ev.Type == "note" && ev.From == board.ActorMonitor {
			notes++
		}
	}
	if notes != 1 {
		t.Fatalf("preparation notes = %d, want 1 for the same failure", notes)
	}
}

func TestReviewAffinityWaitsForRexSample(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.assign("w1")
	oldEvidence := e.submitReviewEvidence(1, "h1")
	e.registerReviewVerifier("v1", 201)
	e.registerReviewVerifier("v2", 202)
	e.ok(board.ActorCoordinator, "review_assign", "T1", board.ReviewAssignment{EvidenceID: oldEvidence, Verifier: "v2"}, "")
	m := e.monitorWithCfg(Config{
		RexInterval: 5 * time.Second,
		AssignReview: func(_ context.Context, task string, d board.ReviewAssignment) error {
			e.ok(board.ActorMonitor, "review_assign", task, d, "")
			return nil
		},
	})
	e.tick(m)
	ds := e.deliveries("v2")
	if len(ds) != 1 || ds[0].State != board.DeliverySent {
		t.Fatalf("old review never reached v2: %+v", ds)
	}
	e.ok("v2", "ack", "", map[string]any{"delivery_id": ds[0].ID}, "")
	e.ok("v2", "review_start", "T1", map[string]any{"evidence_id": oldEvidence}, "")
	e.ok("v2", "verdict", "T1", map[string]any{"evidence_id": oldEvidence, "assignment_epoch": 1,
		"spec_version": 1, "head_commit": "h1", "result": "changes", "log": "l"}, "fix this")
	e.tick(m)
	current := e.submitReviewEvidence(2, "h2")
	// Another scheduling pass saw v2 busy one second ago. It is idle now.
	m.recordRexQuery("v2", e.now.Add(-time.Second), runtime.Busy)
	e.tick(m)
	if r := e.state().Tasks["T1"].Review; r != nil {
		t.Fatalf("review = %+v, want queued until v2 can be sampled", r)
	}
	e.now = e.now.Add(4 * time.Second)
	e.tick(m)
	if r := e.state().Tasks["T1"].Review; r == nil || r.Verifier != "v2" || r.EvidenceID != current {
		t.Fatalf("review = %+v, want v2 for evidence %d", r, current)
	}
}
