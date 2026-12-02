package board

import (
	"encoding/json"
	"testing"
)

func TestHappyPathWithAutomaticRework(t *testing.T) {
	h := newHarness(t)
	h.create("T1")
	h.create("T2", "T1")
	h.wantState("T1", Ready)
	h.wantState("T2", Pending)

	h.assign("T1", "w1", "base0")
	if h.state().Phase != PhaseActive {
		t.Fatal("first assign should activate the swarm")
	}
	h.start("T1", "w1")
	h.evidence("T1", "w1", "head1")
	h.wantState("T1", ReviewPending)
	h.review("T1", "v1")
	h.wantState("T1", Reviewing)
	h.verdict("T1", "v1", "changes")
	if got := h.wantState("T1", ChangesRequested); got.ReworkCount != 1 {
		t.Fatalf("rework_count = %d", got.ReworkCount)
	}

	h.ok(ActorCore, "assign", "T1", map[string]any{"worker": "w1", "agent": "droid-a", "base_commit": "base0"})
	got := h.wantState("T1", Assigned)
	if len(got.Attempts) != 2 || got.Epoch != 2 {
		t.Fatalf("attempts=%d epoch=%d", len(got.Attempts), got.Epoch)
	}
	if got.FallbackAgents[0] != "codex-b" || !got.AutoRework {
		t.Fatal("automatic rework must keep the coordinator's authorization")
	}

	h.deliver("T1", "w1", "v1", "head2", "int1")
	got = h.wantState("T1", Integrated)
	if got.AcceptedCommit != "head2" || got.IntegrationCommit != "int1" {
		t.Fatalf("accepted=%s integration=%s", got.AcceptedCommit, got.IntegrationCommit)
	}
	h.wantState("T2", Ready)
}

// running assigns T1 to w1 and starts it.
func running(t *testing.T) *harness {
	h := newHarness(t)
	h.create("T1")
	h.assign("T1", "w1", "base0")
	h.start("T1", "w1")
	return h
}

// reviewing brings T1 to reviewing with verifier v1.
func reviewing(t *testing.T) *harness {
	h := running(t)
	h.evidence("T1", "w1", "head1")
	h.review("T1", "v1")
	return h
}

func TestIllegalTransitions(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*testing.T) *harness
		run   func(h *harness)
	}{
		{"evidence before task_start", newHarness, func(h *harness) {
			h.create("T1")
			h.assign("T1", "w1", "base0")
			h.reject(StateConflict, "w1", "evidence", "T1", h.evidenceData("T1", "base0", "h"))
		}},
		{"assign while dependencies are not integrated", newHarness, func(h *harness) {
			h.create("T1")
			h.create("T2", "T1")
			h.reject(StateConflict, ActorCoordinator, "assign", "T2", map[string]any{"worker": "w2", "agent": "a", "base_commit": "base0"})
		}},
		{"verdict without review_start", newHarness, func(h *harness) {
			h.create("T1")
			h.assign("T1", "w1", "base0")
			h.start("T1", "w1")
			ev := h.evidence("T1", "w1", "head1")
			h.ok(ActorCoordinator, "review_assign", "T1", map[string]any{"evidence_id": ev, "verifier": "v1"})
			h.reject(StateConflict, "v1", "verdict", "T1", h.verdictData("T1", "pass"))
		}},
		{"worker reviews its own task", newHarness, func(h *harness) {
			h.create("T1")
			h.assign("T1", "w1", "base0")
			h.start("T1", "w1")
			ev := h.evidence("T1", "w1", "head1")
			h.reject(Unauthorized, ActorCoordinator, "review_assign", "T1", map[string]any{"evidence_id": ev, "verifier": "w1"})
		}},
		{"verdict from a verifier that was not assigned", reviewing, func(h *harness) {
			h.reject(Unauthorized, "v2", "verdict", "T1", h.verdictData("T1", "pass"))
		}},
		{"review_start from another member", newHarness, func(h *harness) {
			h.create("T1")
			h.assign("T1", "w1", "base0")
			h.start("T1", "w1")
			ev := h.evidence("T1", "w1", "head1")
			h.ok(ActorCoordinator, "review_assign", "T1", map[string]any{"evidence_id": ev, "verifier": "v1"})
			h.reject(Unauthorized, "v2", "review_start", "T1", map[string]any{"evidence_id": ev})
		}},
		{"verdict on a different head commit", reviewing, func(h *harness) {
			d := h.verdictData("T1", "pass")
			d["head_commit"] = "other"
			h.reject(StaleEvidence, "v1", "verdict", "T1", d)
		}},
		{"verdict with an old evidence id", reviewing, func(h *harness) {
			d := h.verdictData("T1", "pass")
			d["evidence_id"] = d["evidence_id"].(int64) - 1
			h.reject(StaleEvidence, "v1", "verdict", "T1", d)
		}},
		{"second verdict after pass", reviewing, func(h *harness) {
			h.verdict("T1", "v1", "pass")
			h.reject(StateConflict, "v1", "verdict", "T1", h.verdictData("T1", "changes"), body("late"))
		}},
		{"changes without evidence of the problem", reviewing, func(h *harness) {
			d := h.verdictData("T1", "changes")
			d["log"] = ""
			h.reject(InvalidArgument, "v1", "verdict", "T1", d, body("bad"))
		}},
		{"monitor cannot judge", reviewing, func(h *harness) {
			h.reject(Unauthorized, ActorMonitor, "verdict", "T1", h.verdictData("T1", "pass"))
			h.reject(Unauthorized, ActorMonitor, "invalidate", "T1", map[string]any{"mode": "review", "reason": "x"})
			h.reject(Unauthorized, ActorMonitor, "cancel", "T1", nil)
			h.reject(Unauthorized, ActorMonitor, "fail", "T1", nil, body("x"))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.run(c.setup(t)) })
	}
}

