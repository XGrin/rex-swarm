package acceptance

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/monitor"
)

func TestA04_InterruptedMemberLaunch(t *testing.T) {
	for _, scenario := range []string{"confirmed", "foreign window", "no window", "stale assignment"} {
		t.Run(scenario, func(t *testing.T) {
			e := newSwarm(t)
			coord := e.cli("coordinator")
			e.createTask("T1")
			coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
			start := []string{"--request-id", "start-worker-a04", "member", "start", "--member", "w1", "--role", "worker", "--agent", "droid"}
			interrupted := e.cli("coordinator")
			interrupted.extra = map[string]string{"REX_FAKE_INTERRUPT_LAUNCH": "1"}
			if code, out, err := interrupted.run(start...); code != -1 {
				t.Fatalf("starting process was not killed: exit %d, %s%s", code, out, err)
			}
			windows := readRex(t, e).Windows
			if len(windows) != 1 {
				t.Fatalf("interrupted start created %d windows, want one", len(windows))
			}
			// Rebuild from the log to check that the intent survives a lost snapshot.
			if err := os.Remove(filepath.Join(e.dir, "state.json")); err != nil {
				t.Fatal(err)
			}
			st := e.state()
			pending := st.MemberLaunches["w1"]
			if st.Members["w1"] != nil || pending == nil || pending.Generation != 1 || pending.Task != "T1" ||
				pending.Epoch != st.Tasks["T1"].Epoch || pending.Worktree == "" {
				t.Fatalf("unexpected state after interrupted launch: member=%+v launch=%+v", st.Members["w1"], pending)
			}
			switch scenario {
			case "foreign window":
				seedRex(t, e, rexTab{ID: "foreign", Label: windows[0].Label, Block: "foreign", PID: 80})
			case "no window":
				seedRex(t, e)
			case "stale assignment":
				if code, _, _ := coord.run("handoff", "--task", "T1", "--worker", "w2", "--agent", "droid", "--reason", "assignment changed"); code == 0 {
					t.Fatal("handoff granted a new worker authority while a launch was unresolved")
				}
				e.createTask("T2") // Keep the swarm active while this launch loses authority.
				coord.must("cancel", "--task", "T1", "--reason", "assignment cancelled")
			}
			for range 2 {
				coord.must("monitor", "--once")
			}
			st = e.state()
			if scenario == "confirmed" {
				m := st.Members["w1"]
				if m == nil || m.BlockID != windows[0].Block || m.PID != windows[0].PID || m.Generation != 1 ||
					st.MemberLaunches["w1"] != nil || countEvents(t, e.dir, "member_register") != 1 ||
					len(readRex(t, e).Windows) != 1 {
					t.Fatalf("recovery changed the pane or registration: member=%+v", m)
				}
				coord.must(start...)
				ds := st.MemberDeliveries("w1")
				if len(ds) != 1 || ds[0].State != board.DeliverySent {
					t.Fatalf("expected one delivery to the recovered member, got %+v", ds)
				}
				worker := e.cli("w1")
				worker.must("ack", "--delivery", strconv.FormatInt(ds[0].ID, 10))
				worker.must("task", "start", "--task", "T1")
				if got := e.taskState("T1"); got != board.Running {
					t.Fatalf("recovered task is %s", got)
				}
				return
			}
			if st.Members["w1"] != nil || st.MemberLaunches["w1"] == nil || len(st.Deliveries) != 0 {
				t.Fatalf("unconfirmed launch became active: %+v", st)
			}
			if scenario == "no window" {
				if len(readRex(t, e).Windows) != 0 {
					t.Fatal("Monitor created another window")
				}
				if code, _, _ := coord.run(start...); code == 0 {
					t.Fatal("ordinary retry should not open a new pane after an uncertain start")
				}
				coord.must(append(start, "--retry-launch")...)
				if got := e.state().Members["w1"]; got == nil || got.Generation != 1 || len(readRex(t, e).Windows) != 1 {
					t.Fatalf("explicit retry did not start one member: %+v", got)
				}
			}
			if scenario == "foreign window" {
				if code, _, _ := coord.run(append(start, "--retry-launch")...); code == 0 {
					t.Fatal("explicit retry should leave the foreign window alone")
				}
				coord.must("stop")
				out := coord.must("teardown")
				if !strings.Contains(out, "kept window w1") || !strings.Contains(out, "kept worktree "+pending.Worktree) ||
					len(readRex(t, e).Windows) != 1 {
					t.Fatalf("teardown did not protect the unresolved launch: %s", out)
				}
			}
			if scenario == "stale assignment" {
				if code, _, _ := coord.run("member", "launch-cancel", "--member", "w1"); code == 0 {
					t.Fatal("cancel accepted while the original pane was still open")
				}
				seedRex(t, e) // The operator closed the interrupted launch's pane.
				coord.must("cancel", "--reason", "end the swarm")
				coord.must("member", "launch-cancel", "--member", "w1")
				if got := e.state(); got.MemberLaunches["w1"] != nil || !got.CancelledLaunchWorktrees[pending.Worktree] {
					t.Fatal("cancelling the stale launch lost its worktree or left the intent active")
				}
				out := coord.must("teardown")
				if !strings.Contains(out, "removed worktree "+pending.Worktree) {
					t.Fatalf("teardown did not reclaim the cancelled launch worktree: %s", out)
				}
			}
		})
	}
}

