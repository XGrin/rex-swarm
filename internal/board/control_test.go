package board

import "testing"

func controlResources() map[string]any {
	return map[string]any{"resources": []map[string]any{
		{"kind": "window", "name": "w1", "action": TeardownClosed},
		{"kind": "worktree", "name": "/w/w1", "action": TeardownRemoved},
		{"kind": "branch", "name": "swarm/s1/T2", "action": TeardownKept, "reason": "commits are not merged"},
	}}
}

func TestStopIsAControlBitNotAPhase(t *testing.T) {
	h := newHarness(t)
	h.create("T1")
	h.assign("T1", "w1", "base0")

	h.reject(Unauthorized, "w1", "stop", "", nil)
	h.reject(InvalidArgument, ActorCoordinator, "stop", "", map[string]any{"force": true})
	// Teardown before stopping would race an active scheduler.
	h.reject(StateConflict, ActorCoordinator, "teardown", "", controlResources())
	h.ok(ActorCoordinator, "stop", "", nil)
	if st := h.state(); !st.Control.Stopped || st.Phase != PhaseActive {
		t.Fatalf("stopped=%v phase=%s, want the control bit set and phase unchanged", st.Control.Stopped, st.Phase)
	}
	// The task is untouched: stopping scheduling is not a cancellation.
	h.wantState("T1", Assigned)
	h.reject(StateConflict, ActorCoordinator, "stop", "", nil)

	h.reject(Unauthorized, "w1", "resume_scheduling", "", nil)
	h.ok(ActorUser, "resume_scheduling", "", nil)
	if h.state().Control.Stopped {
		t.Fatal("resume_scheduling did not clear the control bit")
	}
	h.reject(StateConflict, ActorCoordinator, "resume_scheduling", "", nil)
}

func TestTeardownRequiresStoppedOrFinished(t *testing.T) {
	h := newHarness(t)
	h.create("T1")

	// Active swarm, scheduling not stopped: refused before any resource moves.
	h.reject(StateConflict, ActorCoordinator, "teardown", "", controlResources())
	h.reject(Unauthorized, "w1", "teardown", "", controlResources())

	h.ok(ActorCoordinator, "stop", "", nil)
	h.reject(InvalidArgument, ActorCoordinator, "teardown", "", map[string]any{"resources": []map[string]any{
		{"kind": "worktree", "name": "/w/w1", "action": TeardownKept},
	}})
	h.reject(InvalidArgument, ActorCoordinator, "teardown", "", map[string]any{"resources": []map[string]any{
		{"kind": "worktree", "name": "/w/w1", "action": "deleted"},
	}})
	h.ok(ActorCoordinator, "teardown", "", controlResources())
	// Repeating teardown is the normal path and records another audit event.
	h.ok(ActorCoordinator, "teardown", "", map[string]any{"resources": []map[string]any{}})
}

func TestTeardownAfterTerminalPhase(t *testing.T) {
	h := newHarness(t)
	h.create("T1")
	h.ok(ActorUser, "cancel", "", nil)
	if h.state().Phase != PhaseCancelled {
		t.Fatalf("phase %s", h.state().Phase)
	}
	// Stopping after cancellation is refused, but teardown is allowed.
	h.reject(StateConflict, ActorCoordinator, "stop", "", nil)
	h.ok(ActorUser, "teardown", "", controlResources())
}
