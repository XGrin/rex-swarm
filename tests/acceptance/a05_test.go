package acceptance

import (
	"strconv"
	"testing"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/monitor"
	"rex-swarm/internal/runtime"
)

// TestA05_DeliveryDedupTimeoutAndUnsafeStates covers A05. A repeated request
// does not advance the board twice, an unacknowledged delivery is only marked
// and diagnosed, and busy/blocked/unknown terminals are never typed into.
func TestA05_DeliveryDedupTimeoutAndUnsafeStates(t *testing.T) {
	e := newSwarm(t)
	coord := e.cli("coordinator")
	for _, id := range []string{"T1", "T2", "T3", "T4"} {
		e.createTask(id)
	}

	// The same request id from the same sender is one event.
	first := coord.submit("--request-id", "assign-once", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	second := coord.submit("--request-id", "assign-once", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	if first.EventID == 0 || !second.Duplicate || second.EventID != first.EventID {
		t.Fatalf("duplicate assign: first=%+v second=%+v", first, second)
	}
	if got := countEvents(t, e.dir, "assign"); got != 1 {
		t.Fatalf("assign events %d, want 1", got)
	}
	coord.must("member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")

	me := newMonitorEnv(e)
	me.idle("w1")
	mon := me.acquire(monitor.Config{AckTimeout: time.Minute})
	me.tick(mon)
	if len(me.rt.Submitted) != 1 {
		t.Fatalf("submitted %d pointers, want 1", len(me.rt.Submitted))
	}
	d := me.deliveries("w1")[0]
	if d.State != board.DeliverySent || d.TimedOut {
		t.Fatalf("delivery %+v", d)
	}

	// The ACK timeout is a diagnostic mark, never a resend.
	me.later(2 * time.Minute)
	me.tick(mon)
	if got := countEvents(t, e.dir, "delivery_timeout"); got != 1 {
		t.Fatalf("timeout events %d, want 1", got)
	}
	d = me.deliveries("w1")[0]
	if !d.TimedOut {
		t.Fatalf("delivery was not marked timed out: %+v", d)
	}
	me.tick(mon)
	if got := countEvents(t, e.dir, "delivery_timeout"); got != 1 {
		t.Fatalf("timeout was written twice: %d", got)
	}
	if len(me.rt.Submitted) != 1 {
		t.Fatalf("a timed out delivery was retyped: %d submissions", len(me.rt.Submitted))
	}

	// New messages queue behind the unacknowledged one.
	body := writeFile(t, e.tmp, "queued.txt", "queued message")
	coord.must("post", "--body-file", body, "--to", "w1")
	me.tick(mon)
	if got := len(me.deliveries("w1")); got != 2 {
		t.Fatalf("deliveries after a new message: %d", got)
	}
	if len(me.rt.Submitted) != 1 {
		t.Fatalf("a queued delivery was typed while another was unacknowledged: %d", len(me.rt.Submitted))
	}

	// Busy, waiting_permission and unknown terminals are not woken.
	for i, state := range []string{"T2", "T3", "T4"} {
		member := []string{"w2", "w3", "w4"}[i]
		coord.must("assign", "--task", state, "--worker", member, "--agent", "droid", "--base", "HEAD")
		coord.must("member", "register", "--member", member, "--role", "worker", "--agent", "droid",
			"--block", "block:"+member, "--pid", strconv.Itoa(200+i))
	}
	me.rt.Set("block:w2", runtime.Status{State: runtime.Busy, OwnerPID: 200, ForegroundPID: 200})
	me.rt.Set("block:w3", runtime.Status{State: runtime.WaitingPermission, OwnerPID: 201, ForegroundPID: 201})
	me.rt.Set("block:w4", runtime.Status{State: runtime.Unknown, OwnerPID: 202, ForegroundPID: 202})
	me.tick(mon)
	if len(me.rt.Submitted) != 1 {
		t.Fatalf("unsafe terminals were typed into: %+v", me.rt.Submitted)
	}
	for _, member := range []string{"w2", "w3", "w4"} {
		ds := me.deliveries(member)
		if len(ds) != 1 || ds[0].State != board.DeliveryPending {
			t.Fatalf("%s deliveries %+v, want one pending", member, ds)
		}
		if ds[0].Failures != 0 {
			t.Fatalf("%s delivery recorded a failed submit: %+v", member, ds[0])
		}
	}
}
