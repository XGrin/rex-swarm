package acceptance

import (
	"testing"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/monitor"
	"rex-swarm/internal/runtime"
)

// TestA10_PauseAndPermissionGate covers A10. A paused member and a terminal
// waiting for permission are never typed into, and resuming only re-enables
// delivery after the terminal is observed safe again.
func TestA10_PauseAndPermissionGate(t *testing.T) {
	e := newSwarm(t)
	coord := e.cli("coordinator")
	e.createTask("T1")
	e.createTask("T2")
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	coord.must("assign", "--task", "T2", "--worker", "w2", "--agent", "droid", "--base", "HEAD")
	coord.must("member", "register", "--member", "w1", "--role", "worker", "--agent", "droid",
		"--block", "block:w1", "--pid", "401")
	coord.must("member", "register", "--member", "w2", "--role", "worker", "--agent", "droid",
		"--block", "block:w2", "--pid", "402")

	me := newMonitorEnv(e)
	me.idle("w1")
	me.rt.Set("block:w2", runtime.Status{State: runtime.WaitingPermission, OwnerPID: 402, ForegroundPID: 402})
	mon := me.acquire(monitor.Config{AckTimeout: time.Minute})

	// The user takes over w1 before the Monitor wakes it.
	e.cli("user").must("pause", "--member", "w1")
	me.tick(mon)
	if len(me.rt.Submitted) != 0 {
		t.Fatalf("paused or permission-waiting members were typed into: %+v", me.rt.Submitted)
	}
	for _, member := range []string{"w1", "w2"} {
		ds := me.deliveries(member)
		if len(ds) != 1 || ds[0].State != board.DeliveryPending {
			t.Fatalf("%s deliveries %+v, want one pending", member, ds)
		}
	}
	if got := countEvents(t, e.dir, "approve"); got != 0 {
		t.Fatalf("the Monitor approved a permission prompt: %d", got)
	}

	// Resume only re-checks: a busy terminal is still not woken.
	coord.must("resume", "--member", "w1")
	me.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 401, ForegroundPID: 401})
	me.later(time.Minute)
	me.tick(mon)
	if len(me.rt.Submitted) != 0 {
		t.Fatalf("a busy terminal was typed into after resume: %+v", me.rt.Submitted)
	}

	// Once w1 is observed idle it is woken exactly once.
	me.idle("w1")
	me.later(10 * time.Second)
	me.tick(mon)
	if len(me.rt.Submitted) != 1 || me.rt.Submitted[0].Block != "block:w1" {
		t.Fatalf("submissions after w1 became idle: %+v", me.rt.Submitted)
	}
	if ds := me.deliveries("w1"); ds[0].State != board.DeliverySent {
		t.Fatalf("w1 delivery %+v", ds[0])
	}
	// w2 is still waiting for permission.
	if ds := me.deliveries("w2"); ds[0].State != board.DeliveryPending {
		t.Fatalf("w2 was woken while waiting for permission: %+v", ds[0])
	}

	// Permission is granted by a person, not by the Monitor; then w2 is woken.
	me.idle("w2")
	me.later(10 * time.Second)
	me.tick(mon)
	if len(me.rt.Submitted) != 2 || me.rt.Submitted[1].Block != "block:w2" {
		t.Fatalf("submissions after w2 became idle: %+v", me.rt.Submitted)
	}
	if got := countEvents(t, e.dir, "approve"); got != 0 {
		t.Fatalf("approval events %d, want 0", got)
	}
}
