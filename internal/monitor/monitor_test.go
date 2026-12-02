package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
	"rex-swarm/internal/runtime/fake"
)

type env struct {
	t   *testing.T
	s   *board.Store
	rt  *fake.Runtime
	now time.Time
	n   int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	s, err := board.Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, s: s, rt: fake.New(), now: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	s.Now = func() time.Time { return e.now }
	e.ok(board.ActorCoordinator, "init", "", map[string]any{
		"swarm_id": "s1", "repo": "/repo", "goal": "g", "test_command": "go test ./...", "target_branch": "main", "base_commit": "base0",
		"limits": board.Limits{MaxRework: 3, MaxHandoffs: 2, MaxRestarts: 2},
	}, "")
	e.ok(board.ActorCoordinator, "task_create", "T1", map[string]any{"spec": map[string]any{
		"scope": "a.go", "forbidden": "none", "depends_on": []string{}, "done_definition": "tests pass", "delivery": "evidence",
	}}, "")
	return e
}

func (e *env) ok(from, typ, task string, data any, body string) int64 {
	e.t.Helper()
	e.n++
	raw, _ := json.Marshal(data)
	if data == nil {
		raw = nil
	}
	res, err := e.s.Append(board.Request{RequestID: fmt.Sprintf("test-%d", e.n), From: from, Type: typ, Task: task, Data: raw, Body: body})
	if err != nil {
		e.t.Fatalf("%s %s: %v", from, typ, err)
	}
	return res.EventID
}

func (e *env) register(member string, pid int) {
	e.ok(board.ActorCore, "member_register", "", map[string]any{"member": member, "role": board.RoleWorker, "agent": "droid-a", "block_id": "block:" + member, "pid": pid}, "")
}

func (e *env) assign(worker string) int64 {
	return e.ok(board.ActorCoordinator, "assign", "T1", map[string]any{"worker": worker, "agent": "droid-a", "base_commit": "base0"}, "")
}

func (e *env) monitor() *Monitor {
	e.t.Helper()
	m, err := Acquire(e.s, e.rt, Config{AckTimeout: time.Minute, Now: func() time.Time { return e.now }})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { m.Close() })
	return m
}