func TestA04_StoppedMemberMustCloseOldWindow(t *testing.T) {
	e := newSwarm(t)
	coord := e.cli("coordinator")
	e.createTask("T1")
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	start := []string{"member", "start", "--member", "w1", "--role", "worker", "--agent", "droid"}
	coord.must(start...)
	coord.must("member", "stop", "--member", "w1")
	if code, _, err := coord.run(start...); code == 0 || !strings.Contains(err, "close its previous Rex window") {
		t.Fatalf("starting the stopped member with its old window open: %d %s", code, err)
	}
	seedRex(t, e)
	coord.must(start...)
	if m := e.state().Members["w1"]; m.Stopped || m.Generation != 2 {
		t.Fatalf("replacement did not activate generation 2: %+v", m)
	}
}

// TestA04_MonitorRestartRecoversWithoutRepeating covers A04. Deliveries are
// recovered across a Monitor restart, an interrupted dispatch becomes an
// uncertain send that a person must check, and a block event is not repeated.
func TestA04_MonitorRestartRecoversWithoutRepeating(t *testing.T) {
	e := newSwarm(t)
	coord := e.cli("coordinator")
	for _, id := range []string{"T1", "T2", "T3", "T4", "T5"} {
		e.createTask(id)
	}
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	coord.must("assign", "--task", "T2", "--worker", "w2", "--agent", "droid", "--base", "HEAD")
	coord.must("assign", "--task", "T3", "--worker", "w3", "--agent", "droid", "--base", "HEAD")
	coord.must("assign", "--task", "T5", "--worker", "w5", "--agent", "droid", "--base", "HEAD")
	for _, m := range []string{"w1", "w2", "w3", "w5"} {
		coord.must("member", "start", "--member", m, "--role", "worker", "--agent", "droid")
	}

	me := newMonitorEnv(e)
	me.idle("w1")
	me.idle("w2")
	mon := me.acquire(monitor.Config{AckTimeout: time.Minute})
	me.tick(mon)
	if len(me.rt.Submitted) != 2 {
		t.Fatalf("first tick submitted %d pointers, want 2", len(me.rt.Submitted))
	}
	if got := me.deliveries("w3"); len(got) != 1 || got[0].State != board.DeliveryPending {
		t.Fatalf("w3 delivery %+v, want one pending", got)
	}
	if got := me.deliveries("w5"); len(got) != 1 || got[0].State != board.DeliveryPending {
		t.Fatalf("w5 delivery %+v, want one pending", got)
	}

	// Interrupt a dispatch: the intent is durable but no send result exists.
	st := e.state()
	w3 := st.Members["w3"]
	d3 := me.deliveries("w3")[0]
	mustAppend(t, e.dir, board.Request{
		From: board.ActorMonitor, Type: "delivery_dispatch",
		Data: rawJSON(t, map[string]any{"delivery_id": d3.ID, "generation": w3.Generation}),
	})
	createsBefore := countEvents(t, e.dir, "delivery_create")
	sendsBefore := countEvents(t, e.dir, "delivery_send")
	if err := mon.Close(); err != nil {
		t.Fatal(err)
	}

	// A restarted Monitor recovers the intent exactly once and preserves the
	// pending deliveries of members it could not safely wake.
	mon2 := me.acquire(monitor.Config{AckTimeout: time.Minute})
	me.tick(mon2)
	d3 = e.state().Deliveries[d3.ID]
	if d3.State != board.DeliveryUncertain || d3.Reason != "dispatch was interrupted" {
		t.Fatalf("recovered delivery %+v", d3)
	}
	if got := len(eventsOfType(t, e.dir, "delivery_send")); got != sendsBefore+1 {
		t.Fatalf("recovery wrote %d send results, want 1 more than %d", got, sendsBefore)
	}
	if got := me.deliveries("w5"); len(got) != 1 || got[0].State != board.DeliveryPending {
		t.Fatalf("pending delivery of w5 changed: %+v", got)
	}
	if got := countEvents(t, e.dir, "delivery_create"); got != createsBefore {
		t.Fatalf("restart duplicated delivery_create: %d -> %d", createsBefore, got)
	}
	if len(me.rt.Submitted) != 2 {
		t.Fatalf("restart submitted %d more pointers", len(me.rt.Submitted)-2)
	}

	// A block is not re-sent just because the Monitor restarted.
	coord.must("block", "--task", "T4", "--reason", "waiting for the user")
	if got := countEvents(t, e.dir, "block"); got != 1 {
		t.Fatalf("block events %d", got)
	}
	me.tick(mon2)
	if got := countEvents(t, e.dir, "block"); got != 1 {
		t.Fatalf("restarted Monitor repeated the block: %d", got)
	}
	t4 := e.state().Tasks["T4"]
	if t4.State != board.Blocked || t4.Resume == nil || !t4.Resume.UnblockBy.Coordinator {
		t.Fatalf("T4 after block: %+v", t4)
	}
	if lines := strings.Count(e.cli("coordinator").must("board"), "\n"); lines == 0 {
		t.Fatal("the board is unreadable")
	}
}
