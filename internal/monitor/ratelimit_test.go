package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"rex-swarm/internal/adapter"
	"rex-swarm/internal/board"
	"rex-swarm/internal/registry"
	"rex-swarm/internal/runtime"
)

// rateAdapter builds a test adapter with measured patterns and a launchable
// command, which the fallback candidates require.
func rateAdapter(harness string, patterns, auth []string) *adapter.Adapter {
	a := &adapter.Adapter{Harness: harness, RateLimit: adapter.RateLimit{Patterns: patterns, AuthPatterns: auth}}
	a.Launch.Command = []string{harness}
	return a
}

func (e *env) adapters() map[string]*adapter.Adapter {
	return map[string]*adapter.Adapter{
		"droid": rateAdapter("droid", []string{`\b429\b`}, []string{`invalid api key`}),
		"codex": rateAdapter("codex", []string{`rate limit exceeded`}, nil),
		"agy":   rateAdapter("agy", []string{`quota exhausted`}, nil),
	}
}

func (e *env) registry(pool []string, agents ...registry.Agent) *registry.Config {
	if len(agents) == 0 {
		agents = []registry.Agent{
			{ID: "droid-a", Harness: "droid", QuotaGroup: "g-droid"},
			{ID: "codex-b", Harness: "codex", QuotaGroup: "g-codex"},
			{ID: "agy-c", Harness: "agy", QuotaGroup: "g-agy"},
		}
	}
	return &registry.Config{
		SchemaVersion: registry.SchemaVersion,
		Agents:        agents,
		Worker:        registry.Pool{Candidates: pool, MaxConcurrent: 8},
		QuotaGroups: map[string]registry.QuotaGroup{
			"g-droid": {}, "g-codex": {}, "g-agy": {},
		},
	}
}

func (e *env) registerRole(member, role, agent string, pid int) {
	e.ok(board.ActorCore, "member_register", "", map[string]any{
		"member": member, "role": role, "agent": agent, "block_id": "block:" + member, "pid": pid,
	}, "")
}

func (e *env) assignFallback(worker, agent string, fallback ...string) int64 {
	return e.ok(board.ActorCoordinator, "assign", "T1", map[string]any{
		"worker": worker, "agent": agent, "base_commit": "base0", "fallback_agents": fallback,
	}, "")
}

func (e *env) setHandoffLimit(n int) {
	e.ok(board.ActorCoordinator, "task_update", "T1", map[string]any{
		"limits": board.Limits{MaxRework: 3, MaxHandoffs: n, MaxRestarts: 2},
	}, "")
}

func (e *env) monitorConfig(reg *registry.Config, fallback func(context.Context, *board.Task, string, string) error) Config {
	return Config{
		AckTimeout:     time.Minute,
		HealthInterval: time.Second,
		Now:            func() time.Time { return e.now },
		Registry:       reg,
		Adapters:       e.adapters(),
		Fallback:       fallback,
	}
}