func TestExecutionAuthority(t *testing.T) {
	t.Run("evidence from another member", func(t *testing.T) {
		h := running(t)
		h.reject(Unauthorized, "w2", "evidence", "T1", h.evidenceData("T1", "base0", "h"))
	})
	t.Run("evidence under an old epoch after restart", func(t *testing.T) {
		h := running(t)
		old := h.evidenceData("T1", "base0", "h")
		h.ok(ActorMonitor, "restart", "T1", map[string]any{"reason": "exited"})
		h.start("T1", "w1")
		h.reject(StaleEpoch, "w1", "evidence", "T1", old)
	})
	t.Run("evidence under an old spec version", func(t *testing.T) {
		h := running(t)
		old := h.evidenceData("T1", "base0", "h")
		upd := spec()
		upd["spec"].(map[string]any)["scope"] = "src/y.go"
		h.ok(ActorCoordinator, "task_update", "T1", upd)
		h.reject(StaleEpoch, "w1", "evidence", "T1", old)
	})
	t.Run("old worker after handoff", func(t *testing.T) {
		h := running(t)
		h.reject(Unauthorized, ActorMonitor, "handoff", "T1", map[string]any{"worker": "w2", "agent": "claude-x", "base_commit": "base0"})
		h.ok(ActorMonitor, "handoff", "T1", map[string]any{"worker": "w2", "agent": "codex-b", "base_commit": "base0"})
		h.reject(Unauthorized, "w1", "task_start", "T1", h.auth("T1"))
		h.start("T1", "w2")
		if got := h.task("T1"); got.HandoffCount != 1 || len(got.Attempts) != 2 {
			t.Fatalf("handoffs=%d attempts=%d", got.HandoffCount, len(got.Attempts))
		}
	})
	t.Run("restart limit", func(t *testing.T) {
		h := running(t)
		h.ok(ActorMonitor, "restart", "T1", map[string]any{"reason": "1"})
		h.ok(ActorMonitor, "restart", "T1", map[string]any{"reason": "2"})
		h.reject(StateConflict, ActorMonitor, "restart", "T1", map[string]any{"reason": "3"})
	})
	t.Run("handoff limit", func(t *testing.T) {
		h := running(t)
		h.ok(ActorCoordinator, "handoff", "T1", map[string]any{"worker": "w2", "agent": "codex-b", "base_commit": "base0"})
		h.ok(ActorCoordinator, "handoff", "T1", map[string]any{"worker": "w3", "agent": "codex-b", "base_commit": "base0"})
		h.reject(StateConflict, ActorCoordinator, "handoff", "T1", map[string]any{"worker": "w4", "agent": "codex-b", "base_commit": "base0"})
	})
	t.Run("changes_requested cannot start without a new attempt", func(t *testing.T) {
		h := reviewing(t)
		h.verdict("T1", "v1", "changes")
		h.reject(StateConflict, "w1", "task_start", "T1", h.auth("T1"))
	})
	t.Run("automatic rework only to the previous worker", func(t *testing.T) {
		h := reviewing(t)
		h.verdict("T1", "v1", "changes")
		h.reject(Unauthorized, ActorCore, "assign", "T1", map[string]any{"worker": "w9", "agent": "droid-a", "base_commit": "base0"})
	})
	t.Run("automatic rework needs auto_rework", func(t *testing.T) {
		h := newHarness(t)
		h.create("T1")
		h.ok(ActorCoordinator, "assign", "T1", map[string]any{"worker": "w1", "agent": "droid-a", "base_commit": "base0", "auto_rework": false})
		h.start("T1", "w1")
		h.evidence("T1", "w1", "head1")
		h.review("T1", "v1")
		h.verdict("T1", "v1", "changes")
		h.reject(Unauthorized, ActorCore, "assign", "T1", map[string]any{"worker": "w1", "agent": "droid-a", "base_commit": "base0"})
		h.assign("T1", "w1", "base0")
	})
}

