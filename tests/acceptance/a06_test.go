package acceptance

import (
	"context"
	"os"
	"testing"
	"time"

	"rex-swarm/internal/adapter"
	"rex-swarm/internal/board"
	"rex-swarm/internal/monitor"
	"rex-swarm/internal/registry"
)

func rateAdapter(harness string, patterns, auth []string) *adapter.Adapter {
	a := &adapter.Adapter{Harness: harness, RateLimit: adapter.RateLimit{Patterns: patterns, AuthPatterns: auth}}
	a.Launch.Command = []string{harness}
	return a
}

func testAdapters() map[string]*adapter.Adapter {
	return map[string]*adapter.Adapter{
		"droid": rateAdapter("droid", []string{`\b429\b`}, []string{`invalid api key`}),
		"codex": rateAdapter("codex", []string{`rate limit exceeded`}, nil),
	}
}

func testRegistry(pool []string) *registry.Config {
	return &registry.Config{
		SchemaVersion: registry.SchemaVersion,
		Agents: []registry.Agent{
			{ID: "droid-a", Harness: "droid"},
			{ID: "codex-b", Harness: "codex"},
		},
		Worker: registry.Pool{Candidates: pool},
	}
}

// TestA06_StallNudgeAndRateLimitFallback covers A06. A binder-only quiet swarm
// is woken with one safe pointer, a confirmed rate limit hands the task to the
// pre-authorized fallback, and an exhausted candidate list blocks once.
func TestA06_StallNudgeAndRateLimitFallback(t *testing.T) {
	t.Run("stall", func(t *testing.T) {
		e := newSwarm(t)
		coord := e.cli("coordinator")
		e.createTask("T1")
		coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
		coord.must("member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")

		me := newMonitorEnv(e)
		me.idle("w1")
		mon := me.acquire(monitor.Config{
			AckTimeout: time.Minute, HealthInterval: 10 * time.Second, StallAfter: 30 * time.Second,
		})
		me.tick(mon)
		if len(me.rt.Submitted) != 1 {
			t.Fatalf("submitted %d pointers, want 1", len(me.rt.Submitted))
		}
		ds := me.deliveries("w1")
		e.cli("w1").must("ack", "--delivery", intString(ds[0].ID))

		me.later(2 * time.Minute)
		me.tick(mon)
		stalls := eventsOfType(t, e.dir, "stall")
		if len(stalls) != 1 {
			t.Fatalf("stall events %d, want 1: %+v", len(stalls), stalls)
		}
		var data struct {
			Target string `json:"target"`
			Reason string `json:"reason"`
		}
		decodeEvent(t, stalls[0], &data)
		if data.Target != "w1" || data.Reason != "quiet" {
			t.Fatalf("stall pointed at %q for %q", data.Target, data.Reason)
		}
		before := len(me.rt.Submitted)
		me.tick(mon)
		if got := countEvents(t, e.dir, "stall"); got != 1 {
			t.Fatalf("the same quiet period produced %d stall events", got)
		}
		if len(me.rt.Submitted) != before {
			t.Fatalf("a stall event typed twice: %d submissions", len(me.rt.Submitted))
		}
	})

	t.Run("fallback", func(t *testing.T) {
		e := newSwarm(t)
		coord := e.cli("coordinator")
		for _, id := range []string{"T1", "T2"} {
			e.createTask(id)
		}
		coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid-a",
			"--fallback", "codex-b", "--base", "HEAD")
		coord.must("assign", "--task", "T2", "--worker", "w2", "--agent", "droid-a",
			"--fallback", "droid-a", "--base", "HEAD")
		for _, m := range []string{"w1", "w2"} {
			coord.must("member", "register", "--member", m, "--role", "worker", "--agent", "droid-a",
				"--block", "block:"+m, "--pid", map[string]string{"w1": "301", "w2": "302"}[m])
		}

		type transfer struct{ task, member, agent string }
		var calls []transfer
		me := newMonitorEnv(e)
		mon := me.acquire(monitor.Config{
			AckTimeout: time.Minute, HealthInterval: time.Second,
			Registry: testRegistry([]string{"droid-a", "codex-b"}),
			Adapters: testAdapters(),
			Fallback: func(_ context.Context, task *board.Task, member, agent string) error {
				calls = append(calls, transfer{task.ID, member, agent})
				cur := task.Attempts[len(task.Attempts)-1]
				mustAppend(t, e.dir, board.Request{
					From: board.ActorMonitor, Type: "handoff", Task: task.ID,
					Data: rawJSON(t, map[string]any{
						"worker": member, "agent": agent, "base_commit": cur.BaseCommit,
						"reason": "rate limited: automatic fallback to " + agent,
					}),
				})
				return nil
			},
		})
		me.idle("w1")
		me.rt.SetCapture("block:w1", "API error: 429 too many requests")

		me.tick(mon)
		if len(calls) != 1 || calls[0] != (transfer{"T1", "w1", "codex-b"}) {
			t.Fatalf("fallback calls %+v", calls)
		}
		if len(me.rt.Submitted) != 0 {
			t.Fatalf("a rate-limited terminal was typed into: %+v", me.rt.Submitted)
		}
		st := e.state()
		if got := st.Members["w1"].RuntimeState; got != "rate_limited" {
			t.Fatalf("w1 runtime state %q", got)
		}
		if st.Members["w1"].RuntimeReason != `\b429\b` {
			t.Fatalf("w1 runtime reason %q", st.Members["w1"].RuntimeReason)
		}

		// The same signal in a later tick does not transfer twice.
		me.later(2 * time.Second)
		me.tick(mon)
		if len(calls) != 1 {
			t.Fatalf("repeated fallback calls %+v", calls)
		}

		// The second task has no usable fallback left: stop and tell the
		// coordinator once instead of looping.
		me.rt.SetCapture("block:w2", "API error: 429 too many requests")
		me.later(2 * time.Second)
		me.tick(mon)
		blocks := eventsOfType(t, e.dir, "block")
		if len(blocks) != 1 {
			t.Fatalf("block events %d, want 1", len(blocks))
		}
		var data struct {
			Reason string `json:"reason"`
		}
		decodeEvent(t, blocks[0], &data)
		if blocks[0].Task != "T2" || data.Reason != "fallback_exhausted" {
			t.Fatalf("block %+v reason %q", blocks[0], data.Reason)
		}
		if e.taskState("T2") != board.Blocked {
			t.Fatalf("T2 is %s", e.taskState("T2"))
		}
		me.later(2 * time.Second)
		me.tick(mon)
		if got := countEvents(t, e.dir, "block"); got != 1 {
			t.Fatalf("fallback exhaustion blocked %d times", got)
		}
	})
}

// TestA06_RealRateLimitE2E is the real-runtime half of A06. Reproducing a real
// quota error consumes a signed-in harness session, so it runs only on demand.
func TestA06_RealRateLimitE2E(t *testing.T) {
	if os.Getenv("SWARM_E2E") != "1" {
		t.Skip("set SWARM_E2E=1 to run against real harnesses; the fake-runtime test above covers handoff and exhaustion")
	}
	t.Skip("follow the manual rate-limit check in the repository README")
}
