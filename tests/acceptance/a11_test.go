package acceptance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/monitor"
)

// TestA11_HandoffKeepsWorkAndRetiresAuthority covers A11. A handoff saves the
// uncommitted scene, retires the old worker's authority and enforces the
// handoff limit; a rework that reaches its limit blocks automation and wakes
// the coordinator.
func TestA11_HandoffKeepsWorkAndRetiresAuthority(t *testing.T) {
	t.Run("handoff", func(t *testing.T) {
		e := newSwarm(t)
		coord := e.cli("coordinator")
		e.createTask("T1")
		coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
		coord.must("member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")

		wt := e.worktree("w1")
		writeFile(t, wt, "src/a.go", "package src\n\n// work in progress\n")
		writeFile(t, wt, "notes.txt", "unpublished notes\n")
		coord.must("member", "stop", "--member", "w1")
		coord.must("handoff", "--task", "T1", "--worker", "w2", "--agent", "droid", "--base", "HEAD",
			"--reason", "the first harness ran out of quota")

		st := e.state()
		t1 := taskOf(t, st, "T1")
		if t1.State != board.Assigned || t1.HandoffCount != 1 || len(t1.Attempts) != 2 {
			t.Fatalf("T1 after handoff: %+v", t1)
		}
		if t1.Attempts[0].Worker != "w1" || t1.Attempts[1].Worker != "w2" || t1.Attempts[1].Epoch != t1.Epoch {
			t.Fatalf("attempts %+v, epoch %d", t1.Attempts, t1.Epoch)
		}

		checkpoint := filepath.Join(e.dir, "artifacts", "checkpoint-T1-a1-e1")
		if patch := readFile(t, filepath.Join(checkpoint, "tracked.patch")); !strings.Contains(patch, "diff --git") ||
			!strings.Contains(patch, "work in progress") {
			t.Fatalf("checkpoint patch:\n%s", patch)
		}
		if notes := readFile(t, filepath.Join(checkpoint, "untracked", "notes.txt")); notes != "unpublished notes\n" {
			t.Fatalf("checkpoint untracked notes %q", notes)
		}
		// The outgoing worktree is preserved as-is for a person to inspect.
		if _, err := os.Stat(filepath.Join(wt, "notes.txt")); err != nil {
			t.Fatalf("the old worktree lost its untracked file: %v", err)
		}

		// The old execution authority no longer works, even with the old pid
		// and epoch still on the board as history.
		e.cli("w1").wantExit(3, "task", "start", "--task", "T1")
		if _, err := appendEvent(t, e.dir, board.Request{From: "w1", Type: "evidence", Task: "T1", Attempt: 1,
			Data: rawJSON(t, map[string]any{
				"assignment_epoch": t1.Attempts[0].Epoch, "spec_version": t1.SpecVersion,
				"base_commit": t1.Attempts[0].BaseCommit, "head_commit": "c1", "diff_summary": "old work",
				"tests": []map[string]any{{"command": "true", "exit_code": 0, "log": "l"}},
			})}); board.CodeOf(err) != board.Unauthorized {
			t.Fatalf("evidence from the replaced worker: %v", err)
		}

		// The handoff limit stops further automatic movement.
		coord.must("task", "update", "--task", "T1", "--max-handoffs", "1")
		coord.wantExit(5, "handoff", "--task", "T1", "--worker", "w3", "--agent", "droid", "--base", "HEAD",
			"--reason", "another transfer")
		st = e.state()
		if got := taskOf(t, st, "T1"); len(got.Attempts) != 2 || got.HandoffCount != 1 {
			t.Fatalf("a refused handoff changed T1: %+v", got)
		}
	})

	t.Run("rework-limit", func(t *testing.T) {
		e := newSwarm(t)
		coord := e.cli("coordinator")
		e.createTask("T2")
		coord.must("task", "update", "--task", "T2", "--max-rework", "1")
		coord.must("assign", "--task", "T2", "--worker", "w4", "--agent", "droid", "--base", "HEAD")
		coord.must("member", "register", "--member", "w4", "--role", "worker", "--agent", "droid",
			"--block", "block:w4", "--pid", "902")
		coord.must("member", "register", "--member", "coordinator", "--role", "coordinator", "--agent", "droid",
			"--block", "block:coord", "--pid", "901")

		st := e.state()
		t2 := taskOf(t, st, "T2")
		epoch, spec := t2.Epoch, t2.SpecVersion
		base := t2.Attempts[0].BaseCommit
		mustAppend(t, e.dir, board.Request{From: "w4", Type: "task_start", Task: "T2", Attempt: 1,
			Data: rawJSON(t, map[string]any{"assignment_epoch": epoch, "spec_version": spec})})
		evidence := mustAppend(t, e.dir, board.Request{From: "w4", Type: "evidence", Task: "T2", Attempt: 1,
			Data: rawJSON(t, map[string]any{
				"assignment_epoch": epoch, "spec_version": spec, "base_commit": base, "head_commit": "c1",
				"diff_summary": "work", "tests": []map[string]any{{"command": "true", "exit_code": 0, "log": "l"}},
			})})
		mustAppend(t, e.dir, board.Request{From: board.ActorCoordinator, Type: "review_assign", Task: "T2",
			Data: rawJSON(t, map[string]any{"evidence_id": evidence.EventID, "verifier": "v9"})})
		mustAppend(t, e.dir, board.Request{From: "v9", Type: "review_start", Task: "T2",
			Data: rawJSON(t, map[string]any{"evidence_id": evidence.EventID})})
		verdict := mustAppend(t, e.dir, board.Request{From: "v9", Type: "verdict", Task: "T2", Body: "fix the edge case",
			Refs: []int64{evidence.EventID}, Data: rawJSON(t, map[string]any{
				"evidence_id": evidence.EventID, "assignment_epoch": epoch, "spec_version": spec,
				"head_commit": "c1", "result": "changes", "log": "logs/v.log",
			})})

		t2 = taskOf(t, e.state(), "T2")
		if t2.State != board.Blocked || t2.Reason != "rework_limit" || t2.ReworkCount != 1 {
			t.Fatalf("T2 at the rework limit: state=%s reason=%s rework=%d", t2.State, t2.Reason, t2.ReworkCount)
		}
		if t2.Resume == nil || !t2.Resume.UnblockBy.Coordinator {
			t.Fatalf("rework limit did not hand control to the coordinator: %+v", t2.Resume)
		}

		// The Monitor must not auto-assign past the limit, and the verdict that
		// blocked the task wakes the coordinator.
		me := newMonitorEnv(e)
		me.idle("w4")
		me.idle("coordinator")
		mon := me.acquire(monitor.Config{AckTimeout: time.Minute})
		me.tick(mon)
		if got := countEvents(t, e.dir, "assign"); got != 1 {
			t.Fatalf("the Monitor reworked a task past its limit: %d assigns", got)
		}
		ds := me.deliveries("coordinator")
		if len(ds) != 1 {
			t.Fatalf("coordinator deliveries %+v", ds)
		}
		found := false
		for _, src := range ds[0].Sources {
			if src == verdict.EventID {
				found = true
			}
		}
		if !found {
			t.Fatalf("coordinator delivery sources %v lack the blocking verdict %d", ds[0].Sources, verdict.EventID)
		}
	})
}
