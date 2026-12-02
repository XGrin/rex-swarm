package board

import (
	"slices"
	"testing"
)

func (h *harness) register(member, role string, pid int) {
	h.t.Helper()
	h.ok(ActorCore, "member_register", "", map[string]any{"member": member, "role": role, "agent": "droid-a", "block_id": "block:" + member, "pid": pid})
}

func (h *harness) queue(member string) int64 {
	h.t.Helper()
	src := h.ok(ActorCoordinator, "note", "", nil, body("hi "+member))
	return h.ok(ActorMonitor, "delivery_create", "", map[string]any{"member": member, "source_event_ids": []int64{src}})
}

func (h *harness) dispatch(id int64) {
	h.t.Helper()
	gen := h.state().Members[h.state().Deliveries[id].Member].Generation
	h.ok(ActorMonitor, "delivery_dispatch", "", map[string]any{"delivery_id": id, "generation": gen})
}

func (h *harness) sendResult(id int64, result string) {
	h.t.Helper()
	h.ok(ActorMonitor, "delivery_send", "", map[string]any{"delivery_id": id, "result": result})
}

func (h *harness) delivery(id int64) *Delivery {
	h.t.Helper()
	d, ok := h.state().Deliveries[id]
	if !ok {
		h.t.Fatalf("no delivery %d", id)
	}
	return d
}

func TestMemberRegistration(t *testing.T) {
	h := newHarness(t)
	h.reject(Unauthorized, ActorMonitor, "member_register", "", map[string]any{"member": "w1", "role": "worker", "agent": "a", "block_id": "b", "pid": 1})
	h.reject(InvalidArgument, ActorCore, "member_register", "", map[string]any{"member": "w1", "role": "worker", "agent": "a", "block_id": "b"})
	h.reject(InvalidArgument, ActorCore, "member_register", "", map[string]any{"member": "monitor", "role": "worker", "agent": "a", "block_id": "b", "pid": 1})
	h.register("w1", RoleWorker, 100)
	h.reject(StateConflict, ActorCore, "member_register", "", map[string]any{"member": "w1", "role": "verifier", "agent": "a", "block_id": "b", "pid": 2})
	h.register("w1", RoleWorker, 200)
	m := h.state().Members["w1"]
	if m.Generation != 2 || m.PID != 200 || m.RuntimeState != "starting" {
		t.Fatalf("%+v", m)
	}
	h.reject(InvalidArgument, ActorCore, "member_register", "", map[string]any{"member": "w2", "role": "worker", "agent": "a", "block_id": "-x", "pid": 1})
	h.reject(InvalidArgument, ActorCore, "member_register", "", map[string]any{"member": "w2", "role": "worker", "agent": "a", "block_id": "b", "session_id": "--all", "pid": 1})
	h.reject(InvalidArgument, ActorCore, "member_register", "", map[string]any{"member": "coordinator", "role": "worker", "agent": "a", "block_id": "b", "pid": 1})
	h.reject(InvalidArgument, ActorCore, "member_register", "", map[string]any{"member": "c1", "role": "coordinator", "agent": "a", "block_id": "b", "pid": 1})
	h.register(ActorCoordinator, RoleCoordinator, 300)
	h.ok(ActorCoordinator, "member_register", "", map[string]any{"member": "v1", "role": "verifier", "agent": "codex", "block_id": "b", "pid": 4, "worktree": "/wt/v1"})
	if m := h.state().Members["v1"]; m.Worktree != "/wt/v1" {
		t.Fatalf("%+v", m)
	}
}

func TestDeliveryLifecycle(t *testing.T) {
	h := newHarness(t)
	h.register("w1", RoleWorker, 100)
	d := h.queue("w1")
	h.dispatch(d)
	h.sendResult(d, DeliverySent)
	h.reject(Unauthorized, "w2", "ack", "", map[string]any{"delivery_id": d})
	h.ok("w1", "ack", "", map[string]any{"delivery_id": d})
	if got := h.delivery(d); got.State != DeliveryAcked || got.SentAt == "" || got.AckAt == "" {
		t.Fatalf("%+v", got)
	}
	h.reject(StateConflict, "w1", "ack", "", map[string]any{"delivery_id": d})
}