func TestTerminalAndStructuralRules(t *testing.T) {
	t.Run("cancelled task accepts nothing", func(t *testing.T) {
		h := running(t)
		h.ok(ActorCoordinator, "cancel", "T1", nil, body("scope dropped"))
		h.reject(StateConflict, "w1", "evidence", "T1", h.evidenceData("T1", "base0", "h"))
		h.reject(StateConflict, ActorCoordinator, "resume", "T1", nil)
	})
	t.Run("integrated task cannot be cancelled", func(t *testing.T) {
		h := newHarness(t)
		h.create("T1")
		h.assign("T1", "w1", "base0")
		h.deliver("T1", "w1", "v1", "head1", "int1")
		h.reject(StateConflict, ActorCoordinator, "cancel", "T1", nil)
	})
	t.Run("notes carry no state", func(t *testing.T) {
		h := newHarness(t)
		h.reject(InvalidArgument, "w1", "note", "", map[string]any{"state": "verified"}, body("done"))
		h.ok("w1", "note", "", nil, body("fyi"))
	})
	t.Run("dependency cycles and self dependencies", func(t *testing.T) {
		h := newHarness(t)
		h.reject(InvalidArgument, ActorCoordinator, "task_create", "T1", spec("T1"))
		h.reject(InvalidArgument, ActorCoordinator, "task_create", "T1", spec("T0"))
		h.create("T1")
		h.create("T2", "T1")
		h.reject(InvalidArgument, ActorCoordinator, "task_update", "T1", spec("T2"))
	})
	t.Run("incomplete spec", func(t *testing.T) {
		h := newHarness(t)
		s := spec()
		delete(s["spec"].(map[string]any), "forbidden")
		h.reject(InvalidArgument, ActorCoordinator, "task_create", "T1", s)
	})
	t.Run("cancelled swarm accepts only notes", func(t *testing.T) {
		h := newHarness(t)
		h.ok(ActorUser, "cancel", "", nil)
		h.reject(StateConflict, ActorCoordinator, "task_create", "T1", spec())
		h.ok("w1", "note", "", nil, body("bye"))
	})
}

