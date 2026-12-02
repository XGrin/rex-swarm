package monitor

import (
	"context"
	"strings"
	"testing"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
)

func (e *env) monitorWithCfg(cfg Config) *Monitor {
	e.t.Helper()
	if cfg.AckTimeout <= 0 {
		cfg.AckTimeout = time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return e.now }
	}
	m, err := Acquire(e.s, e.rt, cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { m.Close() })
	return m
}

func TestRexIntervalLimitsQueriesAndBackoff(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.register("w2", 200)
	e.assign("w1")
	// w1 has pending delivery and is busy; w2 has no pending delivery.
	e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 100, ForegroundPID: 100})
	e.rt.Idle("block:w2", 200)

	m := e.monitorWithCfg(Config{
		RexInterval:    5 * time.Second,
		HealthInterval: 30 * time.Second,
		StallAfter:     60 * time.Second,
	})

	// t=0: initial health queries w1, w2 (+2), dispatch queries w1 (+1) = 3.
	e.tick(m)
	if e.rt.Queries != 3 {
		t.Fatalf("t=0 queries = %d, want 3", e.rt.Queries)
	}

	// t=2s, 4s: neither health (30s) nor rex (5s) is due -> 0 queries.
	e.now = e.now.Add(2 * time.Second)
	e.tick(m)
	e.now = e.now.Add(2 * time.Second)
	e.tick(m)
	if e.rt.Queries != 3 {
		t.Fatalf("t=4s queries = %d, want 3", e.rt.Queries)
	}

	// t=5s: rex is due for w1 (pending), w2 has no pending -> +1 query.
	e.now = e.now.Add(1 * time.Second)
	e.tick(m)
	if e.rt.Queries != 4 {
		t.Fatalf("t=5s queries = %d, want 4", e.rt.Queries)
	}

	// Unknown status keeps delivery pending and backs off to 2*rex_interval (10s).
	e.rt.Set("block:w1", runtime.Status{State: runtime.Unknown})
	e.now = e.now.Add(5 * time.Second) // t=10s
	e.tick(m)
	if e.rt.Queries != 5 {
		t.Fatalf("t=10s queries = %d, want 5", e.rt.Queries)
	}
	if d := e.deliveries("w1")[0]; d.State != board.DeliveryPending {
		t.Fatalf("delivery state = %s, want pending", d.State)
	}
	// At t=15s (5s later), backoff (10s) prevents query.
	e.now = e.now.Add(5 * time.Second)
	e.tick(m)
	if e.rt.Queries != 5 {
		t.Fatalf("t=15s backoff queries = %d, want 5", e.rt.Queries)
	}
	// At t=20s (10s since t=10s), backoff elapsed -> queries again.
	e.now = e.now.Add(5 * time.Second)
	e.tick(m)
	if e.rt.Queries != 6 {
		t.Fatalf("t=20s queries = %d, want 6", e.rt.Queries)
	}
}

