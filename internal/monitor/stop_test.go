package monitor

import (
	"fmt"
	"testing"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
)

// noteTo posts a plain note addressed to member, which normally becomes a
// delivery for that member.
func (e *env) noteTo(member string) {
	e.t.Helper()
	e.n++
	if _, err := e.s.Append(board.Request{
		RequestID: fmt.Sprintf("note-%d", e.n), From: board.ActorCoordinator,
		To: []string{member}, Type: "note", Body: "ping",
	}); err != nil {
		e.t.Fatal(err)
	}
}

// Stop holds both deriving and dispatching: no delivery is created for a new
// event and no pointer is typed until scheduling is resumed.
func TestStopHoldsDeliveriesUntilResume(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.assign("w1")
	e.rt.Idle("block:w1", 100)
	m := e.monitor()
	e.tick(m)
	e.wantSubmissions(1)
	first := e.deliveries("w1")[0]
	e.ok("w1", "ack", "", map[string]any{"delivery_id": first.ID}, "")

	e.ok(board.ActorCoordinator, "stop", "", nil, "")
	if !e.state().Control.Stopped {
		t.Fatal("stop did not set the control bit")
	}
	e.noteTo("w1")
	e.tick(m)
	e.wantSubmissions(1)
	if got := len(e.deliveries("w1")); got != 1 {
		t.Fatalf("stop created %d deliveries, want only the acknowledged one", got-1)
	}
	e.tick(m)
	e.wantSubmissions(1)

	e.ok(board.ActorCoordinator, "resume_scheduling", "", nil, "")
	e.tick(m)
	e.wantSubmissions(2)
	if got := len(e.deliveries("w1")); got != 2 {
		t.Fatalf("after resume w1 has %d deliveries, want 2", got)
	}
}

// A delivery already pending when stop arrives waits for resume, even after
// its member becomes idle and safe to wake.
func TestStopHoldsPendingDelivery(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.assign("w1")
	e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 100, ForegroundPID: 100})
	m := e.monitor()
	e.tick(m)
	e.wantSubmissions(0)
	ds := e.deliveries("w1")
	if len(ds) != 1 || ds[0].State != board.DeliveryPending {
		t.Fatalf("deliveries before stop: %+v", ds)
	}

	e.ok(board.ActorCoordinator, "stop", "", nil, "")
	e.rt.Idle("block:w1", 100)
	e.tick(m)
	e.tick(m)
	e.wantSubmissions(0)
	if got := e.deliveries("w1")[0].State; got != board.DeliveryPending {
		t.Fatalf("delivery became %s while stopped, want pending", got)
	}

	e.ok(board.ActorCoordinator, "resume_scheduling", "", nil, "")
	e.tick(m)
	e.wantSubmissions(1)
}
