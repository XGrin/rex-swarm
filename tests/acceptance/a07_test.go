package acceptance

import (
	"os"
	"path/filepath"
	"testing"

	"rex-swarm/internal/board"
)

// TestA07_DependencyGraphAndBase covers A07. Unknown dependencies and cycles
// are rejected, an unintegrated dependency keeps its downstream task from
// starting, and the downstream worktree really contains the integrated
// prerequisite commit.
func TestA07_DependencyGraphAndBase(t *testing.T) {
	e := newSwarm(t)
	coord := e.cli("coordinator")
	e.createTask("T1")
	e.createTask("T2", "T1")

	// Unknown dependency.
	coord.wantExit(2, "task", "create", "--task", "T3", "--spec", e.specFile(e.tmp, "T3", "T4"))
	// Cycle T1 → T2 → T1.
	coord.wantExit(2, "task", "update", "--task", "T1", "--spec", e.specFile(e.tmp, "T1-cycle", "T2"))
	if got := e.state().Tasks["T1"].Spec.Deps(); len(got) != 0 {
		t.Fatalf("a rejected update changed T1 dependencies to %v", got)
	}

	// T2 stays pending until T1 is integrated.
	if got := e.taskState("T2"); got != board.Pending {
		t.Fatalf("T2 is %s before its dependency, want pending", got)
	}
	coord.wantExit(5, "assign", "--task", "T2", "--worker", "w2", "--agent", "droid", "--base", "HEAD")

	// Bring T1 through review and integration.
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	coord.must("member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	coord.must("member", "start", "--member", "v1", "--role", "verifier", "--agent", "agy")
	e.cli("w1").must("task", "start", "--task", "T1")
	t1head := e.commitWork("w1", "src/one.go", "package src\n\nfunc One() {}\n", "T1")
	e.submitEvidence("w1", "T1")
	e.review("T1", "v1", "pass", "ok")
	coord.must("integrate", "--task", "T1")

	st := e.state()
	if got := st.Swarm.IntegrationHead; got != t1head {
		t.Fatalf("integration head %s, want %s", got, t1head)
	}
	if got := e.taskState("T2"); got != board.Ready {
		t.Fatalf("T2 is %s after integration, want ready", got)
	}

	// A base that predates the dependency is refused; the integration base is
	// accepted and the worktree contains T1's file.
	coord.wantExit(4, "assign", "--task", "T2", "--worker", "w2", "--agent", "droid", "--base", "HEAD")
	coord.must("assign", "--task", "T2", "--worker", "w2", "--agent", "droid", "--base", "integration")
	coord.must("member", "start", "--member", "w2", "--role", "worker", "--agent", "droid")

	wt := e.worktree("w2")
	if _, err := os.Stat(filepath.Join(wt, "src", "one.go")); err != nil {
		t.Fatalf("the downstream worktree lacks the prerequisite file: %v", err)
	}
	if got := gitIn(t, wt, "rev-parse", "HEAD"); got != t1head {
		t.Fatalf("downstream worktree head %s, want the integration head %s", got, t1head)
	}
	if want := gitIn(t, e.repo, "rev-parse", "main"); t1head == want {
		t.Fatal("the target branch moved during integration")
	}
	att := e.state().Tasks["T2"].Attempts
	if len(att) != 1 || att[0].BaseCommit != t1head {
		t.Fatalf("T2 attempt base %+v, want %s", att, t1head)
	}
}