func (e *env) tick(m *Monitor) {
	e.t.Helper()
	if err := m.Tick(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) state() *board.State {
	st, err := e.s.State()
	if err != nil {
		e.t.Fatal(err)
	}
	return st
}

func (e *env) deliveries(member string) []*board.Delivery { return e.state().MemberDeliveries(member) }

func TestLaunchRecoveryLockSkipsDoNotThrottleOrBlockDispatch(t *testing.T) {
	e := newEnv(t)
	e.ok(board.ActorCore, "member_launch", "", board.MemberLaunch{Member: "v1", Role: board.RoleVerifier,
		Agent: "codex", Generation: 1, Marker: "mark-v1", Worktree: t.TempDir(), RegisterRequest: "reg-v1"}, "")
	e.register("w1", 101)
	e.assign("w1")
	e.rt.Idle("block:w1", 101)
	calls := 0
	m, err := Acquire(e.s, e.rt, Config{Now: func() time.Time { return e.now }, RecoverLaunches: func(context.Context) (bool, error) {
		calls++
		if calls == 1 {
			return false, nil // Launch lock is in use.
		}
		return true, &board.Error{Code: board.InvalidArgument, Msg: "invalid registration"}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	for range 3 {
		e.tick(m)
		e.now = e.now.Add(2 * time.Second)
	}
	if calls != 2 || len(e.rt.Submitted) != 1 {
		t.Fatalf("got %d checks and %d submissions, want 2 checks and 1 submission", calls, len(e.rt.Submitted))
	}
}

func (e *env) count(typ string) int {
	evs, err := e.s.Events(0)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

func (e *env) wantSubmissions(n int) {
	e.t.Helper()
	if len(e.rt.Submitted) != n {
		e.t.Fatalf("submitted %d pointers, want %d: %+v", len(e.rt.Submitted), n, e.rt.Submitted)
	}
}

func TestWakesIdleWorkerOnce(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.assign("w1")
	e.rt.Idle("block:w1", 100)
	m := e.monitor()
	e.tick(m)
	e.wantSubmissions(1)
	d := e.deliveries("w1")[0]
	if d.State != board.DeliverySent || e.rt.Submitted[0].Text != Pointer("swarm", "w1", d.ID) {
		t.Fatalf("delivery %+v, text %q", d, e.rt.Submitted[0].Text)
	}
	e.tick(m)
	e.wantSubmissions(1)
	e.ok("w1", "ack", "", map[string]any{"delivery_id": d.ID}, "")
	e.tick(m)
	e.wantSubmissions(1)
}

// A05: busy, blocked, unknown and impostor terminals are never typed into.
func TestNeverWakesUnsafeTerminals(t *testing.T) {
	cases := map[string]runtime.Status{
		"busy":                {State: runtime.Busy, OwnerPID: 100, ForegroundPID: 100},
		"waiting permission":  {State: runtime.WaitingPermission, OwnerPID: 100, ForegroundPID: 100},
		"unknown":             {State: runtime.Unknown},
		"exited":              {State: runtime.Exited, OwnerPID: 100},
		"stale record, shell": {State: runtime.Idle, OwnerPID: 100, ForegroundPID: 555},
		"other owner":         {State: runtime.Idle, OwnerPID: 777, ForegroundPID: 100},
		"exited, kept open":   {State: runtime.Idle, OwnerPID: 100, ForegroundPID: 0},
	}
	for name, st := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.register("w1", 100)
			e.assign("w1")
			e.rt.Set("block:w1", st)
			m := e.monitor()
			e.tick(m)
			e.tick(m)
			e.wantSubmissions(0)
			if d := e.deliveries("w1"); len(d) != 1 || d[0].State != board.DeliveryPending {
				t.Fatalf("deliveries %+v", d)
			}
			e.rt.Idle("block:w1", 100)
			e.tick(m)
			e.wantSubmissions(1)
		})
	}
}

func TestPausedMemberIsNotWoken(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.ok(board.ActorUser, "member_pause", "", map[string]any{"member": "w1"}, "")
	e.assign("w1")
	e.rt.Idle("block:w1", 100)
	m := e.monitor()
	e.tick(m)
	e.wantSubmissions(0)
	e.ok(board.ActorUser, "member_resume", "", map[string]any{"member": "w1"}, "")
	e.tick(m)
	e.wantSubmissions(1)
}

func TestMemberRegisteredAfterAssign(t *testing.T) {
	e := newEnv(t)
	e.assign("w1")
	m := e.monitor()
	e.tick(m)
	if n := e.count("delivery_create"); n != 0 {
		t.Fatalf("created %d deliveries for an unregistered member", n)
	}
	e.register("w1", 100)
	e.rt.Idle("block:w1", 100)
	e.tick(m)
	e.wantSubmissions(1)
}

func TestOneUnacknowledgedDeliveryPerMember(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.rt.Idle("block:w1", 100)
	m := e.monitor()
	noteTo := func(id string) {
		t.Helper()
		if _, err := e.s.Append(board.Request{RequestID: id, From: board.ActorCoordinator, Type: "note", Body: id, To: []string{"w1"}}); err != nil {
			t.Fatal(err)
		}
	}
	noteTo("n1")
	e.tick(m)
	e.wantSubmissions(1)
	noteTo("n2")
	noteTo("n3")
	e.tick(m)
	e.wantSubmissions(1)
	ds := e.deliveries("w1")
	if len(ds) != 2 || len(ds[1].Sources) != 2 || ds[1].State != board.DeliveryPending {
		t.Fatalf("deliveries %+v", ds)
	}
	e.ok("w1", "ack", "", map[string]any{"delivery_id": ds[0].ID}, "")
	e.tick(m)
	e.wantSubmissions(2)
}

// A05: an unanswered pointer is reported once and never re-sent on its own.
func TestAckTimeoutIsDiagnosticOnly(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.assign("w1")
	e.rt.Idle("block:w1", 100)
	m := e.monitor()
	e.tick(m)
	e.now = e.now.Add(61 * time.Second)
	e.tick(m)
	e.tick(m)
	if n := e.count("delivery_timeout"); n != 1 {
		t.Fatalf("%d timeout events", n)
	}
	e.wantSubmissions(1)
}

// R4: a member that is still busy or waiting for permission past the ACK
// timeout must not trigger a false delivery_timeout until it becomes idle
// without acknowledging.
func TestAckTimeoutDefersWhileBusyOrWaitingPermission(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.assign("w1")
	e.rt.Idle("block:w1", 100)
	m := e.monitor()
	e.tick(m)

	// Member started working and takes 90s before returning to idle.
	e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 100, ForegroundPID: 100})
	e.now = e.now.Add(65 * time.Second)
	e.tick(m)
	if n := e.count("delivery_timeout"); n != 0 {
		t.Fatalf("busy member triggered %d timeout events", n)
	}

	e.rt.Set("block:w1", runtime.Status{State: runtime.WaitingPermission, OwnerPID: 100, ForegroundPID: 100})
	e.now = e.now.Add(10 * time.Second)
	e.tick(m)
	if n := e.count("delivery_timeout"); n != 0 {
		t.Fatalf("waiting_permission member triggered %d timeout events", n)
	}

	// Once the member finishes its turn without acking, timeout fires once.
	e.rt.Idle("block:w1", 100)
	e.now = e.now.Add(10 * time.Second)
	e.tick(m)
	if n := e.count("delivery_timeout"); n != 1 {
		t.Fatalf("idle unacked member triggered %d timeout events, want 1", n)
	}
}

