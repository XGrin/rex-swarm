package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"

	"rex-swarm/internal/sidebar/tui"
)

func initSwarm(t *testing.T, tasks ...string) env {
	t.Helper()
	repo := newRepo(t)
	dir := filepath.Join(repo, ".swarm", "s1")
	coord := env{"SWARM_DIR": dir, "SWARM_MEMBER": "coordinator", "SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"), "PATH": "/usr/bin"}
	if code, _, eout := swarm(t, coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "true"); code != 0 {
		t.Fatalf("init: %s", eout)
	}
	for _, id := range tasks {
		spec := write(t, t.TempDir(), "spec.json", `{"scope":"src","forbidden":"none","depends_on":[],"done_definition":"tests pass","delivery":"evidence"}`)
		if code, _, eout := swarm(t, coord, "task", "create", "--task", id, "--spec", spec); code != 0 {
			t.Fatalf("task create %s: %s", id, eout)
		}
	}
	return coord
}

func with(e env, extra map[string]string) env {
	out := env{}
	for k, v := range e {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// swarm sidebar toggles a pane of the Rex tab it runs in, so it needs a swarm
// and a pane, and reports a Rex it cannot reach.
func TestSidebarNeedsASwarmAndARexPane(t *testing.T) {
	coord := initSwarm(t, "T1")
	inPane := with(coord, map[string]string{"REX_BLOCK": "block:1", "SWARM_REX_BIN": "/nonexistent/rex"})

	code, _, eout := swarm(t, coord, "sidebar")
	if code != 2 || !strings.Contains(eout, "REX_BLOCK is not set; run this inside a Rex terminal") {
		t.Fatalf("outside a Rex pane: exit %d: %s", code, eout)
	}
	code, _, eout = swarm(t, env{"PATH": "/usr/bin", "REX_BLOCK": "block:1"}, "sidebar")
	if code != 2 || !strings.Contains(eout, "no swarm selected") {
		t.Fatalf("without a swarm: exit %d: %s", code, eout)
	}

	// A board without an init event is not a swarm yet.
	bare := t.TempDir()
	if err := os.WriteFile(filepath.Join(bare, "board.jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, eout = swarm(t, env{"PATH": "/usr/bin", "SWARM_DIR": bare, "REX_BLOCK": "block:1"}, "sidebar")
	if code != 5 || !strings.Contains(eout, "swarm is not initialized") {
		t.Fatalf("without an init event: exit %d: %s", code, eout)
	}

	code, _, eout = swarm(t, inPane, "sidebar")
	// The error names the Rex it was told to run.
	if code != 7 || !strings.Contains(eout, "sidebar: viewing the session of block:1") || !strings.Contains(eout, "/nonexistent/rex") {
		t.Fatalf("with a Rex that cannot run: exit %d: %s", code, eout)
	}
	code, out, _ := swarm(t, inPane, "--json", "sidebar")
	if code != 7 || !strings.Contains(out, `"message": "sidebar: viewing the session of block:1`) || strings.Contains(out, `"open"`) {
		t.Fatalf("--json with a Rex that cannot run: exit %d: %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(coord["SWARM_DIR"], sidebarRecords)); !os.IsNotExist(err) {
		t.Fatalf("a toggle that could not reach Rex touched the pane records (%v)", err)
	}
}

func TestSidebarViewChecksItsRequestBeforeOpeningTheTerminal(t *testing.T) {
	coord := initSwarm(t, "T1")
	dir := coord["SWARM_DIR"]
	// The panel needs no member, and reads the directory named to it.
	plain := env{"SWARM_DIR": dir, "PATH": "/usr/bin"}
	cases := []struct {
		e    env
		args []string
		want string
	}{
		{env{"PATH": "/usr/bin"}, []string{"sidebar", "view"}, "no swarm selected"},
		{plain, []string{"sidebar", "view", "--view", "table"}, `unknown view "table"`},
		{plain, []string{"sidebar", "view", "--interval", "1s"}, "flag provided but not defined: -interval"},
		{plain, []string{"--swarm", t.TempDir(), "sidebar", "view"}, "no swarm at"},
		{plain, []string{"sidebar", "view", "extra"}, `unexpected argument "extra"`},
	}
	old := newScreen
	newScreen = func() (tui.Screen, error) {
		t.Fatal("the terminal was opened for a request that cannot run")
		return nil, nil
	}
	t.Cleanup(func() { newScreen = old })
	for _, c := range cases {
		code, _, eout := swarm(t, c.e, c.args...)
		if code != 2 || !strings.Contains(eout, c.want) {
			t.Errorf("swarm %v: exit %d: %s", c.args, code, eout)
		}
	}
}

// exit is how a command ended while a test waited for its screen.
type exit struct {
	code int
	out  string
}

// pane is the simulated terminal a panel runs on. It keeps what it shows after
// each draw, so that a test can read it while the panel keeps drawing.
type pane struct {
	tcell.SimulationScreen
	mu   sync.Mutex
	last string
}

func (p *pane) Show() {
	p.SimulationScreen.Show()
	p.drew()
}

func (p *pane) Sync() {
	p.SimulationScreen.Sync()
	p.drew()
}

// drew keeps what the pane shows. It runs on the goroutine that drew.
func (p *pane) drew() {
	w, h := p.SimulationScreen.Size()
	var lines []string
	for y := 0; y < h; y++ {
		var line strings.Builder
		for x := 0; x < w; x++ {
			str, _, width := p.SimulationScreen.Get(x, y)
			line.WriteString(str)
			x += width - 1
		}
		lines = append(lines, strings.TrimRight(line.String(), " "))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last = strings.Join(lines, "\n")
}

// shown is what the pane showed after its last draw.
func (p *pane) shown() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last
}

// swarm sidebar view shows the board until q closes it. It needs no member.
func TestSidebarViewRunsUntilQ(t *testing.T) {
	coord := initSwarm(t, "T1")
	sim := tcell.NewSimulationScreen("")
	term := &pane{SimulationScreen: sim}
	old := newScreen
	newScreen = func() (tui.Screen, error) { return term, nil }
	t.Cleanup(func() { newScreen = old })

	done := make(chan exit, 1)
	go func() {
		var out, eout strings.Builder
		code := run([]string{"--swarm", coord["SWARM_DIR"], "sidebar", "view", "--view", "graph"}, coord.get, &out, &eout)
		done <- exit{code, out.String() + eout.String()}
	}()
	awaitText(t, term.shown, done, "T1  ready")
	sim.InjectKey(tcell.KeyRune, 'q', tcell.ModNone)
	select {
	case got := <-done:
		if got.code != 0 {
			t.Fatalf("sidebar view exited %d: %s", got.code, got.out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("sidebar view did not exit on q")
	}
}

// awaitText fails the test unless the panel shows want, or exits first.
func awaitText(t *testing.T, shown func() string, done <-chan exit, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(shown(), want) {
		select {
		case got := <-done:
			t.Fatalf("sidebar view exited %d before showing %q: %s", got.code, want, got.out)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the panel did not show %q:\n%s", want, shown())
		}
		time.Sleep(5 * time.Millisecond)
	}
}