func (e *env) acquire(cfg Config) *Monitor {
	e.t.Helper()
	m, err := Acquire(e.s, e.rt, cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	return m
}

// tickLater advances the fake clock past the health interval and ticks once.
func (e *env) tickLater(m *Monitor) {
	e.t.Helper()
	e.now = e.now.Add(time.Minute)
	e.tick(m)
}

func (e *env) events(typ string) []board.Event {
	e.t.Helper()
	evs, err := e.s.Events(0)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []board.Event
	for _, ev := range evs {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func (e *env) runtimeStates(member, state string) []board.Event {
	e.t.Helper()
	var out []board.Event
	for _, ev := range e.events("runtime_state") {
		var d struct {
			Member string `json:"member"`
			State  string `json:"state"`
		}
		decodeData(&ev, &d)
		if d.Member == member && d.State == state {
			out = append(out, ev)
		}
	}
	return out
}

func countEvents(e *env, typ string) int { return len(e.events(typ)) }

func lastData(t *testing.T, ev board.Event) map[string]any {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRateLimitNeedsExactMeasuredPattern(t *testing.T) {
	e := newEnv(t)
	e.registerRole("w1", board.RoleWorker, "droid-a", 100)
	e.assignFallback("w1", "droid-a")
	e.rt.Idle("block:w1", 100)
	m := e.acquire(e.monitorConfig(e.registry([]string{"droid-a"}), nil))
	defer m.Close()

	// Nothing in an ordinary idle terminal is a quota signal.
	e.rt.SetCapture("block:w1", "all good\nno errors")
	e.tick(m)
	if n := len(e.runtimeStates("w1", string(runtime.RateLimited))); n != 0 {
		t.Fatalf("plain output produced %d rate_limited events", n)
	}

	e.rt.SetCapture("block:w1", "request failed\nHTTP 429 Too Many Requests")
	e.tickLater(m)
	es := e.runtimeStates("w1", string(runtime.RateLimited))
	if len(es) != 1 {
		t.Fatalf("rate_limited events = %d, want 1", len(es))
	}
	d := lastData(t, es[0])
	if d["reason"] != `\b429\b` || d["quota_group"] != "g-droid" {
		t.Fatalf("rate_limited data = %v", d)
	}

	// An ambiguous failure stays unknown: the structured state is what gets
	// recorded, and no quota diagnosis is invented.
	e.rt.SetCapture("block:w1", "something went wrong")
	e.tickLater(m)
	if got := e.state().Members["w1"].RuntimeState; got != string(runtime.Idle) {
		t.Fatalf("ambiguous output left state %q, want idle", got)
	}
}

func TestAuthPatternNotifiesWithoutHandoff(t *testing.T) {
	e := newEnv(t)
	e.registerRole("coordinator", board.RoleCoordinator, "droid", 50)
	e.registerRole("w1", board.RoleWorker, "droid-a", 100)
	e.assignFallback("w1", "droid-a", "codex-b")
	e.rt.Idle("block:w1", 100)
	e.rt.SetCapture("block:w1", "invalid api key: please log in again")
	calls := 0
	m := e.acquire(e.monitorConfig(e.registry([]string{"droid-a", "codex-b"}), func(context.Context, *board.Task, string, string) error {
		calls++
		return nil
	}))
	defer m.Close()

	e.tick(m)
	if calls != 0 {
		t.Fatal("authentication output triggered a handoff")
	}
	if n := len(e.runtimeStates("w1", string(runtime.RateLimited))); n != 0 {
		t.Fatalf("authentication output was recorded as rate_limited %d times", n)
	}
	notes := e.events("note")
	if len(notes) != 1 || len(notes[0].To) != 1 || notes[0].To[0] != board.ActorCoordinator {
		t.Fatalf("auth notes = %+v", notes)
	}
	if !strings.Contains(notes[0].Body, "invalid api key") {
		t.Fatalf("auth note body = %q", notes[0].Body)
	}

	// The same pattern is reported once per generation.
	e.tickLater(m)
	if n := countEvents(e, "note"); n != 1 {
		t.Fatalf("auth note repeated: %d notes", n)
	}
	if calls != 0 {
		t.Fatal("authentication output triggered a handoff on the second pass")
	}
}

func TestFallbackPicksFirstAuthorizedAgent(t *testing.T) {
	e := newEnv(t)
	e.registerRole("w1", board.RoleWorker, "droid-a", 100)
	e.assignFallback("w1", "droid-a", "codex-b", "agy-c")
	e.rt.Idle("block:w1", 100)
	e.rt.SetCapture("block:w1", "HTTP 429")
	var got []string
	m := e.acquire(e.monitorConfig(e.registry([]string{"droid-a", "codex-b", "agy-c"}),
		func(_ context.Context, t *board.Task, member, agent string) error {
			got = append(got, member+">"+agent)
			return nil
		}))
	defer m.Close()
	e.tick(m)
	if len(got) != 1 || got[0] != "w1>codex-b" {
		t.Fatalf("fallback calls = %v, want [w1>codex-b]", got)
	}
}

func TestFallbackSkipsIneligibleCandidates(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(e *env, reg *registry.Config)
		want string
	}{
		{
			name: "outside worker pool",
			set:  func(e *env, reg *registry.Config) {},
			want: "agy-c",
		},
		{
			name: "quota group cooling",
			set: func(e *env, reg *registry.Config) {
				e.registerRole("v1", board.RoleVerifier, "codex-b", 200)
				e.rt.Idle("block:v1", 200)
				e.ok(board.ActorMonitor, "runtime_state", "", map[string]any{
					"member": "v1", "generation": 1, "state": string(runtime.RateLimited), "quota_group": "g-codex",
				}, "")
				e.ok(board.ActorCore, "member_stop", "", map[string]any{"member": "v1", "reason": "gone"}, "")
			},
			want: "agy-c",
		},
		{
			name: "agent concurrency reached",
			set: func(e *env, reg *registry.Config) {
				reg.Agents[1].MaxConcurrent = 1
				e.registerRole("w2", board.RoleWorker, "codex-b", 300)
				e.rt.Idle("block:w2", 300)
				e.ok(board.ActorCoordinator, "task_create", "T2", map[string]any{"spec": map[string]any{
					"scope": "b", "forbidden": "none", "depends_on": []string{}, "done_definition": "d", "delivery": "e",
				}}, "")
				e.ok(board.ActorCoordinator, "assign", "T2", map[string]any{
					"worker": "w2", "agent": "codex-b", "base_commit": "base0"}, "")
				e.rt.Idle("block:w2", 300)
			},
			want: "agy-c",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.registerRole("w1", board.RoleWorker, "droid-a", 100)
			e.assignFallback("w1", "droid-a", "codex-b", "agy-c")
			e.rt.Idle("block:w1", 100)
			e.rt.SetCapture("block:w1", "HTTP 429")
			pool := []string{"droid-a", "codex-b", "agy-c"}
			if tc.want == "agy-c" && tc.name == "outside worker pool" {
				pool = []string{"droid-a", "agy-c"}
			}
			reg := e.registry(pool)
			tc.set(e, reg)
			var got []string
			m := e.acquire(e.monitorConfig(reg, func(_ context.Context, _ *board.Task, _, agent string) error {
				got = append(got, agent)
				return nil
			}))
			defer m.Close()
			e.tick(m)
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("fallback calls = %v, want [%s]", got, tc.want)
			}
		})
	}
}

func TestFallbackExhaustedBlocksOnce(t *testing.T) {
	e := newEnv(t)
	e.registerRole("coordinator", board.RoleCoordinator, "droid", 50)
	e.registerRole("w1", board.RoleWorker, "droid-a", 100)
	e.setHandoffLimit(0)
	e.assignFallback("w1", "droid-a", "codex-b")
	e.rt.Idle("block:w1", 100)
	e.rt.SetCapture("block:w1", "HTTP 429")
	calls := 0
	m := e.acquire(e.monitorConfig(e.registry([]string{"droid-a", "codex-b"}),
		func(context.Context, *board.Task, string, string) error { calls++; return nil }))
	defer m.Close()

	e.tick(m)
	if calls != 0 {
		t.Fatal("fallback ran although the handoff limit was reached")
	}
	blocks := e.events("block")
	if len(blocks) != 1 {
		t.Fatalf("block events = %d, want 1", len(blocks))
	}
	if reason := lastData(t, blocks[0])["reason"]; reason != "fallback_exhausted" {
		t.Fatalf("block reason = %v", reason)
	}
	if task := e.state().Tasks["T1"]; task.State != board.Blocked || task.Reason != "fallback_exhausted" {
		t.Fatalf("task = %s/%s", task.State, task.Reason)
	}
	dels := e.deliveries(board.ActorCoordinator)
	if len(dels) != 1 {
		t.Fatalf("coordinator deliveries = %d, want 1", len(dels))
	}

	// A later pass sees a blocked task and neither blocks nor notifies again.
	e.tickLater(m)
	if n := countEvents(e, "block"); n != 1 {
		t.Fatalf("block repeated: %d events", n)
	}
	if n := len(e.deliveries(board.ActorCoordinator)); n != 1 {
		t.Fatalf("coordinator delivery repeated: %d", n)
	}
}

func TestFallbackExhaustedWhenOnlyCurrentAgentAuthorized(t *testing.T) {
	e := newEnv(t)
	e.registerRole("w1", board.RoleWorker, "droid-a", 100)
	e.assignFallback("w1", "droid-a", "droid-a")
	e.rt.Idle("block:w1", 100)
	e.rt.SetCapture("block:w1", "HTTP 429")
	m := e.acquire(e.monitorConfig(e.registry([]string{"droid-a"}), func(context.Context, *board.Task, string, string) error {
		return nil
	}))
	defer m.Close()
	e.tick(m)
	if task := e.state().Tasks["T1"]; task.State != board.Blocked || task.Reason != "fallback_exhausted" {
		t.Fatalf("task = %s/%s", task.State, task.Reason)
	}
	if n := len(e.runtimeStates("w1", string(runtime.RateLimited))); n != 1 {
		t.Fatalf("rate_limited events = %d", n)
	}
}

func TestFallbackNotRepeatedAfterMonitorRestart(t *testing.T) {
	e := newEnv(t)
	e.registerRole("w1", board.RoleWorker, "droid-a", 100)
	e.assignFallback("w1", "droid-a", "codex-b")
	e.rt.Idle("block:w1", 100)
	e.rt.SetCapture("block:w1", "HTTP 429")
	calls := 0
	transfer := func(_ context.Context, task *board.Task, member, agent string) error {
		calls++
		e.ok(board.ActorMonitor, "handoff", task.ID, map[string]any{
			"worker": member, "agent": agent, "base_commit": "base0", "reason": "rate limited"}, "")
		return nil
	}
	cfg := e.monitorConfig(e.registry([]string{"droid-a", "codex-b"}), transfer)
	m := e.acquire(cfg)
	e.tick(m)
	if calls != 1 {
		t.Fatalf("fallback calls = %d, want 1", calls)
	}
	if task := e.state().Tasks["T1"]; task.HandoffCount != 1 {
		t.Fatalf("handoff count = %d", task.HandoffCount)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	// A fresh Monitor rebuilds its memory from the board: the task already
	// moved to the fallback agent, so no second transfer happens.
	restarted := e.acquire(cfg)
	defer restarted.Close()
	e.tickLater(restarted)
	if calls != 1 {
		t.Fatalf("restart repeated the transfer: %d calls", calls)
	}
	if n := len(e.events("handoff")); n != 1 {
		t.Fatalf("handoff events = %d, want 1", n)
	}
}

func TestBusyMemberIsNotCaptured(t *testing.T) {
	e := newEnv(t)
	e.registerRole("w1", board.RoleWorker, "droid-a", 100)
	e.assignFallback("w1", "droid-a", "codex-b")
	e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 100, ForegroundPID: 100})
	e.rt.SetCapture("block:w1", "HTTP 429")
	m := e.acquire(e.monitorConfig(e.registry([]string{"droid-a"}), nil))
	defer m.Close()
	e.tick(m)
	if len(e.rt.Captured) != 0 {
		t.Fatalf("captured a busy terminal: %v", e.rt.Captured)
	}
}

