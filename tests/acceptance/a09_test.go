package acceptance

import (
	"testing"

	"rex-swarm/internal/board"
)

// TestA09_IntegrationGateBlocksDelivery covers A09. Per-task reviews pass, but
// a failing integration test stops integration and delivery; the target branch
// does not move until the user approves, and only then is it fast-forwarded.
func TestA09_IntegrationGateBlocksDelivery(t *testing.T) {
	e := newSwarmWithTest(t, "test ! -e src/BROKEN")
	coord := e.cli("coordinator")
	e.createTask("T1")
	e.createTask("T2")
	coord.must("member", "start", "--member", "v1", "--role", "verifier", "--agent", "agy")
	base := gitIn(t, e.repo, "rev-parse", "HEAD")

	// T1 passes review and integrates.
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	coord.must("member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	e.verify("T1", "w1", "v1", "src/one.go", "package src\n\nfunc One() {}\n")
	coord.must("integrate", "--task", "T1")
	t1 := gitIn(t, e.repo, "rev-parse", "swarm/s1/integration")
	if t1 == base {
		t.Fatal("T1 did not move the integration branch")
	}

	// T2 also passes review on top of the integration branch, but its commit
	// makes the integration test fail.
	coord.must("assign", "--task", "T2", "--worker", "w2", "--agent", "droid", "--base", "integration")
	coord.must("member", "start", "--member", "w2", "--role", "worker", "--agent", "droid")
	e.verify("T2", "w2", "v1", "src/BROKEN", "this file fails the integration test\n")
	if got := e.taskState("T2"); got != board.Verified {
		t.Fatalf("T2 is %s after review, want verified", got)
	}

	coord.wantExit(5, "integrate", "--task", "T2")
	if got := gitIn(t, e.repo, "rev-parse", "swarm/s1/integration"); got != t1 {
		t.Fatalf("a failing integration test moved the branch to %s, want %s", got, t1)
	}
	if got := e.taskState("T2"); got != board.Verified {
		t.Fatalf("a failed integration changed T2 to %s", got)
	}

	// The gate refuses: T2 is not integrated, and nothing was delivered.
	coord.wantExit(5, "gate")
	if got := gitIn(t, e.repo, "rev-parse", "main"); got != base {
		t.Fatalf("main moved to %s before any approval", got)
	}
	if st := e.state(); st.Phase != board.PhaseActive || st.Swarm.Gate != nil || st.Swarm.Approval != nil {
		t.Fatalf("gate state after refusal: phase=%s gate=%+v approval=%+v", st.Phase, st.Swarm.Gate, st.Swarm.Approval)
	}

	// Rework T2 so the integration test passes, then integrate it.
	coord.must("invalidate", "--task", "T2", "--mode", "rework", "--reason", "integration test fails")
	coord.must("assign", "--task", "T2", "--worker", "w2", "--agent", "droid", "--base", "integration")
	e.cli("w2").must("task", "start", "--task", "T2")
	gitIn(t, e.worktree("w2"), "rm", "-q", "src/BROKEN")
	head2 := e.commitWork("w2", "src/two.go", "package src\n\nfunc Two() {}\n", "T2 fixed")
	e.submitEvidence("w2", "T2")
	e.review("T2", "v1", "pass", "integration passes now")
	coord.must("integrate", "--task", "T2")
	integrated := gitIn(t, e.repo, "rev-parse", "swarm/s1/integration")
	if integrated != head2 {
		t.Fatalf("integration head %s, want T2 head %s", integrated, head2)
	}

	// The gate passes and proposes delivery, but the target is untouched.
	coord.must("gate")
	st := e.state()
	if st.Phase != board.PhaseAwaitingApproval || st.Swarm.Gate == nil || st.Swarm.Gate.Commit != integrated {
		t.Fatalf("phase=%s gate=%+v", st.Phase, st.Swarm.Gate)
	}
	if got := gitIn(t, e.repo, "rev-parse", "main"); got != base {
		t.Fatalf("main moved to %s before the user approved", got)
	}
	coord.wantExit(5, "merge", "--commit", integrated)
	if got := gitIn(t, e.repo, "rev-parse", "main"); got != base {
		t.Fatalf("merge without approval moved main to %s", got)
	}

	e.cli("user").must("approve", "--commit", integrated)
	if got := gitIn(t, e.repo, "rev-parse", "main"); got != base {
		t.Fatalf("approve changed main to %s", got)
	}
	for _, member := range []string{"w2", "v1", "user"} {
		e.cli(member).wantExit(3, "merge", "--commit", integrated)
		if got := gitIn(t, e.repo, "rev-parse", "main"); got != base {
			t.Fatalf("merge by %s moved main to %s, want %s", member, got, base)
		}
		if got := e.state().Phase; got != board.PhaseAwaitingApproval {
			t.Fatalf("merge by %s changed phase to %s", member, got)
		}
	}
	coord.must("merge", "--commit", integrated)
	if got := gitIn(t, e.repo, "rev-parse", "main"); got != integrated {
		t.Fatalf("main at %s after merge, want %s", got, integrated)
	}
	if got := e.state().Phase; got != board.PhaseCompleted {
		t.Fatalf("phase %s after merge", got)
	}
}