func TestHealthDetectsExitedAndUnknown(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.register("w2", 200)
	e.ok(board.ActorCore, "member_register", "", map[string]any{
		"member": board.ActorCoordinator, "role": board.RoleCoordinator, "agent": "droid", "block_id": "block:coord", "pid": 300,
	}, "")
	e.rt.Idle("block:w1", 100)
	e.rt.Idle("block:w2", 200)
	e.rt.Idle("block:coord", 300)

	m := e.monitorWithCfg(Config{
		RexInterval:    5 * time.Second,
		HealthInterval: 30 * time.Second,
		StallAfter:     60 * time.Second,
	})
	e.tick(m)

	// w1 exits, w2 becomes unknown (neither has a pending delivery).
	e.rt.Set("block:w1", runtime.Status{State: runtime.Exited, OwnerPID: 100})
	e.rt.Set("block:w2", runtime.Status{State: runtime.Unknown})

	// Before health_interval (10s): not detected yet.
	e.now = e.now.Add(10 * time.Second)
	e.tick(m)
	if st := e.state(); st.Members["w1"].RuntimeState == "exited" || st.Members["w2"].RuntimeState == "unknown" {
		t.Fatalf("health ran early: w1=%s w2=%s", st.Members["w1"].RuntimeState, st.Members["w2"].RuntimeState)
	}

	// At health_interval (30s): both detected, coordinator woken for w1 exit.
	e.now = e.now.Add(20 * time.Second)
	e.tick(m)
	st := e.state()
	if st.Members["w1"].RuntimeState != "exited" {
		t.Fatalf("w1 runtime_state = %s, want exited", st.Members["w1"].RuntimeState)
	}
	if st.Members["w2"].RuntimeState != "unknown" {
		t.Fatalf("w2 runtime_state = %s, want unknown", st.Members["w2"].RuntimeState)
	}
	if len(e.rt.Submitted) != 1 || e.rt.Submitted[0].Block != "block:coord" {
		t.Fatalf("expected coordinator notification for exited w1, got %+v", e.rt.Submitted)
	}
}

func TestStallNudgesLongestIdleWakeableMemberOnceAndResetsOnStateChange(t *testing.T) {
	e := newEnv(t)
	e.ok(board.ActorCoordinator, "task_create", "T2", map[string]any{"spec": map[string]any{
		"scope": "b.go", "forbidden": "none", "depends_on": []string{}, "done_definition": "tests pass", "delivery": "evidence",
	}}, "")
	e.register("w1", 100)
	e.register("w2", 200)
	e.assign("w1")
	e.ok(board.ActorCoordinator, "assign", "T2", map[string]any{"worker": "w2", "agent": "droid-a", "base_commit": "base0"}, "")
	e.rt.Idle("block:w1", 100)
	e.rt.Idle("block:w2", 200)

	m := e.monitorWithCfg(Config{
		RexInterval:    5 * time.Second,
		HealthInterval: 30 * time.Second,
		StallAfter:     60 * time.Second,
	})
	e.tick(m)
	// Ack and start both; w2 starts 10s later so w1 has older progress.
	d1 := e.deliveries("w1")[0]
	d2 := e.deliveries("w2")[0]
	e.ok("w1", "ack", "", map[string]any{"delivery_id": d1.ID}, "")
	e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
	e.now = e.now.Add(10 * time.Second)
	e.ok("w2", "ack", "", map[string]any{"delivery_id": d2.ID}, "")
	e.ok("w2", "task_start", "T2", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
	e.rt.Submitted = nil

	// Non-business runtime_state event should not reset quiet timer.
	e.now = e.now.Add(30 * time.Second)
	e.tick(m)
	if e.count("stall") != 0 {
		t.Fatalf("stalled too early at 30s")
	}

	// Cross 60s threshold since T2 task_start -> nudges w1 (oldest progress).
	e.now = e.now.Add(35 * time.Second)
	e.tick(m)
	if e.count("stall") != 1 {
		t.Fatalf("stall count = %d, want 1", e.count("stall"))
	}
	if len(e.rt.Submitted) != 1 || e.rt.Submitted[0].Block != "block:w1" {
		t.Fatalf("expected stall nudge to w1, got %+v", e.rt.Submitted)
	}

	// Repeated ticks with no state change must not emit a second stall.
	e.now = e.now.Add(70 * time.Second)
	e.tick(m)
	if e.count("stall") != 1 {
		t.Fatalf("stall repeated without state change: %d", e.count("stall"))
	}

	// Monitor restart must not repeat the same stall.
	_ = m.Close()
	m2 := e.monitorWithCfg(Config{
		RexInterval:    5 * time.Second,
		HealthInterval: 30 * time.Second,
		StallAfter:     60 * time.Second,
	})
	e.tick(m2)
	if e.count("stall") != 1 {
		t.Fatalf("stall repeated after monitor restart: %d", e.count("stall"))
	}

	// State change: w1 becomes busy, then idle again; after StallAfter, stall is allowed again.
	e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 100, ForegroundPID: 100})
	e.now = e.now.Add(30 * time.Second)
	e.tick(m2)
	e.rt.Idle("block:w1", 100)
	e.now = e.now.Add(30 * time.Second)
	e.tick(m2)
	if e.count("stall") != 1 {
		t.Fatalf("stalled immediately after busy->idle: %d", e.count("stall"))
	}
	e.now = e.now.Add(65 * time.Second)
	e.tick(m2)
	if e.count("stall") != 2 {
		t.Fatalf("expected second stall after state change, got %d", e.count("stall"))
	}
}

