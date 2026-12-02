package monitor

import (
	"slices"
	"testing"
	"time"

	"rex-swarm/internal/adapter"
	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
)

func acquireControl(t *testing.T, e *env) *Monitor {
	t.Helper()
	m, err := Acquire(e.s, e.rt, Config{
		Adapters:    controlAdapters(),
		RexInterval: time.Nanosecond,
		Now: func() time.Time {
			e.now = e.now.Add(time.Second)
			return e.now
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func controlAdapters() map[string]*adapter.Adapter {
	makeAd := func(harness, reset string, keys ...string) *adapter.Adapter {
		a := &adapter.Adapter{
			Harness: harness,
			Control: adapter.Control{ResetCommand: reset, InterruptKeys: keys},
		}
		a.Launch.Command = []string{harness}
		return a
	}
	return map[string]*adapter.Adapter{
		"claude": makeAd("claude", "/clear", "escape", "ctrl+u"),
		"droid":  makeAd("droid", "/new", "escape"),
		"codex":  makeAd("codex", "/clear", "escape"),
	}
}

func TestCrossTaskResetContext(t *testing.T) {
	e := newEnv(t)
	e.ok(board.ActorCoordinator, "task_create", "T2", map[string]any{
		"spec": map[string]any{"scope": "s2", "forbidden": "f", "depends_on": []string{}, "done_definition": "d", "delivery": "e"},
	}, "")
	e.registerRole("w1", board.RoleWorker, "droid", 101)
	e.registerRole("v1", board.RoleVerifier, "codex", 102)
	e.registerRole(board.ActorCoordinator, board.RoleCoordinator, "codex", 103)
	e.rt.Idle("block:w1", 101)
	e.rt.Idle("block:v1", 102)
	e.rt.Idle("block:coordinator", 103)

	m := acquireControl(t, e)
	defer m.Close()

	// First assignment of T1 to w1: fresh session, no reset command sent.
	e.ok(board.ActorCoordinator, "assign", "T1", map[string]any{"worker": "w1", "agent": "droid", "base_commit": "base0"}, "")
	e.tick(m)
	if len(e.rt.CommandsSent) != 0 {
		t.Fatalf("initial task must not reset context: %+v", e.rt.CommandsSent)
	}
	delW1T1 := e.deliveries("w1")[0].ID
	e.ok("w1", "ack", "", map[string]any{"delivery_id": delW1T1}, "")
	e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
	evT1 := e.ok("w1", "evidence", "T1", map[string]any{
		"assignment_epoch": 1, "spec_version": 1, "base_commit": "base0", "head_commit": "h1",
		"diff_summary": "d1", "tests": []map[string]any{{"command": "go test", "exit_code": 0, "log": "t.log"}},
	}, "")

	// Assign review of T1 to v1 (first task for v1 -> no reset).
	e.ok(board.ActorCoordinator, "review_assign", "T1", map[string]any{"verifier": "v1", "evidence_id": evT1}, "")
	e.tick(m)
	if len(e.rt.CommandsSent) != 0 {
		t.Fatalf("first verifier task must not reset context: %+v", e.rt.CommandsSent)
	}
	e.ok("v1", "ack", "", map[string]any{"delivery_id": e.deliveries("v1")[0].ID}, "")
	e.ok("v1", "review_start", "T1", map[string]any{"evidence_id": evT1}, "")
	e.ok("v1", "verdict", "T1", map[string]any{
		"evidence_id": evT1, "assignment_epoch": 1, "spec_version": 1, "head_commit": "h1", "result": "pass", "log": "v.log",
	}, "ok")
	e.ok(board.ActorCoordinator, "integration", "T1", map[string]any{
		"previous_commit": "base0", "integration_commit": "int1", "test_exit_code": 0, "test_log": "i.log",
	}, "")

	// Reuse w1 on T2 (cross-task switch T1 -> T2): must send /new before pointer.
	e.ok(board.ActorCoordinator, "assign", "T2", map[string]any{"worker": "w1", "agent": "droid", "base_commit": "int1"}, "")
	e.tick(m)
	if len(e.rt.CommandsSent) != 1 || e.rt.CommandsSent[0].Block != "block:w1" || e.rt.CommandsSent[0].Text != "/new" {
		t.Fatalf("w1 cross-task reset = %+v, want /new on block:w1", e.rt.CommandsSent)
	}
	w1Dels := e.deliveries("w1")
	e.ok("w1", "ack", "", map[string]any{"delivery_id": w1Dels[len(w1Dels)-1].ID}, "")
	e.ok("w1", "task_start", "T2", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
	evT2 := e.ok("w1", "evidence", "T2", map[string]any{
		"assignment_epoch": 1, "spec_version": 1, "base_commit": "int1", "head_commit": "h2",
		"diff_summary": "d2", "tests": []map[string]any{{"command": "go test", "exit_code": 0, "log": "t2.log"}},
	}, "")

	// Assign review of T2 to v1 (cross-task switch T1 -> T2): must send /clear to v1.
	e.ok(board.ActorCoordinator, "review_assign", "T2", map[string]any{"verifier": "v1", "evidence_id": evT2}, "")
	e.tick(m)
	if len(e.rt.CommandsSent) != 2 || e.rt.CommandsSent[1].Block != "block:v1" || e.rt.CommandsSent[1].Text != "/clear" {
		t.Fatalf("v1 cross-task reset = %+v, want /clear on block:v1", e.rt.CommandsSent)
	}
	v1Dels := e.deliveries("v1")
	e.ok("v1", "ack", "", map[string]any{"delivery_id": v1Dels[len(v1Dels)-1].ID}, "")
	e.ok("v1", "review_start", "T2", map[string]any{"evidence_id": evT2}, "")
	e.ok("v1", "verdict", "T2", map[string]any{
		"evidence_id": evT2, "assignment_epoch": 1, "spec_version": 1, "head_commit": "h2", "result": "changes", "log": "v2.log",
	}, "fix bug")

	// Same-task rework on T2 for w1: must NOT reset context (keep prompt cache).
	e.tick(m)
	if len(e.rt.CommandsSent) != 2 {
		t.Fatalf("same-task rework must not reset context, got %+v", e.rt.CommandsSent)
	}
	// Coordinator must NEVER be reset across T1 and T2 notifications.
	for _, cmd := range e.rt.CommandsSent {
		if cmd.Block == "block:coordinator" {
			t.Fatalf("coordinator must never be auto-reset: %+v", e.rt.CommandsSent)
		}
	}
}

func TestTaskUpdateSoftInterruptsBusyWorker(t *testing.T) {
	e := newEnv(t)
	e.registerRole("w1", board.RoleWorker, "claude", 201)
	e.rt.Idle("block:w1", 201)

	m := acquireControl(t, e)
	defer m.Close()

	e.ok(board.ActorCoordinator, "assign", "T1", map[string]any{"worker": "w1", "agent": "claude", "base_commit": "base0"}, "")
	e.tick(m)
	e.ok("w1", "ack", "", map[string]any{"delivery_id": e.deliveries("w1")[0].ID}, "")
	e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")

	// Worker is now busy on T1.
	e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 201, ForegroundPID: 201})

	// Limits-only task_update must neither create a delivery nor interrupt w1.
	e.ok(board.ActorCoordinator, "task_update", "T1", map[string]any{
		"limits": board.Limits{MaxRework: 5, MaxHandoffs: 2, MaxRestarts: 2},
	}, "")
	e.tick(m)
	if len(e.rt.KeysSent) != 0 || len(e.deliveries("w1")) != 1 {
		t.Fatalf("limits-only task_update interrupted or queued delivery: keys=%+v dels=%d", e.rt.KeysSent, len(e.deliveries("w1")))
	}

	// Ordinary note must NOT interrupt a busy worker.
	e.ok(board.ActorCoordinator, "note", "T1", nil, "FYI")
	e.ok(board.ActorCoordinator, "question", "T1", map[string]any{}, "q")
	e.tick(m)
	if len(e.rt.KeysSent) != 0 {
		t.Fatalf("ordinary event interrupted busy worker: %+v", e.rt.KeysSent)
	}

	// Spec change while w1 is WaitingPermission must NOT send escape.
	e.rt.Set("block:w1", runtime.Status{State: runtime.WaitingPermission, OwnerPID: 201, ForegroundPID: 201})
	e.ok(board.ActorCoordinator, "task_update", "T1", map[string]any{
		"spec": map[string]any{"scope": "narrower scope", "forbidden": "f", "depends_on": []string{}, "done_definition": "d2", "delivery": "e"},
	}, "")
	e.tick(m)
	if len(e.rt.KeysSent) != 0 {
		t.Fatalf("must not interrupt WaitingPermission: %+v", e.rt.KeysSent)
	}
	if len(e.deliveries("w1")) != 2 {
		t.Fatalf("spec change should queue delivery for w1, got %d", len(e.deliveries("w1")))
	}

	// Once w1 returns to Busy (not waiting on permission), Monitor sends claude's
	// escape + ctrl+u, transitions w1 to Idle, and dispatches the update pointer.
	e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 201, ForegroundPID: 201})
	e.tick(m)
	if len(e.rt.KeysSent) != 1 || e.rt.KeysSent[0].Block != "block:w1" || !slices.Equal(e.rt.KeysSent[0].Keys, []string{"escape", "ctrl+u"}) {
		t.Fatalf("KeysSent = %+v, want [escape ctrl+u] on block:w1", e.rt.KeysSent)
	}
	if got := e.deliveries("w1")[1].State; got != board.DeliverySent {
		t.Fatalf("spec update delivery state = %s, want sent right after interrupt", got)
	}
}

func TestCancelSoftInterruptsBusyWorker(t *testing.T) {
	e := newEnv(t)
	e.registerRole("w1", board.RoleWorker, "droid", 301)
	e.rt.Idle("block:w1", 301)

	m := acquireControl(t, e)
	defer m.Close()

	e.ok(board.ActorCoordinator, "assign", "T1", map[string]any{"worker": "w1", "agent": "droid", "base_commit": "base0"}, "")
	e.tick(m)
	e.ok("w1", "ack", "", map[string]any{"delivery_id": e.deliveries("w1")[0].ID}, "")
	e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
	e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 301, ForegroundPID: 301})

	e.ok(board.ActorCoordinator, "cancel", "T1", nil, "no longer needed")
	e.tick(m)
	if len(e.rt.KeysSent) != 1 || e.rt.KeysSent[0].Block != "block:w1" || !slices.Equal(e.rt.KeysSent[0].Keys, []string{"escape"}) {
		t.Fatalf("cancel KeysSent = %+v, want [escape] on block:w1", e.rt.KeysSent)
	}
	// A second tick does not send escape again.
	e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 301, ForegroundPID: 301})
	e.tick(m)
	if len(e.rt.KeysSent) != 1 {
		t.Fatalf("cancel must interrupt at most once: %+v", e.rt.KeysSent)
	}
}