// A rate-limited member may look idle to the structured status and still have
// queued deliveries. Dispatch must neither type into it nor overwrite the
// recorded state.
func TestDispatchSkipsRateLimitedMember(t *testing.T) {
	e := newEnv(t)
	e.registerRole("w1", board.RoleWorker, "droid-a", 100)
	e.assignFallback("w1", "droid-a")
	e.rt.Set("block:w1", runtime.Status{State: runtime.Busy, OwnerPID: 100, ForegroundPID: 100})
	m := e.acquire(e.monitorConfig(e.registry([]string{"droid-a"}), nil))
	defer m.Close()

	// A busy member keeps its delivery pending.
	e.tick(m)
	dels := e.deliveries("w1")
	if len(dels) != 1 || dels[0].State != board.DeliveryPending {
		t.Fatalf("deliveries = %+v", dels)
	}

	// The harness now reports idle again but its output says it was throttled.
	e.rt.Idle("block:w1", 100)
	e.rt.SetCapture("block:w1", "HTTP 429 Too Many Requests")
	e.tickLater(m)

	if len(e.rt.Submitted) != 0 {
		t.Fatalf("typed into a rate-limited member: %+v", e.rt.Submitted)
	}
	if got := e.state().Members["w1"].RuntimeState; got != string(runtime.RateLimited) {
		t.Fatalf("runtime state = %q, want rate_limited", got)
	}
	if dels := e.deliveries("w1"); len(dels) != 1 || dels[0].State != board.DeliveryPending {
		t.Fatalf("delivery changed while rate limited: %+v", dels)
	}
}

