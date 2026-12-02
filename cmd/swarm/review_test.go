package main

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
)

func TestMonitorMovesUnsentReview(t *testing.T) {
	e := newFeedEnv(t, "parallel reviews")
	for _, job := range []struct{ task, worker, content string }{
		{"T1", "w1", "package src\n\nfunc A() {}\n"},
		{"T2", "w2", "package src\n\nfunc B() {}\n"},
	} {
		e.create(job.task, "test change")
		e.ok("coordinator", "assign", "--task", job.task, "--worker", job.worker, "--agent", "droid", "--base", "HEAD")
		e.startMember(job.worker, "worker", "droid")
		e.ok(job.worker, "task", "start", "--task", job.task)
		e.commitWork(job.worker, job.content)
		e.evidence(job.worker, job.task)
	}
	e.startMember("v1", "verifier", "droid")
	e.startMember("v2", "verifier", "droid")
	e.ok("coordinator", "review", "assign", "--task", "T1", "--verifier", "v1")
	e.ok("v1", "review", "start", "--task", "T1")
	s := e.state()
	v1Tree := s.Members["v1"].Worktree
	if code, _, stderr := e.run("coordinator", "review", "assign", "--task", "T2", "--verifier", "v1"); code != 5 {
		t.Fatalf("assign to busy verifier exit %d, want 5: %s", code, stderr)
	}
	if got := gitIn(t, v1Tree, "rev-parse", "HEAD"); got != s.Tasks["T1"].Evidence.HeadCommit {
		t.Fatalf("busy verifier worktree moved to %s", got)
	}

	// Replay the old board shape, when a verifier could hold a second review.
	store, err := board.Open(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(board.ReviewAssignment{EvidenceID: s.Tasks["T2"].Evidence.ID, Verifier: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := store.Append(board.Request{
		RequestID: "legacy-review", From: board.ActorCoordinator, Type: "review_assign", Task: "T2", Data: data,
	})
	if err != nil {
		t.Fatal(err)
	}
	note := eventID(e.ok("coordinator", "--json", "post", "--to", "v1", "--body-file", write(t, e.tmp, "note.md", "keep this message")))
	e.mon("delivery_create", map[string]any{"member": "v1", "source_event_ids": []int64{legacy.EventID, note}})
	oldDelivery := e.delivery("v1", board.DeliveryPending)

	replacement, err := json.Marshal(board.ReviewAssignment{EvidenceID: s.Tasks["T2"].Evidence.ID, Verifier: "v2",
		VerifierGeneration: s.Members["v2"].Generation, Replaces: legacy.EventID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(board.Request{RequestID: "manual-replacement", From: board.ActorCoordinator,
		Type: "review_assign", Task: "T2", Data: replacement}); board.CodeOf(err) != board.StateConflict {
		t.Fatalf("coordinator replacement error = %v, want conflict", err)
	}
	setVerifierRuntime(e, "v2", runtime.Busy)
	e.ok("monitor", "monitor", "--once")
	if got := e.state().Deliveries[oldDelivery].State; got != board.DeliveryPending {
		t.Fatalf("extra review delivery while v1 holds T1 = %s, want pending", got)
	}
	setVerifierRuntime(e, "v1", runtime.Busy)
	e.idle("v2")
	e.ok("monitor", "monitor", "--once")
	s = e.state()
	active, reassigned := s.Tasks["T1"], s.Tasks["T2"]
	if active.State != board.Reviewing || active.Review.Verifier != "v1" ||
		reassigned.State != board.ReviewPending || reassigned.Review == nil || reassigned.Review.Verifier != "v2" ||
		reassigned.Review.ID == legacy.EventID {
		t.Fatalf("active review: %+v, queued review: %+v", active.Review, reassigned.Review)
	}
	if old := s.Deliveries[oldDelivery]; old.State != board.DeliveryPending || !slices.Equal(old.Sources, []int64{note}) {
		t.Fatalf("old delivery retained wrong sources: %+v", old)
	}
	if got := gitIn(t, v1Tree, "rev-parse", "HEAD"); got != active.Evidence.HeadCommit {
		t.Fatalf("active verifier worktree moved to %s", got)
	}
	if got := gitIn(t, s.Members["v2"].Worktree, "rev-parse", "HEAD"); got != reassigned.Evidence.HeadCommit {
		t.Fatalf("new verifier worktree at %s, want %s", got, reassigned.Evidence.HeadCommit)
	}
	e.delivery("v2", board.DeliverySent)
	e.ok("monitor", "monitor", "--once")
	if got := e.state().Tasks["T2"].Review.ID; got != reassigned.Review.ID {
		t.Fatalf("second tick changed the assignment to %d", got)
	}
}

func TestMonitorReviewAffinity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status runtime.State
		want   string
	}{
		{"original verifier available", runtime.Idle, "v2"},
		{"original verifier busy", runtime.Busy, "v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFeedEnv(t, "review rework")
			e.create("T1", "validate a slug")
			e.ok("coordinator", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
			e.startMember("w1", "worker", "droid")
			e.startMember("v1", "verifier", "droid")
			e.startMember("v2", "verifier", "droid")
			e.ok("w1", "task", "start", "--task", "T1")
			e.commitWork("w1", "package src\n\nfunc Slug() string { return \"\" }\n")
			e.evidence("w1", "T1")

			setVerifierRuntime(e, "v1", runtime.Busy)
			setVerifierRuntime(e, "v2", runtime.Busy)
			e.ok("monitor", "monitor", "--once")
			if got := e.state().Tasks["T1"].Review; got != nil {
				t.Fatalf("no verifier is idle, review should be queued: %+v", got)
			}
			e.idle("v2")
			e.ok("monitor", "monitor", "--once")
			e.ack("v2")
			e.ok("v2", "review", "start", "--task", "T1")
			rejected := e.state().Tasks["T1"].Evidence.HeadCommit
			e.verdict("T1", "v2", "changes", "reject empty input")
			e.ok("monitor", "monitor", "--once")
			e.ok("w1", "task", "start", "--task", "T1")
			e.commitWork("w1", "package src\n\nfunc Slug() string { return \"valid\" }\n")
			current := e.evidence("w1", "T1")

			e.idle("v1")
			setVerifierRuntime(e, "v2", tc.status)
			e.ok("monitor", "monitor", "--once")
			r := e.state().Tasks["T1"].Review
			if r == nil || r.Verifier != tc.want || r.EvidenceID != current {
				t.Fatalf("rework review = %+v, want %s for evidence %d", r, tc.want, current)
			}
			d := e.delivery(tc.want, board.DeliverySent)
			var inbox struct {
				Reviews []inboxReview `json:"reviews"`
			}
			if err := json.Unmarshal([]byte(e.ok(tc.want, "--json", "inbox", "--delivery", itoa(d))), &inbox); err != nil {
				t.Fatal(err)
			}
			if len(inbox.Reviews) != 1 || inbox.Reviews[0].Evidence == nil || inbox.Reviews[0].Evidence.ID != current {
				t.Fatalf("inbox reviews = %+v, want evidence %d", inbox.Reviews, current)
			}
			previous := inbox.Reviews[0].PreviousVerdict
			if previous == nil || previous.From != "v2" || previous.Body != "reject empty input" {
				t.Fatalf("inbox previous verdict = %+v", previous)
			}
			var verdict struct {
				Head string `json:"head_commit"`
			}
			if err := json.Unmarshal(previous.Data, &verdict); err != nil || verdict.Head != rejected {
				t.Fatalf("previous verdict head = %q, want %q, error %v", verdict.Head, rejected, err)
			}
		})
	}
}

func setVerifierRuntime(e *feedEnv, member string, state runtime.State) {
	m := e.state().Members[member]
	e.term.Set(m.BlockID, runtime.Status{State: state, OwnerPID: m.PID, ForegroundPID: m.PID})
}

func pendingReview(t *testing.T) (*feedEnv, int64) {
	t.Helper()
	e := newFeedEnv(t, "review queue")
	e.create("T1", "test change")
	e.ok("coordinator", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	e.startMember("w1", "worker", "droid")
	e.ok("w1", "task", "start", "--task", "T1")
	e.commitWork("w1", "package src\n\nfunc Change() {}\n")
	return e, e.evidence("w1", "T1")
}

func TestMonitorReportsReviewWorktreeFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fallback bool
		ioError  bool
	}{
		{name: "dirty only verifier"},
		{name: "dirty with alternative", fallback: true},
		{name: "missing worktree", ioError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := pendingReview(t)
			e.startMember("coordinator", "coordinator", "droid")
			e.startMember("v1", "verifier", "droid")
			if tc.fallback {
				e.startMember("v2", "verifier", "droid")
			}
			wt := e.state().Members["v1"].Worktree
			wantReason := "has modified files"
			if tc.ioError {
				if err := os.Rename(wt, wt+"-missing"); err != nil {
					t.Fatal(err)
				}
				wantReason = "IO_ERROR"
				if code, _, stderr := e.run("monitor", "monitor", "--once"); code != 7 || !strings.Contains(stderr, wantReason) {
					t.Fatalf("monitor result = (%d, %q), want IO_ERROR", code, stderr)
				}
			} else {
				write(t, wt, "src/a.go", "package src\n\nfunc LocalEdit() {}\n")
				e.ok("monitor", "monitor", "--once")
				e.ok("monitor", "monitor", "--once")
			}
			store, err := board.Open(e.dir)
			if err != nil {
				t.Fatal(err)
			}
			events, err := store.Events(0)
			if err != nil {
				t.Fatal(err)
			}
			var notes []board.Event
			for _, ev := range events {
				if ev.Type == "note" && ev.From == board.ActorMonitor {
					notes = append(notes, ev)
				}
			}
			if len(notes) != 1 || notes[0].Task != "T1" || !slices.Equal(notes[0].To, []string{board.ActorCoordinator}) ||
				!strings.Contains(notes[0].Body, "v1") || !strings.Contains(notes[0].Body, wantReason) ||
				(!tc.ioError && !strings.Contains(notes[0].Body, "src/a.go")) {
				t.Fatalf("preparation notes = %+v, want one actionable note", notes)
			}
			s := e.state()
			r := s.Tasks["T1"].Review
			if tc.fallback {
				if r == nil || r.Verifier != "v2" {
					t.Fatalf("review = %+v, want assignment to v2", r)
				}
			} else if r != nil {
				t.Fatalf("review = %+v, want queued", r)
			}
			if !tc.ioError {
				d := s.Deliveries[e.delivery("coordinator", board.DeliverySent)]
				if !slices.Contains(d.Sources, notes[0].ID) {
					t.Fatalf("coordinator delivery %d is missing the failure note", d.ID)
				}
			}
		})
	}
}

func TestMonitorReviewWaitsForLockAndResume(t *testing.T) {
	e, _ := pendingReview(t)
	e.startMember("v1", "verifier", "droid")
	store, err := board.Open(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := lockMemberLaunch(store)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer unlock()
		e.ok("monitor", "monitor", "--once")
		if s := e.state(); s.Tasks["T1"].Review != nil || len(s.MemberDeliveries("v1")) != 0 {
			t.Fatal("review changed while the member launch lock was held")
		}
	}()
	e.ok("coordinator", "stop")
	e.ok("monitor", "monitor", "--once")
	if e.state().Tasks["T1"].Review != nil {
		t.Fatal("review was assigned while scheduling was stopped")
	}
	e.ok("coordinator", "pause", "--member", "v1")
	e.ok("coordinator", "review", "assign", "--task", "T1", "--verifier", "v1")
	e.ok("coordinator", "resume")
	e.ok("monitor", "monitor", "--once")
	e.delivery("v1", board.DeliveryPending)
	e.ok("coordinator", "resume", "--member", "v1")
	e.ok("monitor", "monitor", "--once")
	e.delivery("v1", board.DeliverySent)
}

func TestMonitorReopensReviewOnSameEvidence(t *testing.T) {
	e, evidence := pendingReview(t)
	e.startMember("v1", "verifier", "droid")
	start := func(previous int64) int64 {
		t.Helper()
		e.ok("monitor", "monitor", "--once")
		r := e.state().Tasks["T1"].Review
		if r == nil || r.ID == previous || r.EvidenceID != evidence || r.Verifier != "v1" {
			t.Fatalf("review = %+v, want a new assignment for evidence %d", r, evidence)
		}
		e.ack("v1")
		e.ok("v1", "review", "start", "--task", "T1")
		if got := e.state().Tasks["T1"].State; got != board.Reviewing {
			t.Fatalf("task state = %s, want reviewing", got)
		}
		return r.ID
	}
	first := start(0)
	e.ok("coordinator", "review", "handoff", "--task", "T1", "--reason", "start again")
	second := start(first)
	e.verdict("T1", "v1", "pass", "first pass")
	e.ok("coordinator", "invalidate", "--task", "T1", "--mode", "review", "--reason", "repeat against the same evidence")
	start(second)
	e.verdict("T1", "v1", "pass", "second pass")
	if got := e.state().Tasks["T1"].State; got != board.Verified {
		t.Fatalf("task state = %s, want verified", got)
	}
}