func TestFailedSubmitRetriesThenExpires(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.assign("w1")
	e.rt.Idle("block:w1", 100)
	e.rt.NextResults(runtime.Failed, runtime.Failed, runtime.Failed)
	m := e.monitor()
	for i := 0; i < 4; i++ {
		e.tick(m)
	}
	d := e.deliveries("w1")[0]
	if d.State != board.DeliveryExpired || d.Failures != board.MaxDeliveryRetries {
		t.Fatalf("%+v", d)
	}
	e.wantSubmissions(0)
}

func TestUncertainSubmitWaitsForAPerson(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.assign("w1")
	e.rt.Idle("block:w1", 100)
	e.rt.NextResults(runtime.Uncertain)
	m := e.monitor()
	e.tick(m)
	e.tick(m)
	e.wantSubmissions(1)
	d := e.deliveries("w1")[0]
	if d.State != board.DeliveryUncertain {
		t.Fatalf("%+v", d)
	}
	e.ok(board.ActorUser, "delivery_retry", "", map[string]any{"delivery_id": d.ID}, "")
	e.tick(m)
	e.wantSubmissions(2)
	if e.rt.Submitted[1].Text != Pointer("swarm", "w1", d.ID) {
		t.Fatal("a retry must reuse the same delivery id")
	}
}

// A04: a restarted Monitor rebuilds from the board without repeating work.
func TestMonitorRestart(t *testing.T) {
	t.Run("single instance", func(t *testing.T) {
		e := newEnv(t)
		m := e.monitor()
		if _, err := Acquire(e.s, e.rt, Config{}); board.CodeOf(err) != board.StateConflict {
			t.Fatalf("second monitor: %v", err)
		}
		m.Close()
		again, err := Acquire(e.s, e.rt, Config{})
		if err != nil {
			t.Fatal(err)
		}
		again.Close()
	})
	t.Run("no duplicate deliveries", func(t *testing.T) {
		e := newEnv(t)
		e.register("w1", 100)
		e.assign("w1")
		e.rt.Idle("block:w1", 100)
		first := e.monitor()
		e.tick(first)
		first.Close()
		second := e.monitor()
		e.tick(second)
		e.tick(second)
		if n := e.count("delivery_create"); n != 1 {
			t.Fatalf("%d delivery_create events", n)
		}
		e.wantSubmissions(1)
	})
	t.Run("crash between dispatch intent and submit", func(t *testing.T) {
		e := newEnv(t)
		e.register("w1", 100)
		e.assign("w1")
		e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 100, ForegroundPID: 100})
		first := e.monitor()
		e.tick(first)
		first.Close()
		d := e.deliveries("w1")[0]
		// What a Monitor that died right after persisting its intent leaves behind.
		e.ok(board.ActorMonitor, "delivery_dispatch", "", map[string]any{"delivery_id": d.ID, "generation": 1}, "")
		e.rt.Idle("block:w1", 100)

		restarted, err := Acquire(e.s, e.rt, Config{Now: func() time.Time { return e.now }})
		if err != nil {
			t.Fatal(err)
		}
		defer restarted.Close()
		e.tick(restarted)
		e.tick(restarted)
		e.wantSubmissions(0)
		if got := e.deliveries("w1")[0]; got.State != board.DeliveryUncertain {
			t.Fatalf("interrupted dispatch is %s", got.State)
		}
	})
	t.Run("automatic rework happens once", func(t *testing.T) {
		e := newEnv(t)
		e.register("w1", 100)
		e.ok(board.ActorCore, "member_register", "", map[string]any{"member": "v1", "role": board.RoleVerifier, "agent": "agy-a", "block_id": "block:v1", "pid": 200}, "")
		e.assign("w1")
		e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
		ev := e.ok("w1", "evidence", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1, "base_commit": "base0", "head_commit": "h1",
			"tests": []map[string]any{{"command": "go test", "exit_code": 1, "log": "l"}}}, "")
		e.ok(board.ActorCoordinator, "review_assign", "T1", map[string]any{"evidence_id": ev, "verifier": "v1"}, "")
		e.ok("v1", "review_start", "T1", map[string]any{"evidence_id": ev}, "")
		e.ok("v1", "verdict", "T1", map[string]any{"evidence_id": ev, "assignment_epoch": 1, "spec_version": 1, "head_commit": "h1", "result": "changes", "log": "l"}, "fails")

		first := e.monitor()
		e.tick(first)
		first.Close()
		second := e.monitor()
		e.tick(second)
		st := e.state()
		if got := st.Tasks["T1"]; got.State != board.Assigned || len(got.Attempts) != 2 {
			t.Fatalf("task %+v", got)
		}
		if n := e.count("assign"); n != 2 {
			t.Fatalf("%d assign events, want the original and one automatic rework", n)
		}
	})
}