// Fallbacks form a one-way list: after droid-a → codex-b → agy-c another rate
// limit exhausts the list instead of cycling back to codex-b.
func TestFallbackDoesNotCycle(t *testing.T) {
	e := newEnv(t)
	e.registerRole("w1", board.RoleWorker, "droid-a", 100)
	e.setHandoffLimit(3)
	e.assignFallback("w1", "droid-a", "codex-b", "agy-c")
	e.rt.Idle("block:w1", 100)
	e.rt.SetCapture("block:w1", "HTTP 429")
	var calls []string
	transfer := func(_ context.Context, task *board.Task, member, agent string) error {
		calls = append(calls, agent)
		e.ok(board.ActorMonitor, "member_stop", "", map[string]any{"member": member, "reason": "rate limited"}, "")
		e.ok(board.ActorMonitor, "handoff", task.ID, map[string]any{
			"worker": member, "agent": agent, "base_commit": "base0", "reason": "rate limited"}, "")
		e.ok(board.ActorCore, "member_register", "", map[string]any{
			"member": member, "role": board.RoleWorker, "agent": agent, "block_id": "block:" + member, "pid": 100 + len(calls)}, "")
		return nil
	}
	m := e.acquire(e.monitorConfig(e.registry([]string{"droid-a", "codex-b", "agy-c"}), transfer))
	defer m.Close()

	e.tick(m)
	e.rt.SetCapture("block:w1", "codex rate limit exceeded")
	e.tickLater(m)
	e.rt.SetCapture("block:w1", "quota exhausted")
	e.tickLater(m)

	if len(calls) != 2 || calls[0] != "codex-b" || calls[1] != "agy-c" {
		t.Fatalf("fallback sequence = %v, want [codex-b agy-c]", calls)
	}
	task := e.state().Tasks["T1"]
	if task.State != board.Blocked || task.Reason != "fallback_exhausted" {
		t.Fatalf("task = %s/%s, want blocked/fallback_exhausted", task.State, task.Reason)
	}
}

