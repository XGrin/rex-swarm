package board

import "testing"

func gate(h *harness, commit, target string, exit int) map[string]any {
	return map[string]any{"commit": commit, "target_head": target, "test_exit_code": exit, "test_log": "logs/gate.log"}
}

func TestIntegrationIsSerial(t *testing.T) {
	h := newHarness(t)
	h.create("T1")
	h.create("T2")
	for _, id := range []string{"T1", "T2"} {
		h.assign(id, "w"+id, "base0")
		h.start(id, "w"+id)
		h.evidence(id, "w"+id, "head-"+id)
		h.review(id, "v1")
		h.verdict(id, "v1", "pass")
	}
	h.reject(StateConflict, ActorCore, "integration", "T1", map[string]any{"integration_commit": "i1", "previous_commit": "base0", "test_exit_code": 1})
	h.reject(StaleEvidence, ActorCore, "integration", "T1", map[string]any{"integration_commit": "i1", "previous_commit": "elsewhere", "test_exit_code": 0})
	h.ok(ActorCore, "integration", "T1", map[string]any{"integration_commit": "i1", "previous_commit": "base0", "test_exit_code": 0})
	// T2 was merged on the old head by a concurrent run: rejected.
	h.reject(StaleEvidence, ActorCore, "integration", "T2", map[string]any{"integration_commit": "i2", "previous_commit": "base0", "test_exit_code": 0})
	h.ok(ActorCore, "integration", "T2", map[string]any{"integration_commit": "i2", "previous_commit": "i1", "test_exit_code": 0})
	if got := h.state().Swarm.IntegrationHead; got != "i2" {
		t.Fatalf("integration head %s", got)
	}
}

func TestGateApproveMerge(t *testing.T) {
	h := newHarness(t)
	h.create("T1")
	h.create("T2")
	h.assign("T1", "w1", "base0")
	h.deliver("T1", "w1", "v1", "h1", "i1")
	h.ok(ActorCoordinator, "cancel", "T2", nil, body("not needed"))

	h.reject(StateConflict, ActorCoordinator, "gate", "", gate(h, "i1", "main0", 1))
	h.reject(StaleEvidence, ActorCoordinator, "gate", "", gate(h, "old", "main0", 0))
	h.reject(Unauthorized, "w1", "gate", "", gate(h, "i1", "main0", 0))
	h.reject(StateConflict, ActorCoordinator, "merged", "", map[string]any{"commit": "i1", "previous_target_head": "main0"})
	h.ok(ActorCoordinator, "gate", "", gate(h, "i1", "main0", 0))
	if s := h.state(); s.Phase != PhaseAwaitingApproval || s.Swarm.Gate.Commit != "i1" {
		t.Fatalf("phase %s gate %+v", s.Phase, s.Swarm.Gate)
	}

	h.reject(Unauthorized, ActorCoordinator, "approve", "", map[string]any{"commit": "i1"})
	h.reject(StaleEvidence, ActorUser, "approve", "", map[string]any{"commit": "other"})
	h.reject(StateConflict, ActorCoordinator, "merged", "", map[string]any{"commit": "i1", "previous_target_head": "main0"})
	h.ok(ActorUser, "approve", "", map[string]any{"commit": "i1"})

	// The target branch moved: gate again, which clears the approval.
	h.ok(ActorCoordinator, "gate", "", gate(h, "i1", "main1", 0))
	if h.state().Swarm.Approval != nil {
		t.Fatal("a new gate must clear the old approval")
	}
	h.ok(ActorUser, "approve", "", map[string]any{"commit": "i1"})
	h.reject(StaleEvidence, ActorCoordinator, "merged", "", map[string]any{"commit": "i1", "previous_target_head": "main0"})
	h.ok(ActorCoordinator, "merged", "", map[string]any{"commit": "i1", "previous_target_head": "main1"})
	if s := h.state(); s.Phase != PhaseCompleted {
		t.Fatalf("phase %s", s.Phase)
	}
	h.reject(StateConflict, ActorCoordinator, "gate", "", gate(h, "i1", "main1", 0))
}

func TestAwaitingApprovalReopens(t *testing.T) {
	setup := func(t *testing.T) *harness {
		h := newHarness(t)
		h.create("T1")
		h.assign("T1", "w1", "base0")
		h.deliver("T1", "w1", "v1", "h1", "i1")
		h.ok(ActorCoordinator, "gate", "", gate(h, "i1", "main0", 0))
		h.ok(ActorUser, "approve", "", map[string]any{"commit": "i1"})
		return h
	}
	wantActive := func(t *testing.T, h *harness) {
		t.Helper()
		if s := h.state(); s.Phase != PhaseActive || s.Swarm.Gate != nil || s.Swarm.Approval != nil {
			t.Fatalf("phase %s gate %+v approval %+v", s.Phase, s.Swarm.Gate, s.Swarm.Approval)
		}
	}
	t.Run("invalidate", func(t *testing.T) {
		h := setup(t)
		h.ok(ActorCoordinator, "invalidate", "T1", map[string]any{"mode": "review", "reason": "regression"})
		wantActive(t, h)
	})
	t.Run("new task", func(t *testing.T) {
		h := setup(t)
		h.create("T2")
		wantActive(t, h)
	})
}