// A delivery_send rejected because the board moved on during Submit must not
// stop the tick before other members are served.
func TestRejectedSendResultDoesNotStopTick(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.register("w2", 200)
	for _, w := range []string{"w1", "w2"} {
		if _, err := e.s.Append(board.Request{RequestID: "n-" + w, From: board.ActorCoordinator, Type: "note", Body: "hi", To: []string{w}}); err != nil {
			t.Fatal(err)
		}
	}
	e.rt.Idle("block:w1", 100)
	e.rt.Idle("block:w2", 200)
	once := true
	e.rt.DuringSubmit = func() {
		if once {
			once = false
			e.register("w1", 101)
		}
	}
	m := e.monitor()
	e.tick(m)
	e.wantSubmissions(2)
	if d := e.deliveries("w2")[0]; d.State != board.DeliverySent {
		t.Fatalf("w2 delivery is %s", d.State)
	}
}

// The restart event of an earlier epoch must not reach a worker the task was
// later handed to, even when a restarted Monitor rescans from event 0.
func TestRescanIgnoresSupersededEpochEvents(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.assign("w1")
	restart := e.ok(board.ActorCore, "restart", "T1", map[string]any{"reason": "stuck"}, "")
	m := e.monitor()
	e.tick(m)
	m.Close()
	e.register("w2", 200)
	handoff := e.ok(board.ActorCoordinator, "handoff", "T1", map[string]any{"worker": "w2", "agent": "droid-a", "base_commit": "base0"}, "")
	again := e.monitor()
	e.tick(again)
	ds := e.deliveries("w2")
	if len(ds) != 1 || len(ds[0].Sources) != 1 || ds[0].Sources[0] != handoff {
		t.Fatalf("w2 deliveries %+v (restart event %d)", ds, restart)
	}
}

// Automatic rework that is due while the worker is stopped happens once the
// worker is registered again, without restarting the Monitor.
func TestAutomaticReworkWaitsForStoppedWorker(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.ok(board.ActorCore, "member_register", "", map[string]any{"member": "v1", "role": board.RoleVerifier, "agent": "agy-a", "block_id": "block:v1", "pid": 200}, "")
	e.assign("w1")
	e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
	ev := e.ok("w1", "evidence", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1, "base_commit": "base0", "head_commit": "h1",
		"tests": []map[string]any{{"command": "go test", "exit_code": 1, "log": "l"}}}, "")
	e.ok(board.ActorCoordinator, "review_assign", "T1", map[string]any{"evidence_id": ev, "verifier": "v1"}, "")
	e.ok("v1", "review_start", "T1", map[string]any{"evidence_id": ev}, "")
	e.ok(board.ActorCoordinator, "member_stop", "", map[string]any{"member": "w1"}, "")
	e.ok("v1", "verdict", "T1", map[string]any{"evidence_id": ev, "assignment_epoch": 1, "spec_version": 1, "head_commit": "h1", "result": "changes", "log": "l"}, "fails")
	m := e.monitor()
	e.tick(m)
	if got := e.state().Tasks["T1"].State; got != board.ChangesRequested {
		t.Fatalf("rework ran for a stopped worker: %s", got)
	}
	e.register("w1", 101)
	e.tick(m)
	if got := e.state().Tasks["T1"]; got.State != board.Assigned || len(got.Attempts) != 2 {
		t.Fatalf("task %+v", got)
	}
}