func TestReworkLimitBlocksUntilCoordinatorActs(t *testing.T) {
	h := running(t)
	for i := 1; i <= 3; i++ {
		h.evidence("T1", "w1", "head")
		h.review("T1", "v1")
		h.verdict("T1", "v1", "changes")
		if i < 3 {
			h.ok(ActorCore, "assign", "T1", map[string]any{"worker": "w1", "agent": "droid-a", "base_commit": "base0"})
			h.start("T1", "w1")
		}
	}
	got := h.wantState("T1", Blocked)
	if got.Reason != "rework_limit" || got.ReworkCount != 3 || !got.Resume.UnblockBy.Coordinator {
		t.Fatalf("reason=%s rework=%d resume=%+v", got.Reason, got.ReworkCount, got.Resume)
	}
	h.reject(StateConflict, ActorCore, "assign", "T1", map[string]any{"worker": "w1", "agent": "droid-a", "base_commit": "base0"})
	h.ok(ActorCoordinator, "resume", "T1", nil)
	h.wantState("T1", ChangesRequested)
	h.reject(StateConflict, ActorCore, "assign", "T1", map[string]any{"worker": "w1", "agent": "droid-a", "base_commit": "base0"})
	h.ok(ActorCoordinator, "task_update", "T1", map[string]any{"limits": Limits{MaxRework: 4, MaxHandoffs: 2, MaxRestarts: 2}})
	h.ok(ActorCore, "assign", "T1", map[string]any{"worker": "w1", "agent": "droid-a", "base_commit": "base0"})
	if got := h.wantState("T1", Assigned); got.ReworkCount != 3 {
		t.Fatal("raising the limit must not reset the rework count")
	}
}

func TestBlockingQuestion(t *testing.T) {
	t.Run("answer resumes the saved state", func(t *testing.T) {
		h := running(t)
		q := h.ok("w1", "question", "T1", map[string]any{"blocking": true}, body("which table?"))
		h.wantState("T1", Blocked)
		h.reject(Unauthorized, "w1", "answer", "", map[string]any{"question_id": q}, body("me"))
		h.ok(ActorCoordinator, "answer", "", map[string]any{"question_id": q}, body("users"))
		h.wantState("T1", Running)
		h.reject(StateConflict, ActorCoordinator, "answer", "", map[string]any{"question_id": q}, body("again"))
	})
	t.Run("spec change while blocked sends the task back for rework", func(t *testing.T) {
		h := running(t)
		q := h.ok("w1", "question", "T1", map[string]any{"blocking": true}, body("scope?"))
		upd := spec()
		upd["spec"].(map[string]any)["scope"] = "src/y.go"
		h.ok(ActorCoordinator, "task_update", "T1", upd)
		h.ok(ActorCoordinator, "answer", "", map[string]any{"question_id": q}, body("see new spec"))
		if got := h.wantState("T1", ChangesRequested); got.Reason != "spec_changed" || got.ReworkCount != 0 {
			t.Fatalf("reason=%s rework=%d", got.Reason, got.ReworkCount)
		}
	})
	t.Run("only participants can block", func(t *testing.T) {
		h := running(t)
		h.reject(Unauthorized, "w2", "question", "T1", map[string]any{"blocking": true}, body("?"))
	})
}

