package acceptance

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/monitor"
)

type fakeWindow struct {
	Label   string   `json:"label"`
	Block   string   `json:"block"`
	PID     int      `json:"pid"`
	Command []string `json:"command"`
}

func (e *swarmEnv) fakeWindows(t *testing.T) []fakeWindow {
	t.Helper()
	raw, err := os.ReadFile(e.rexState)
	if err != nil {
		t.Fatalf("read fake rex state: %v", err)
	}
	var st struct {
		Windows []fakeWindow `json:"windows"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	return st.Windows
}

func TestA01_SimilarMemberIDsHaveIndependentWindows(t *testing.T) {
	e := newSwarm(t)
	coord := e.cli("coordinator")
	e.createTask("T1")
	e.createTask("T2")
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	coord.must("assign", "--task", "T2", "--worker", "1", "--agent", "codex", "--base", "HEAD")

	starts := []struct{ id, role, agent string }{
		{"w1", "worker", "droid"},
		{"1", "worker", "codex"},
		{"v2", "verifier", "agy"},
		{"2", "verifier", "codex"},
	}
	for _, m := range starts {
		coord.must("member", "start", "--member", m.id, "--role", m.role, "--agent", m.agent)
	}
	blocks := make(map[string]string)
	st := e.state()
	for _, m := range starts {
		registered := st.Members[m.id]
		if registered == nil || registered.BlockID == "" {
			t.Fatalf("member %s has no registered block", m.id)
		}
		if other, ok := blocks[registered.BlockID]; ok {
			t.Fatalf("members %s and %s share block %s", m.id, other, registered.BlockID)
		}
		blocks[registered.BlockID] = m.id
	}

	coord.must("member", "start", "--member", "1", "--role", "worker", "--agent", "codex")
	if got := e.state().Members["1"].BlockID; got != st.Members["1"].BlockID {
		t.Fatalf("starting member 1 again changed its block to %s", got)
	}
	coord.must("stop")
	coord.must("teardown")
	if windows := e.fakeWindows(t); len(windows) != 0 {
		t.Fatalf("teardown left member windows: %+v", windows)
	}
}

func TestA01_RegisteredNumericMemberKeepsItsExistingWindow(t *testing.T) {
	e := newSwarm(t)
	coord := e.cli("coordinator")
	e.createTask("T1")
	e.createTask("T2")
	coord.must("assign", "--task", "T1", "--worker", "1", "--agent", "droid", "--base", "HEAD")
	coord.must("assign", "--task", "T2", "--worker", "w1", "--agent", "codex", "--base", "HEAD")
	legacy := `{"sessions":[{"session_id":"s1","label":"swarm-s1"}],` +
		`"windows":[{"session":"s1","label":"worker@1","block":"b2","pid":5002,"state":"idle"}],"next":3}`
	if err := os.WriteFile(e.rexState, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	coord.must("member", "register", "--member", "1", "--role", "worker", "--agent", "droid", "--block", "b2", "--session", "s1", "--pid", "5002")
	coord.must("member", "start", "--member", "1", "--role", "worker", "--agent", "droid")
	coord.wantExit(5, "member", "start", "--member", "w1", "--role", "worker", "--agent", "codex")
	if members := e.state().Members; members["1"].BlockID != "b2" || members["w1"] != nil {
		t.Fatalf("previous window was not kept exclusively by member 1: %+v", members)
	}
	coord.must("stop")
	coord.must("teardown")
	if windows := e.fakeWindows(t); len(windows) != 0 {
		t.Fatalf("teardown left the previously registered window: %+v", windows)
	}
}

// TestA01_TwoHarnessWorkersParallelWithRejectingVerifier covers A01: two
// workers on different harnesses in independent worktrees collaborate through
// the board, and an independent verifier rejects one submission before
// accepting the resubmission.
func TestA01_TwoHarnessWorkersParallelWithRejectingVerifier(t *testing.T) {
	e := newSwarm(t)
	coord := e.cli("coordinator")
	e.createTask("T1")
	e.createTask("T2")
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	coord.must("assign", "--task", "T2", "--worker", "w2", "--agent", "codex", "--base", "HEAD")
	coord.must("member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	coord.must("member", "start", "--member", "w2", "--role", "worker", "--agent", "codex")
	coord.must("member", "start", "--member", "v1", "--role", "verifier", "--agent", "agy")

	st := e.state()
	w1, w2, v1 := st.Members["w1"], st.Members["w2"], st.Members["v1"]
	if w1 == nil || w2 == nil || v1 == nil {
		t.Fatalf("members not registered: %+v", st.Members)
	}
	if w1.Agent != "droid" || w2.Agent != "codex" || v1.Agent != "agy" {
		t.Fatalf("harnesses: w1=%s w2=%s v1=%s", w1.Agent, w2.Agent, v1.Agent)
	}
	if w1.Worktree == w2.Worktree || w1.Worktree == "" || w2.Worktree == "" {
		t.Fatalf("workers do not have independent worktrees: %q %q", w1.Worktree, w2.Worktree)
	}
	if got := gitIn(t, w1.Worktree, "branch", "--show-current"); got != "swarm/s1/T1" {
		t.Fatalf("w1 branch %q", got)
	}
	if got := gitIn(t, w2.Worktree, "branch", "--show-current"); got != "swarm/s1/T2" {
		t.Fatalf("w2 branch %q", got)
	}
	// The fake Rex recorded the harness each window was launched with.
	for _, win := range e.fakeWindows(t) {
		switch win.Block {
		case w1.BlockID:
			if len(win.Command) == 0 || !strings.Contains(strings.Join(win.Command, " "), "droid") {
				t.Fatalf("w1 command %v", win.Command)
			}
		case w2.BlockID:
			if len(win.Command) == 0 || !strings.Contains(strings.Join(win.Command, " "), "codex") {
				t.Fatalf("w2 command %v", win.Command)
			}
		}
	}

	// The Monitor wakes both workers in the same tick with independent
	// deliverables, which is the parallel dispatch A01 asks for.
	me := newMonitorEnv(e)
	me.idle("w1")
	me.idle("w2")
	mon := me.acquire(monitor.Config{AckTimeout: time.Minute})
	me.tick(mon)
	if len(me.rt.Submitted) != 2 {
		t.Fatalf("submitted %d pointers, want 2: %+v", len(me.rt.Submitted), me.rt.Submitted)
	}
	if me.rt.Submitted[0].Block == me.rt.Submitted[1].Block {
		t.Fatalf("both pointers went to %s", me.rt.Submitted[0].Block)
	}
	d1, d2 := me.deliveries("w1"), me.deliveries("w2")
	if len(d1) != 1 || len(d2) != 1 || d1[0].State != board.DeliverySent || d2[0].State != board.DeliverySent {
		t.Fatalf("deliveries w1=%+v w2=%+v", d1, d2)
	}
	if len(d1[0].Sources) != 1 || len(d2[0].Sources) != 1 {
		t.Fatalf("each worker should receive its own assign: %+v %+v", d1[0], d2[0])
	}
	for i, member := range []string{"w1", "w2"} {
		ds := d1
		if member == "w2" {
			ds = d2
		}
		if !strings.Contains(me.rt.Submitted[i].Text, "--delivery "+strconv.FormatInt(ds[0].ID, 10)) {
			t.Fatalf("pointer %q has no delivery %d", me.rt.Submitted[i].Text, ds[0].ID)
		}
		e.cli(member).must("ack", "--delivery", strconv.FormatInt(ds[0].ID, 10))
	}

	// Both workers commit independently in their own worktrees.
	e.cli("w1").must("task", "start", "--task", "T1")
	e.cli("w2").must("task", "start", "--task", "T2")
	head1 := e.commitWork("w1", "src/one.go", "package src\n\nfunc One() {}\n", "T1 one")
	head2 := e.commitWork("w2", "src/two.go", "package src\n\nfunc Two() {}\n", "T2 two")
	ev1 := e.submitEvidence("w1", "T1")
	e.submitEvidence("w2", "T2")
	if head1 == head2 || head1 == "" || head2 == "" {
		t.Fatalf("heads %q %q", head1, head2)
	}
	if got := e.taskState("T1"); got != board.ReviewPending {
		t.Fatalf("T1 is %s, want review_pending", got)
	}
	if got := e.taskState("T2"); got != board.ReviewPending {
		t.Fatalf("T2 is %s, want review_pending", got)
	}

	// The independent verifier rejects T1 once, with a reproduction log.
	e.review("T1", "v1", "changes", "the guard misses the empty case; see the failing command in the log")
	st = e.state()
	t1 := taskOf(t, st, "T1")
	if t1.State != board.ChangesRequested || t1.ReworkCount != 1 {
		t.Fatalf("T1 after rejection: state=%s rework=%d", t1.State, t1.ReworkCount)
	}
	if t1.Review == nil || t1.Review.Verifier != "v1" {
		t.Fatalf("review %+v", t1.Review)
	}

	// The rework keeps the same worker under a new epoch, and the verifier
	// accepts only the second submission.
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	e.cli("w1").must("task", "start", "--task", "T1")
	head3 := e.commitWork("w1", "src/one.go", "package src\n\nfunc One() {}\n\nfunc OneFixed() {}\n", "T1 fix")
	ev2 := e.submitEvidence("w1", "T1")
	if ev2 == ev1 {
		t.Fatal("rework produced no new evidence")
	}
	e.review("T1", "v1", "pass", "the empty case is covered now")
	st = e.state()
	t1 = taskOf(t, st, "T1")
	if t1.State != board.Verified || t1.AcceptedCommit != head3 {
		t.Fatalf("T1 after acceptance: state=%s accepted=%s want %s", t1.State, t1.AcceptedCommit, head3)
	}
	if len(t1.Attempts) != 2 || t1.Attempts[0].Worker != "w1" || t1.Attempts[1].Worker != "w1" {
		t.Fatalf("attempts %+v", t1.Attempts)
	}
	for _, a := range t1.Attempts {
		if a.Worker == "v1" {
			t.Fatal("the verifier worked on the task it reviewed")
		}
	}
	if t1.Review.Verifier != "v1" {
		t.Fatalf("verifier %s", t1.Review.Verifier)
	}
	// The other worker's work is untouched by the review/rework cycle.
	if got := gitIn(t, e.worktree("w2"), "rev-parse", "HEAD"); got != head2 {
		t.Fatalf("w2 head moved to %s, want %s", got, head2)
	}
}

// TestA01_RealHarnessParallelE2E is the real-runtime half of A01. It is gated
// because it starts actual harness processes through Rex and needs at least two
// installed, safely auto-submittable harnesses.
func TestA01_RealHarnessParallelE2E(t *testing.T) {
	if os.Getenv("SWARM_E2E") != "1" {
		t.Skip("set SWARM_E2E=1 to run the real two-harness integration; the fake-runtime test above covers the protocol path")
	}
	harnesses := strings.Split(os.Getenv("SWARM_E2E_HARNESSES"), ",")
	if len(harnesses) < 2 || harnesses[0] == "" || harnesses[1] == "" {
		t.Skip("set SWARM_E2E_HARNESSES=harnessA,harnessB to name two installed harnesses")
	}
	if harnesses[0] == harnesses[1] {
		t.Fatalf("SWARM_E2E_HARNESSES names the same harness twice")
	}
	e := newSwarm(t)
	coord := e.realCLI("coordinator")
	e.createTask("T1")
	e.createTask("T2")
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", harnesses[0], "--base", "HEAD")
	coord.must("assign", "--task", "T2", "--worker", "w2", "--agent", harnesses[1], "--base", "HEAD")
	coord.must("member", "start", "--member", "w1", "--role", "worker", "--agent", harnesses[0])
	coord.must("member", "start", "--member", "w2", "--role", "worker", "--agent", harnesses[1])
	st := e.state()
	if st.Members["w1"] == nil || st.Members["w2"] == nil ||
		st.Members["w1"].Worktree == st.Members["w2"].Worktree ||
		st.Members["w1"].Agent == st.Members["w2"].Agent {
		t.Fatalf("real harnesses not registered independently: %+v", st.Members)
	}
	// Leave no windows or clean worktrees behind.
	e.realCLI("user").must("stop")
	e.realCLI("user").must("teardown")
}
