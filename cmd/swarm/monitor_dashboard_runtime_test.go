package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/uniseg"

	"rex-swarm/internal/board"
)

func TestMonitorWrapCommandKeepsLongArguments(t *testing.T) {
	long := strings.Repeat("x", 64)
	for _, command := range []string{
		"swarm merge --commit 0123456789ab",
		"swarm resume --task " + long,
		"swarm member start --member " + long + " --role verifier --agent " + long,
	} {
		for _, width := range []int{20, 34, 100} {
			lines := wrapCommand(command, "  ", width)
			for i, line := range lines {
				if uniseg.StringWidth(line) > width {
					t.Errorf("width %d: line %q is too wide", width, line)
				}
				if i < len(lines)-1 && !strings.HasSuffix(line, "\\") {
					t.Errorf("width %d: line %q needs a continuation", width, line)
				}
			}
			joined := strings.ReplaceAll(strings.Join(lines, "\n"), "\\\n", "")
			if got := strings.Join(strings.Fields(joined), " "); got != command {
				t.Errorf("width %d: command = %q, want %q", width, got, command)
			}
		}
	}
}

func TestMonitorDashboardRefreshesActivityAndRecovers(t *testing.T) {
	e := newFeedEnv(t, "refresh")
	e.create("T1", "first")
	e.ok("coordinator", "assign", "--task", "T1", "--worker", "backend", "--agent", "droid", "--base", "HEAD")
	e.startMember("backend", "worker", "droid")
	d := monitorDashboard{feed: newFeed(&e.out, openDashboardTestBoard(t, e), time.UTC)}
	if !d.refresh(nil) || d.refresh(nil) {
		t.Fatal("initial events should produce one refresh")
	}

	for i := 1; i <= 10; i++ {
		note := write(t, e.tmp, fmt.Sprintf("note-%d.md", i), fmt.Sprintf("message %d", i))
		e.ok("backend", "post", "--task", "T1", "--body-file", note)
	}
	e.idle("backend")
	e.ok("monitor", "monitor", "--once")
	if !d.refresh(nil) || len(d.activity) != feedEvents {
		t.Fatalf("activity did not retain the latest %d events: %#v", feedEvents, d.activity)
	}
	for i, key := range d.activity {
		if key.kind != "note" || key.text != fmt.Sprintf("Note: message %d", i+3) {
			t.Fatalf("unexpected activity row %d: %#v", i, key)
		}
	}
	if got := d.latest["backend"]; got.id != d.activity[feedEvents-1].id || got.task != "T1" {
		t.Fatalf("latest member event = %#v", got)
	}
	log := filepath.Join(e.dir, "board.jsonl")
	if err := os.Rename(log, log+".away"); err != nil {
		t.Fatal(err)
	}
	if changed := d.refresh(nil); !changed || d.err == nil {
		t.Fatalf("missing board log was not reported: changed=%v err=%v", changed, d.err)
	}
	if err := os.Rename(log+".away", log); err != nil {
		t.Fatal(err)
	}
	if changed := d.refresh(nil); !changed || d.err != nil || d.refresh(nil) {
		t.Fatalf("restored log did not clear the error exactly once: changed=%v err=%v", changed, d.err)
	}
}

type dashboardTestScreen struct {
	tcell.SimulationScreen
	frames chan string
}

func (s *dashboardTestScreen) Show() {
	s.SimulationScreen.Show()
	s.frames <- dashboardScreenText(s.SimulationScreen)
}

func TestRunMonitorDashboardHandlesTicksResizeAndExit(t *testing.T) {
	for _, exit := range []string{"q", "Ctrl+C", "cancel context"} {
		t.Run(exit, func(t *testing.T) {
			e := newFeedEnv(t, "dashboard loop")
			f := newFeed(&e.out, openDashboardTestBoard(t, e), time.UTC)
			screen := &dashboardTestScreen{SimulationScreen: tcell.NewSimulationScreen(""), frames: make(chan string, 8)}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ticks := make(chan error, 1)
			done := make(chan error, 1)
			go func() {
				done <- runMonitorDashboard(ctx, screen, f, nil, func(ctx context.Context, after func(error)) {
					for {
						select {
						case <-ctx.Done():
							return
						case err := <-ticks:
							after(err)
						}
					}
				})
			}()
			waitFor := func(want string) {
				t.Helper()
				select {
				case frame := <-screen.frames:
					if !strings.Contains(frame, want) {
						t.Fatalf("frame lacks %q\n%s", want, frame)
					}
				case err := <-done:
					t.Fatalf("monitor exited before drawing %q: %v", want, err)
				case <-time.After(5 * time.Second):
					t.Fatalf("timed out waiting for %q", want)
				}
			}
			waitFor("dashboard loop")

			e.create("T1", "updated task")
			ticks <- errors.New("tick interrupted")
			waitFor("tick interrupted")
			ticks <- nil
			waitFor("updated task")

			screen.SetSize(120, 24)
			if err := screen.PostEvent(tcell.NewEventResize(120, 24)); err != nil {
				t.Fatal(err)
			}
			waitFor("Recent activity")
			switch exit {
			case "q":
				screen.InjectKey(tcell.KeyRune, 'q', tcell.ModNone)
			case "Ctrl+C":
				screen.InjectKey(tcell.KeyCtrlC, 0, tcell.ModNone)
			case "cancel context":
				cancel()
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("monitor did not shut down")
			}
		})
	}
}

type monitorInitFailure struct{ tcell.Screen }

func (monitorInitFailure) Init() error { return errors.New("screen init failed") }

func TestMonitorPresentationFallsBackAfterScreenInitFailure(t *testing.T) {
	e := newFeedEnv(t, "plain fallback")
	var out, stderr bytes.Buffer
	c := &cli{out: &out, eout: &stderr}
	runs := 0
	err := c.runMonitorPresentation(context.Background(), openDashboardTestBoard(t, e), nil, func(*cli) (tcell.Screen, error) {
		return monitorInitFailure{}, nil
	}, func(_ context.Context, after func(error)) {
		runs++
		e.create("T1", "plain tick")
		after(nil)
	})
	if err != nil || runs != 1 || !strings.Contains(out.String(), "plain fallback") ||
		!strings.Contains(out.String(), "plain tick") || !strings.Contains(stderr.String(), "screen init failed") {
		t.Fatalf("fallback: runs=%d err=%v\nstdout=%s\nstderr=%s", runs, err, out.String(), stderr.String())
	}
}

func openDashboardTestBoard(t *testing.T, e *feedEnv) *board.Store {
	t.Helper()
	store, err := board.Open(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	return store
}