func TestStallSkipsBusyUnknownAndWaitingPermission(t *testing.T) {
	t.Run("busy blocks stall", func(t *testing.T) {
		e := newEnv(t)
		e.register("w1", 100)
		e.assign("w1")
		e.rt.Idle("block:w1", 100)
		m := e.monitorWithCfg(Config{StallAfter: 60 * time.Second})
		e.tick(m)
		d := e.deliveries("w1")[0]
		e.ok("w1", "ack", "", map[string]any{"delivery_id": d.ID}, "")
		e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")

		e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 100, ForegroundPID: 100})
		e.now = e.now.Add(90 * time.Second)
		e.tick(m)
		if e.count("stall") != 0 {
			t.Fatalf("stalled while member busy")
		}
	})

	t.Run("unknown is not quiet", func(t *testing.T) {
		e := newEnv(t)
		e.register("w1", 100)
		e.assign("w1")
		e.rt.Idle("block:w1", 100)
		m := e.monitorWithCfg(Config{StallAfter: 60 * time.Second})
		e.tick(m)
		d := e.deliveries("w1")[0]
		e.ok("w1", "ack", "", map[string]any{"delivery_id": d.ID}, "")
		e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")

		e.rt.Set("block:w1", runtime.Status{State: runtime.Unknown})
		e.now = e.now.Add(90 * time.Second)
		e.tick(m)
		if e.count("stall") != 0 {
			t.Fatalf("stalled while member unknown")
		}
	})

	t.Run("waiting_permission not woken, other wakeable worker is", func(t *testing.T) {
		e := newEnv(t)
		e.ok(board.ActorCoordinator, "task_create", "T2", map[string]any{"spec": map[string]any{
			"scope": "b.go", "forbidden": "none", "depends_on": []string{}, "done_definition": "tests pass", "delivery": "evidence",
		}}, "")
		e.register("w1", 100)
		e.register("w2", 200)
		e.assign("w1")
		e.ok(board.ActorCoordinator, "assign", "T2", map[string]any{"worker": "w2", "agent": "droid-a", "base_commit": "base0"}, "")
		e.rt.Idle("block:w1", 100)
		e.rt.Idle("block:w2", 200)
		m := e.monitorWithCfg(Config{StallAfter: 60 * time.Second})
		e.tick(m)
		e.ok("w1", "ack", "", map[string]any{"delivery_id": e.deliveries("w1")[0].ID}, "")
		e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
		e.ok("w2", "ack", "", map[string]any{"delivery_id": e.deliveries("w2")[0].ID}, "")
		e.ok("w2", "task_start", "T2", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
		e.rt.Submitted = nil

		e.rt.Set("block:w1", runtime.Status{State: runtime.WaitingPermission, OwnerPID: 100, ForegroundPID: 100})
		e.now = e.now.Add(65 * time.Second)
		e.tick(m)
		if e.count("stall") != 1 {
			t.Fatalf("stall count = %d, want 1", e.count("stall"))
		}
		if len(e.rt.Submitted) != 1 || e.rt.Submitted[0].Block != "block:w2" {
			t.Fatalf("expected w2 woken instead of waiting_permission w1, got %+v", e.rt.Submitted)
		}
	})
}