func TestInitAndSpecValidation(t *testing.T) {
	for name, d := range map[string]map[string]any{
		"no repo":       {"swarm_id": "s1", "goal": "g", "target_branch": "main", "base_commit": "b", "test_command": "t"},
		"bad swarm id":  {"swarm_id": "../x", "repo": "/r", "goal": "g", "target_branch": "main", "base_commit": "b", "test_command": "t"},
		"empty swarmid": {"repo": "/r", "goal": "g", "target_branch": "main", "base_commit": "b", "test_command": "t"},
		"no test":       {"swarm_id": "s1", "repo": "/r", "goal": "g", "target_branch": "main", "base_commit": "b"},
	} {
		s, err := Create(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		d["limits"] = Limits{MaxRework: 1}
		raw, _ := json.Marshal(d)
		if _, err := s.Append(Request{RequestID: "i", From: ActorCoordinator, Type: "init", Data: raw}); CodeOf(err) != InvalidArgument {
			t.Fatalf("%s: %v", name, err)
		}
	}
	h := newHarness(t)
	for _, p := range []string{"/abs", "../up", "a/../../b", "[", ""} {
		sp := spec()
		sp["spec"].(map[string]any)["paths"] = []string{p}
		h.reject(InvalidArgument, ActorCoordinator, "task_create", "T1", sp)
	}
	sp := spec()
	sp["spec"].(map[string]any)["paths"] = []string{"src/**", "*.md"}
	h.ok(ActorCoordinator, "task_create", "T1", sp)
}

// T10: automatic rework is pre-authorized only for the brief it was given.
func TestSpecChangeCancelsAutomaticRework(t *testing.T) {
	h := reviewing(t)
	h.verdict("T1", "v1", "changes")
	upd := spec()
	upd["spec"].(map[string]any)["done_definition"] = "stricter"
	h.ok(ActorCoordinator, "task_update", "T1", upd)
	if got := h.wantState("T1", ChangesRequested); got.Reason != "spec_changed" {
		t.Fatalf("reason = %s", got.Reason)
	}
	h.reject(Unauthorized, ActorCore, "assign", "T1", map[string]any{"worker": "w1", "agent": "droid-a", "base_commit": "base0"})
	h.ok(ActorCoordinator, "assign", "T1", map[string]any{"worker": "w1", "agent": "droid-a", "base_commit": "base0"})
}

func TestSpecChangeDuringReview(t *testing.T) {
	h := reviewing(t)
	upd := spec()
	upd["spec"].(map[string]any)["done_definition"] = "stricter"
	h.ok(ActorCoordinator, "task_update", "T1", upd)
	got := h.wantState("T1", ChangesRequested)
	if got.Reason != "spec_changed" || got.ReworkCount != 0 || got.Evidence != nil || got.Review != nil {
		t.Fatalf("%+v", got)
	}
}

func TestReviewHandoff(t *testing.T) {
	h := reviewing(t)
	h.ok(ActorMonitor, "review_handoff", "T1", map[string]any{"reason": "verifier exited"})
	h.wantState("T1", ReviewPending)
	h.reject(Unauthorized, "v1", "verdict", "T1", h.verdictData("T1", "pass"))
	h.review("T1", "v2")
	h.verdict("T1", "v2", "pass")
	h.wantState("T1", Verified)
}

func TestDependencyBaseGoesStale(t *testing.T) {
	setup := func(t *testing.T) *harness {
		h := newHarness(t)
		h.create("T1")
		h.create("T2", "T1")
		h.assign("T1", "w1", "base0")
		h.deliver("T1", "w1", "v1", "head1", "int1")
		h.assign("T2", "w2", "int1")
		h.start("T2", "w2")
		return h
	}
	reintegrate := func(h *harness) {
		h.ok(ActorCoordinator, "invalidate", "T1", map[string]any{"mode": "rework", "reason": "integration regression"})
		h.assign("T1", "w1", "base0")
		h.deliver("T1", "w1", "v1", "head2", "int2")
	}

	t.Run("running downstream must rebase before evidence", func(t *testing.T) {
		h := setup(t)
		reintegrate(h)
		got := h.wantState("T2", Running)
		if !got.BaseStale || got.RequiredBase != "int2" {
			t.Fatalf("stale=%v required=%s", got.BaseStale, got.RequiredBase)
		}
		h.reject(StaleBase, "w2", "evidence", "T2", h.evidenceData("T2", "int1", "h2"))
		h.ok("w2", "evidence", "T2", h.evidenceData("T2", "int2", "h2"))
		got = h.wantState("T2", ReviewPending)
		if got.BaseStale || got.Attempts[0].BaseCommit != "int2" || got.ReworkCount != 0 {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("downstream under review goes back for rework", func(t *testing.T) {
		h := setup(t)
		h.evidence("T2", "w2", "h2")
		h.review("T2", "v2")
		reintegrate(h)
		got := h.wantState("T2", ChangesRequested)
		if got.Reason != "base_stale" || got.ReworkCount != 0 || got.Review != nil {
			t.Fatalf("%+v", got)
		}
		h.reject(StaleBase, ActorCore, "assign", "T2", map[string]any{"worker": "w2", "agent": "droid-a", "base_commit": "int1"})
		h.ok(ActorCore, "assign", "T2", map[string]any{"worker": "w2", "agent": "droid-a", "base_commit": "int2"})
	})
	t.Run("first integration does not mark anything stale", func(t *testing.T) {
		h := setup(t)
		if h.task("T2").BaseStale {
			t.Fatal("T2 started after T1 was integrated")
		}
	})
}