func TestNewGenerationUsesNewPID(t *testing.T) {
	e := newEnv(t)
	e.register("w1", 100)
	e.assign("w1")
	e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 100, ForegroundPID: 100})
	m := e.monitor()
	e.tick(m)
	e.register("w1", 300)
	e.rt.Idle("block:w1", 100)
	e.tick(m)
	e.wantSubmissions(0)
	e.rt.Idle("block:w1", 300)
	e.tick(m)
	e.wantSubmissions(1)
}

// The coordinator is woken for what it must act on: new evidence, verdicts,
// questions and deliveries that need a person, but not for its own.
func TestCoordinatorNotifications(t *testing.T) {
	e := newEnv(t)
	e.ok(board.ActorCore, "member_register", "", map[string]any{"member": "coordinator", "role": board.RoleCoordinator, "agent": "droid", "block_id": "block:coord", "pid": 50}, "")
	e.register("w1", 100)
	e.ok(board.ActorCore, "member_register", "", map[string]any{"member": "v1", "role": board.RoleVerifier, "agent": "codex", "block_id": "block:v1", "pid": 200}, "")
	e.assign("w1")
	e.ok("w1", "task_start", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1}, "")
	q := e.ok("w1", "question", "T1", map[string]any{"blocking": false}, "which file?")
	ev := e.ok("w1", "evidence", "T1", map[string]any{"assignment_epoch": 1, "spec_version": 1, "base_commit": "base0", "head_commit": "h1",
		"tests": []map[string]any{{"command": "go test", "exit_code": 0, "log": "l"}}}, "")
	m := e.monitor()
	e.tick(m)
	sources := func() []int64 {
		var out []int64
		for _, d := range e.deliveries(board.ActorCoordinator) {
			out = append(out, d.Sources...)
		}
		return out
	}
	if got := sources(); !slices.Equal(got, []int64{q, ev}) {
		t.Fatalf("coordinator sources %v, want question %d and evidence %d", got, q, ev)
	}
	e.ok(board.ActorCoordinator, "review_assign", "T1", map[string]any{"evidence_id": ev, "verifier": "v1"}, "")
	e.rt.Set("block:coord", runtime.Status{State: runtime.Busy, OwnerPID: 50, ForegroundPID: 50})
	e.rt.Idle("block:v1", 200)
	e.rt.NextResults(runtime.Uncertain)
	e.tick(m)
	e.ok("v1", "review_start", "T1", map[string]any{"evidence_id": ev}, "")
	verdict := e.ok("v1", "verdict", "T1", map[string]any{"evidence_id": ev, "assignment_epoch": 1, "spec_version": 1, "head_commit": "h1", "result": "pass", "log": "l"}, "ok")
	e.tick(m)
	got := sources()
	if !slices.Contains(got, verdict) {
		t.Fatalf("verdict %d not sent to the coordinator: %v", verdict, got)
	}
	var uncertain int64
	evs, _ := e.s.Events(0)
	for _, x := range evs {
		if x.Type == "delivery_send" && strings.Contains(string(x.Data), "uncertain") {
			uncertain = x.ID
		}
	}
	if uncertain == 0 || !slices.Contains(got, uncertain) {
		t.Fatalf("uncertain delivery %d to v1 not reported to the coordinator: %v", uncertain, got)
	}
	for _, d := range e.deliveries(board.ActorCoordinator) {
		for _, src := range d.Sources {
			for _, x := range evs {
				if x.ID == src && x.Type == "review_assign" {
					t.Fatal("the coordinator was woken for its own review_assign")
				}
			}
		}
	}
}