func TestStallAllWaitingUserNotifiesCoordinatorOnly(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.ok(board.ActorCore, "member_register", "", map[string]any{
		"member": board.ActorCoordinator, "role": board.RoleCoordinator, "agent": "droid", "block_id": "block:coord", "pid": 300,
	}, "")
	e.assign("w1")
	e.rt.Idle("block:w1", 100)
	e.rt.Idle("block:coord", 300)

	m := e.monitorWithCfg(Config{StallAfter: 60 * time.Second})
	e.tick(m)
	d := e.deliveries("w1")[0]
	e.ok("w1", "ack", "", map[string]any{"delivery_id": d.ID}, "")
	e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
	e.rt.Submitted = nil

	e.rt.Set("block:w1", runtime.Status{State: runtime.WaitingPermission, OwnerPID: 100, ForegroundPID: 100})
	e.now = e.now.Add(65 * time.Second)
	e.tick(m)
	if e.count("stall") != 1 {
		t.Fatalf("stall count = %d, want 1", e.count("stall"))
	}
	if len(e.rt.Submitted) != 1 || e.rt.Submitted[0].Block != "block:coord" || !strings.Contains(e.rt.Submitted[0].Text, "Swarm coordinator:") {
		t.Fatalf("expected only coordinator woken, got %+v", e.rt.Submitted)
	}

	// Subsequent tick must not loop.
	e.now = e.now.Add(65 * time.Second)
	if err := m.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.count("stall") != 1 || len(e.rt.Submitted) != 1 {
		t.Fatalf("stall looped: count=%d submitted=%+v", e.count("stall"), e.rt.Submitted)
	}
}

func TestStallDependencyDeadlockNotifiesCoordinator(t *testing.T) {
	e := newEnv(t)
	e.ok(board.ActorCoordinator, "task_create", "T2", map[string]any{"spec": map[string]any{
		"scope": "b.go", "forbidden": "none", "depends_on": []string{"T1"}, "done_definition": "tests pass", "delivery": "evidence",
	}}, "")
	e.ok(board.ActorCore, "member_register", "", map[string]any{
		"member": board.ActorCoordinator, "role": board.RoleCoordinator, "agent": "droid", "block_id": "block:coord", "pid": 300,
	}, "")
	e.ok(board.ActorCoordinator, "fail", "T1", nil, "cannot fix")
	e.rt.Idle("block:coord", 300)

	m := e.monitorWithCfg(Config{StallAfter: 60 * time.Second})
	e.now = e.now.Add(65 * time.Second)
	e.tick(m)
	if e.count("stall") != 1 {
		t.Fatalf("stall count = %d, want 1", e.count("stall"))
	}
	if len(e.rt.Submitted) != 1 || e.rt.Submitted[0].Block != "block:coord" {
		t.Fatalf("expected coordinator notified on deadlock, got %+v", e.rt.Submitted)
	}
}