// The board is the record of a rate_limited observation: a restarted Monitor
// must not write the same state again and refresh the quota-group cooldown.
func TestRateLimitedStateSurvivesRestartWithoutRewrite(t *testing.T) {
	e := newEnv(t)
	e.registerRole("w1", board.RoleWorker, "droid-a", 100)
	e.assignFallback("w1", "droid-a", "codex-b")
	e.rt.Idle("block:w1", 100)
	e.rt.SetCapture("block:w1", "HTTP 429")
	cfg := e.monitorConfig(e.registry([]string{"droid-a", "codex-b"}), nil)
	m := e.acquire(cfg)
	e.tick(m)
	first := e.runtimeStates("w1", string(runtime.RateLimited))
	if len(first) != 1 {
		t.Fatalf("rate_limited events = %d, want 1", len(first))
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	restarted := e.acquire(cfg)
	defer restarted.Close()
	e.tickLater(restarted)
	if n := len(e.runtimeStates("w1", string(runtime.RateLimited))); n != 1 {
		t.Fatalf("restart rewrote rate_limited: %d events", n)
	}
	if mem := e.state().Members["w1"]; mem.RuntimeState != string(runtime.RateLimited) ||
		mem.RuntimeReason != `\b429\b` || mem.RuntimeQuotaGroup != "g-droid" {
		t.Fatalf("member state after restart = %+v", mem)
	}
}

// An ambiguous capture must leave the structured unknown state alone rather
// than invent a quota diagnosis.
func TestAmbiguousCaptureKeepsUnknown(t *testing.T) {
	e := newEnv(t)
	e.registerRole("w1", board.RoleWorker, "droid-a", 100)
	e.assignFallback("w1", "droid-a", "codex-b")
	e.rt.Set("block:w1", runtime.Status{State: runtime.Unknown})
	e.rt.SetCapture("block:w1", "something went wrong")
	calls := 0
	m := e.acquire(e.monitorConfig(e.registry([]string{"droid-a", "codex-b"}),
		func(context.Context, *board.Task, string, string) error { calls++; return nil }))
	defer m.Close()
	e.tick(m)
	if got := e.state().Members["w1"].RuntimeState; got != string(runtime.Unknown) {
		t.Fatalf("runtime state = %q, want unknown", got)
	}
	if n := len(e.runtimeStates("w1", string(runtime.RateLimited))); n != 0 {
		t.Fatalf("ambiguous output produced %d rate_limited events", n)
	}
	if calls != 0 {
		t.Fatal("ambiguous output triggered a handoff")
	}
}

// A transfer that fails after the member was stopped cannot be retried by the
// health pass, so the coordinator is told to recover it by hand.
func TestFallbackFailureAfterStopAsksForManualRecovery(t *testing.T) {
	e := newEnv(t)
	e.registerRole("w1", board.RoleWorker, "droid-a", 100)
	e.assignFallback("w1", "droid-a", "codex-b")
	e.rt.Idle("block:w1", 100)
	e.rt.SetCapture("block:w1", "HTTP 429")
	calls := 0
	transfer := func(_ context.Context, _ *board.Task, member, _ string) error {
		calls++
		e.ok(board.ActorMonitor, "member_stop", "", map[string]any{"member": member, "reason": "rate limited"}, "")
		return errors.New("launch failed")
	}
	m := e.acquire(e.monitorConfig(e.registry([]string{"droid-a", "codex-b"}), transfer))
	defer m.Close()
	e.tick(m)
	notes := e.events("note")
	if len(notes) != 1 || !strings.Contains(notes[0].Body, "Inspect the terminal before resuming") {
		t.Fatalf("failure notes = %+v", notes)
	}
	e.tickLater(m)
	if calls != 1 {
		t.Fatalf("stopped member was retried %d times", calls)
	}
}