func TestDeliveryMergeAndQueue(t *testing.T) {
	h := newHarness(t)
	h.register("w1", RoleWorker, 100)
	first := h.queue("w1")
	if merged := h.queue("w1"); h.state().Deliveries[merged] != nil {
		t.Fatal("a second message while unsent must merge into the pending delivery")
	}
	if got := h.delivery(first); len(got.Sources) != 2 {
		t.Fatalf("sources = %v", got.Sources)
	}
	h.dispatch(first)
	h.sendResult(first, DeliverySent)
	second := h.queue("w1")
	if got := h.delivery(second); got.State != DeliveryPending {
		t.Fatalf("queued delivery is %s", got.State)
	}
	h.reject(StateConflict, ActorMonitor, "delivery_dispatch", "", map[string]any{"delivery_id": second, "generation": 1})
	h.ok("w1", "ack", "", map[string]any{"delivery_id": first})
	h.dispatch(second)
}

func TestDeliveryRules(t *testing.T) {
	t.Run("same source twice", func(t *testing.T) {
		h := newHarness(t)
		h.register("w1", RoleWorker, 100)
		d := h.queue("w1")
		src := h.delivery(d).Sources[0]
		h.reject(StateConflict, ActorMonitor, "delivery_create", "", map[string]any{"member": "w1", "source_event_ids": []int64{src}})
	})
	t.Run("paused member", func(t *testing.T) {
		h := newHarness(t)
		h.register("w1", RoleWorker, 100)
		d := h.queue("w1")
		h.ok(ActorUser, "member_pause", "", map[string]any{"member": "w1"})
		h.reject(StateConflict, ActorMonitor, "delivery_dispatch", "", map[string]any{"delivery_id": d, "generation": 1})
		h.ok(ActorUser, "member_resume", "", map[string]any{"member": "w1"})
		h.dispatch(d)
	})
	t.Run("old generation", func(t *testing.T) {
		h := newHarness(t)
		h.register("w1", RoleWorker, 100)
		sent := h.queue("w1")
		h.dispatch(sent)
		h.sendResult(sent, DeliverySent)
		waiting := h.queue("w1")
		src := h.delivery(sent).Sources[0]
		h.register("w1", RoleWorker, 200)
		if got := h.delivery(sent); got.State != DeliveryCancelled {
			t.Fatalf("delivery seen by the old process is %s", got.State)
		}
		// The unacknowledged message is carried into the unsent delivery.
		if got := h.delivery(waiting); got.State != DeliveryPending || got.Generation != 2 || !slices.Contains(got.Sources, src) {
			t.Fatalf("unsent delivery = %+v", got)
		}
		h.reject(StaleEpoch, ActorMonitor, "delivery_dispatch", "", map[string]any{"delivery_id": waiting, "generation": 1})
		h.reject(StaleEpoch, "w1", "ack", "", map[string]any{"delivery_id": sent})
		h.dispatch(waiting)
	})
	t.Run("ack before the send result is recorded", func(t *testing.T) {
		h := newHarness(t)
		h.register("w1", RoleWorker, 100)
		d := h.queue("w1")
		h.dispatch(d)
		h.ok("w1", "ack", "", map[string]any{"delivery_id": d})
		h.sendResult(d, DeliverySent)
		if got := h.delivery(d); got.State != DeliveryAcked {
			t.Fatalf("state = %s", got.State)
		}
	})
	t.Run("ack of a delivery never sent", func(t *testing.T) {
		h := newHarness(t)
		h.register("w1", RoleWorker, 100)
		d := h.queue("w1")
		h.reject(StateConflict, "w1", "ack", "", map[string]any{"delivery_id": d})
	})
	t.Run("failed submits are bounded", func(t *testing.T) {
		h := newHarness(t)
		h.register("w1", RoleWorker, 100)
		d := h.queue("w1")
		for i := 0; i < MaxDeliveryRetries; i++ {
			h.dispatch(d)
			h.sendResult(d, "failed")
		}
		h.reject(StateConflict, ActorMonitor, "delivery_dispatch", "", map[string]any{"delivery_id": d, "generation": 1})
		// A message arriving before the expiry must not be expired with it.
		fresh := h.queue("w1")
		if fresh == d || h.delivery(fresh).State != DeliveryPending || len(h.delivery(d).Sources) != 1 {
			t.Fatalf("new message joined the exhausted delivery: %+v", h.delivery(d))
		}
		h.ok(ActorMonitor, "delivery_expire", "", map[string]any{"delivery_id": d, "reason": "retry limit"})
	})
	t.Run("uncertain needs a person", func(t *testing.T) {
		h := newHarness(t)
		h.register("w1", RoleWorker, 100)
		d := h.queue("w1")
		h.dispatch(d)
		h.sendResult(d, DeliveryUncertain)
		h.reject(StateConflict, ActorMonitor, "delivery_dispatch", "", map[string]any{"delivery_id": d, "generation": 1})
		h.reject(Unauthorized, ActorMonitor, "delivery_retry", "", map[string]any{"delivery_id": d})
		for i := 0; i < MaxDeliveryRetries; i++ {
			h.ok(ActorUser, "delivery_retry", "", map[string]any{"delivery_id": d})
			h.dispatch(d)
			h.sendResult(d, DeliveryUncertain)
		}
		h.reject(StateConflict, ActorUser, "delivery_retry", "", map[string]any{"delivery_id": d})
	})
	t.Run("timeout is recorded once", func(t *testing.T) {
		h := newHarness(t)
		h.register("w1", RoleWorker, 100)
		d := h.queue("w1")
		h.dispatch(d)
		h.sendResult(d, DeliverySent)
		h.reject(StateConflict, ActorUser, "delivery_retry", "", map[string]any{"delivery_id": d})
		h.ok(ActorMonitor, "delivery_timeout", "", map[string]any{"delivery_id": d})
		h.reject(StateConflict, ActorMonitor, "delivery_timeout", "", map[string]any{"delivery_id": d})
		if got := h.delivery(d); got.State != DeliverySent || !got.TimedOut {
			t.Fatalf("%+v", got)
		}
		// An interrupted turn never acknowledges; a person may send it again.
		h.ok(ActorCoordinator, "delivery_retry", "", map[string]any{"delivery_id": d})
		if got := h.delivery(d); got.State != DeliveryPending || got.TimedOut || got.Retries != 1 {
			t.Fatalf("%+v", got)
		}
		h.dispatch(d)
	})
}

// Replacing a member's harness must not lose a message the old process never
// acknowledged, even when nothing else is queued.
func TestReRegisterCarriesUnacknowledgedMessages(t *testing.T) {
	h := newHarness(t)
	h.register("v1", RoleVerifier, 100)
	d := h.queue("v1")
	src := h.delivery(d).Sources[0]
	h.dispatch(d)
	h.sendResult(d, DeliverySent)
	h.ok(ActorMonitor, "delivery_timeout", "", map[string]any{"delivery_id": d})
	reg := h.ok(ActorCoordinator, "member_register", "", map[string]any{"member": "v1", "role": "verifier", "agent": "agy", "block_id": "b2", "pid": 300})
	got := h.delivery(reg)
	if got.State != DeliveryPending || got.Generation != 2 || !slices.Equal(got.Sources, []int64{src}) {
		t.Fatalf("carried delivery %+v", got)
	}
	if st := h.state(); st.Covers("v1", src) != true || len(st.MemberDeliveries("v1")) != 1 {
		t.Fatalf("deliveries of the new generation: %+v", st.MemberDeliveries("v1"))
	}
	h.dispatch(reg)
}