func TestStallDoesNotWakeIdleWorkerWhenWaitingCoordinator(t *testing.T) {
	t.Run("blocked question notifies coordinator not idle worker", func(t *testing.T) {
		e := newEnv(t)
		e.register("w1", 100)
		e.ok(board.ActorCore, "member_register", "", map[string]any{
			"member": board.ActorCoordinator, "role": board.RoleCoordinator, "agent": "droid", "block_id": "block:coord", "pid": 300,
		}, "")
		e.assign("w1")
		e.rt.Idle("block:w1", 100)
		e.rt.Idle("block:coord", 300)
		m := e.monitorWithCfg(Config{StallAfter: 60 * time.Second})
		e.tick(m)
		d := e.deliveries("w1")[0]
		e.ok("w1", "ack", "", map[string]any{"delivery_id": d.ID}, "")
		e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
		e.ok("w1", "question", "T1", map[string]any{"blocking": true}, "need help")
		e.tick(m)
		// Acknowledge coordinator's question delivery so only stall matters next.
		for _, cd := range e.deliveries(board.ActorCoordinator) {
			if cd.State == board.DeliverySent {
				e.ok(board.ActorCoordinator, "ack", "", map[string]any{"delivery_id": cd.ID}, "")
			}
		}
		e.rt.Submitted = nil

		e.now = e.now.Add(65 * time.Second)
		e.tick(m)
		if e.count("stall") != 1 {
			t.Fatalf("stall count = %d, want 1", e.count("stall"))
		}
		if len(e.rt.Submitted) != 1 || e.rt.Submitted[0].Block != "block:coord" {
			t.Fatalf("expected coordinator notified, got %+v", e.rt.Submitted)
		}
	})

	t.Run("review_pending without verifier notifies coordinator not idle worker", func(t *testing.T) {
		e := newEnv(t)
		e.register("w1", 100)
		e.ok(board.ActorCore, "member_register", "", map[string]any{
			"member": board.ActorCoordinator, "role": board.RoleCoordinator, "agent": "droid", "block_id": "block:coord", "pid": 300,
		}, "")
		e.assign("w1")
		e.rt.Idle("block:w1", 100)
		e.rt.Idle("block:coord", 300)
		m := e.monitorWithCfg(Config{StallAfter: 60 * time.Second})
		e.tick(m)
		e.ok("w1", "ack", "", map[string]any{"delivery_id": e.deliveries("w1")[0].ID}, "")
		e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
		e.ok("w1", "evidence", "T1", map[string]any{
			"assignment_epoch": 1, "spec_version": 1, "base_commit": "base0", "head_commit": "head1",
			"tests": []map[string]any{{"command": "go test", "exit_code": 0, "log": "/tmp/t.log"}},
		}, "done")
		e.tick(m)
		for _, cd := range e.deliveries(board.ActorCoordinator) {
			if cd.State == board.DeliverySent {
				e.ok(board.ActorCoordinator, "ack", "", map[string]any{"delivery_id": cd.ID}, "")
			}
		}
		e.rt.Submitted = nil

		e.now = e.now.Add(65 * time.Second)
		e.tick(m)
		if e.count("stall") != 1 {
			t.Fatalf("stall count = %d, want 1", e.count("stall"))
		}
		if len(e.rt.Submitted) != 1 || e.rt.Submitted[0].Block != "block:coord" {
			t.Fatalf("expected coordinator notified, got %+v", e.rt.Submitted)
		}
	})

	t.Run("multi-member skips idle worker with no actionable task", func(t *testing.T) {
		e := newEnv(t)
		e.ok(board.ActorCoordinator, "task_create", "T2", map[string]any{"spec": map[string]any{
			"scope": "b.go", "forbidden": "none", "depends_on": []string{}, "done_definition": "tests pass", "delivery": "evidence",
		}}, "")
		e.register("w1", 100)
		e.register("w2", 200)
		e.assign("w1")
		e.ok(board.ActorCoordinator, "assign", "T2", map[string]any{"worker": "w2", "agent": "droid-a", "base_commit": "base0"}, "")
		e.rt.Idle("block:w1", 100)
		e.rt.Idle("block:w2", 200)
		m := e.monitorWithCfg(Config{StallAfter: 60 * time.Second})
		e.tick(m)
		e.ok("w1", "ack", "", map[string]any{"delivery_id": e.deliveries("w1")[0].ID}, "")
		e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
		// w1 submits evidence so T1 is review_pending (not w1's turn), while w2 is running T2.
		e.ok("w1", "evidence", "T1", map[string]any{
			"assignment_epoch": 1, "spec_version": 1, "base_commit": "base0", "head_commit": "head1",
			"tests": []map[string]any{{"command": "go test", "exit_code": 0, "log": "/tmp/t.log"}},
		}, "done")
		e.now = e.now.Add(5 * time.Second)
		e.ok("w2", "ack", "", map[string]any{"delivery_id": e.deliveries("w2")[0].ID}, "")
		e.ok("w2", "task_start", "T2", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
		e.rt.Submitted = nil

		e.now = e.now.Add(65 * time.Second)
		e.tick(m)
		if e.count("stall") != 1 {
			t.Fatalf("stall count = %d, want 1", e.count("stall"))
		}
		if len(e.rt.Submitted) != 1 || e.rt.Submitted[0].Block != "block:w2" {
			t.Fatalf("expected w2 woken (not idle w1), got %+v", e.rt.Submitted)
		}
	})
}

func TestStallCoordinatorDoesNotLoopAfterAckAndBusyIdle(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.ok(board.ActorCore, "member_register", "", map[string]any{
		"member": board.ActorCoordinator, "role": board.RoleCoordinator, "agent": "droid", "block_id": "block:coord", "pid": 300,
	}, "")
	e.assign("w1")
	e.rt.Idle("block:w1", 100)
	e.rt.Idle("block:coord", 300)

	m := e.monitorWithCfg(Config{StallAfter: 60 * time.Second, HealthInterval: 30 * time.Second})
	e.tick(m)
	e.ok("w1", "ack", "", map[string]any{"delivery_id": e.deliveries("w1")[0].ID}, "")
	e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
	e.rt.Submitted = nil

	e.rt.Set("block:w1", runtime.Status{State: runtime.WaitingPermission, OwnerPID: 100, ForegroundPID: 100})
	e.now = e.now.Add(65 * time.Second)
	e.tick(m)
	if e.count("stall") != 1 {
		t.Fatalf("stall count = %d, want 1", e.count("stall"))
	}
	// Coordinator acks the stall delivery and goes busy -> idle.
	cd := e.deliveries(board.ActorCoordinator)[0]
	e.ok(board.ActorCoordinator, "ack", "", map[string]any{"delivery_id": cd.ID}, "")
	e.rt.Set("block:coord", runtime.Status{State: runtime.Busy, OwnerPID: 300, ForegroundPID: 300})
	e.now = e.now.Add(30 * time.Second)
	e.tick(m)
	e.rt.Idle("block:coord", 300)
	e.now = e.now.Add(30 * time.Second)
	e.tick(m)

	// Another 65s passes with w1 still waiting_permission: must NOT re-stall coordinator.
	e.now = e.now.Add(65 * time.Second)
	e.tick(m)
	if e.count("stall") != 1 {
		t.Fatalf("coordinator stall looped after ack/busy->idle: count=%d", e.count("stall"))
	}
}

func TestStallWithActiveDeliveryDoesNotPollRexEvery2s(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.assign("w1")
	e.rt.Idle("block:w1", 100)
	m := e.monitorWithCfg(Config{
		RexInterval:    5 * time.Second,
		HealthInterval: 30 * time.Second,
		StallAfter:     60 * time.Second,
	})
	e.tick(m) // sends delivery 1 (now state=sent, unacked)

	// Advance past StallAfter (60s) and run health once at 65s.
	e.now = e.now.Add(65 * time.Second)
	e.tick(m)
	before := e.rt.Queries

	// Next 2s ticks within HealthInterval must do 0 Rex queries.
	for i := 0; i < 5; i++ {
		e.now = e.now.Add(2 * time.Second)
		e.tick(m)
	}
	if e.rt.Queries != before {
		t.Fatalf("checkStall polled Rex on 2s ticks: before=%d after=%d", before, e.rt.Queries)
	}
}

func TestTimeoutDefaultsCoverRexSubmitWindow(t *testing.T) {
	e := newEnv(t)
	m := e.monitor()
	if m.cfg.StatusTimeout < 10*time.Second || m.cfg.SubmitTimeout < 15*time.Second {
		t.Fatalf("timeouts too short for Rex: status=%v submit=%v", m.cfg.StatusTimeout, m.cfg.SubmitTimeout)
	}
}
