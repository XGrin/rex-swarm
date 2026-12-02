package acceptance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/uniseg"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
	rexrt "rex-swarm/internal/runtime/rex"
	"rex-swarm/internal/sidebar"
	"rex-swarm/internal/sidebar/tui"
)

// ---- The fake Rex with panes ----------------------------------------------

// fakePane is one block a split added to a window of the fake Rex.
type fakePane struct {
	ID      string   `json:"block_id"`
	Label   string   `json:"label"`
	Command []string `json:"command"`
}

type rexTab struct {
	ID      string     `json:"window_id"`
	Session string     `json:"session"`
	Label   string     `json:"label"`
	Block   string     `json:"block"`
	PID     int        `json:"pid"`
	Panes   []fakePane `json:"panes"`
}

type fakeRex struct {
	Sessions []map[string]string `json:"sessions"`
	Windows  []rexTab            `json:"windows"`
	Next     int                 `json:"next"`
}

// seedRex gives the fake Rex a session s1 with the windows, each holding one
// pane. A split adds its panes to them.
func seedRex(t *testing.T, e *swarmEnv, windows ...rexTab) {
	t.Helper()
	st := fakeRex{Sessions: []map[string]string{{"session_id": "s1", "label": "swarm-s1"}}, Next: len(windows) + 1}
	for i := range windows {
		windows[i].Session = "s1"
		st.Windows = append(st.Windows, windows[i])
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.rexState, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readRex(t *testing.T, e *swarmEnv) fakeRex {
	t.Helper()
	raw, err := os.ReadFile(e.rexState)
	if err != nil {
		t.Fatal(err)
	}
	var st fakeRex
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("fake Rex state %s: %v", raw, err)
	}
	return st
}

// window returns the window w of the fake Rex with the panes split into it.
func window(t *testing.T, e *swarmEnv, id string) rexTab {
	t.Helper()
	for _, w := range readRex(t, e).Windows {
		if w.ID == id {
			return w
		}
	}
	t.Fatalf("window %s is gone from the fake Rex", id)
	return rexTab{}
}

// wantRecords checks which panes the swarm directory records as opened.
func wantRecords(t *testing.T, e *swarmEnv, want ...string) {
	t.Helper()
	path := filepath.Join(e.dir, "sidebar-panes.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var rec struct {
		Panes []struct {
			Session string `json:"session"`
			Block   string `json:"block"`
		} `json:"panes"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("pane records %s: %v", raw, err)
	}
	var got []string
	for _, p := range rec.Panes {
		got = append(got, p.Session+" "+p.Block)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("pane records = %s, want %v", strings.TrimSpace(string(raw)), want)
	}
}

// TestA13_SidebarToggleFromTheCLI runs swarm sidebar through the real binary
// against the fake Rex: it opens the panel pane in the tab of the caller,
// closes it and opens it again. The pane is told the swarm directory by its
// real absolute path, however the caller spelled it. Calls that spell the
// directory differently share the records of the panes, so any of them closes
// the pane.
func TestA13_SidebarToggleFromTheCLI(t *testing.T) {
	e := newSwarm(t)
	e.createTask("T1")
	seedRex(t, e, rexTab{ID: "w1", Label: "worker@1", Block: "b1", PID: 5001})
	c := e.cli("coordinator")
	c.extra = map[string]string{"REX_BLOCK": "b1"}
	label := "Swarm Sidebar " + e.state().Swarm.ID
	wantCommand := strings.Join([]string{swarmBin, "--swarm", e.dir, "sidebar", "view"}, " ")

	// Open: from the repository, with the swarm named by a relative path.
	if out := c.must("--swarm", ".swarm/s1", "sidebar"); !strings.Contains(out, "sidebar opened") {
		t.Fatalf("opening: %q", out)
	}
	panes := window(t, e, "w1").Panes
	if len(panes) != 1 || panes[0].Label != label || strings.Join(panes[0].Command, " ") != wantCommand {
		t.Fatalf("the pane is %v, want one labeled %q running %s", panes, label, wantCommand)
	}
	wantRecords(t, e, "s1 "+panes[0].ID)

	// Close: --json says that a pane was open and is closed now.
	var res struct {
		OK   bool `json:"ok"`
		Open bool `json:"open"`
	}
	c.jsonOut(&res, "sidebar")
	if !res.OK || res.Open {
		t.Fatalf("closing: %+v", res)
	}
	if w := window(t, e, "w1"); w.Block != "b1" || len(w.Panes) != 0 {
		t.Fatalf("closing left %+v in the tab, want only its own pane b1", w)
	}
	wantRecords(t, e)

	// Open again: with the swarm reached through a symbolic link to its
	// directory. The pane still hears the directory by its real path.
	link := filepath.Join(e.tmp, "link-to-swarm")
	if err := os.Symlink(e.dir, link); err != nil {
		t.Fatal(err)
	}
	c.jsonOut(&res, "--swarm", link, "sidebar")
	if !res.OK || !res.Open {
		t.Fatalf("opening again: %+v", res)
	}
	panes = window(t, e, "w1").Panes
	if len(panes) != 1 || panes[0].ID == "b2" || panes[0].Label != label || strings.Join(panes[0].Command, " ") != wantCommand {
		t.Fatalf("opening again gave %v, want a new pane labeled %q running %s", panes, label, wantCommand)
	}
	wantRecords(t, e, "s1 "+panes[0].ID)

	// Close again: this call spells the swarm as at first and finds the record.
	if out := c.must("sidebar"); !strings.Contains(out, "sidebar closed") {
		t.Fatalf("closing again: %q", out)
	}
	wantRecords(t, e)
}

// A pane that looks like the sidebar but has no record was not opened by
// swarm sidebar: the toggle opens a pane beside it and later closes only its
// own.
func TestA13_SidebarLeavesAPaneItDidNotOpen(t *testing.T) {
	e := newSwarm(t)
	stray := fakePane{ID: "b7", Label: "Swarm Sidebar s1", Command: []string{"another", "program"}}
	seedRex(t, e, rexTab{ID: "w1", Label: "worker@1", Block: "b1", PID: 5001, Panes: []fakePane{stray}})
	c := e.cli("coordinator")
	c.extra = map[string]string{"REX_BLOCK": "b1"}

	c.must("sidebar")
	opened := window(t, e, "w1").Panes
	if len(opened) != 2 || opened[0].ID != "b7" || opened[1].ID == "b7" {
		t.Fatalf("the tab holds %v, want the stray pane and a new one beside it", opened)
	}
	wantRecords(t, e, "s1 "+opened[1].ID)

	if out := c.must("sidebar"); !strings.Contains(out, "sidebar closed") {
		t.Fatalf("closing: %q", out)
	}
	if left := window(t, e, "w1").Panes; len(left) != 1 || left[0].ID != "b7" {
		t.Fatalf("closing left %v, want the stray pane b7", left)
	}
	wantRecords(t, e)
}

// ---- The panel's views ----------------------------------------------------

// panel shows one view of the swarm's board in a simulated pane of w × h
// cells, as swarm sidebar view does. It returns the panel, so the test can
// press its keys and read the board again, and what the pane shows.
func panel(t *testing.T, e *swarmEnv, view tui.View, w, h int) (*tui.App, tcell.SimulationScreen, []string) {
	t.Helper()
	reader, err := sidebar.Open(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	sim := tcell.NewSimulationScreen("")
	if err := sim.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sim.Fini)
	sim.SetSize(w, h)
	sim.Sync()
	for sim.HasPendingEvent() {
		sim.PollEvent() // the resize Sync posted
	}
	a := tui.New(reader, time.Second, view)
	a.Poll()
	a.Draw(sim)
	return a, sim, shown(sim)
}

// shown returns what a simulated screen shows, one string per row.
func shown(sim tcell.SimulationScreen) []string {
	w, h := sim.Size()
	rows := make([]string, h)
	for y := 0; y < h; y++ {
		var row strings.Builder
		for x := 0; x < w; x++ {
			str, _, width := sim.Get(x, y)
			row.WriteString(str)
			x += width - 1
		}
		rows[y] = strings.TrimRight(row.String(), " ")
	}
	return rows
}

// listing is what a view shows in a pane of w × h cells.
func listing(t *testing.T, e *swarmEnv, view tui.View, w, h int) string {
	_, _, rows := panel(t, e, view, w, h)
	return strings.Join(rows, "\n")
}

// part is the lines a listing gives to id: from the line that starts with it
// up to the line before the next item of the list.
func part(listing, id string) string {
	var lines []string
	for _, row := range strings.Split(listing, "\n") {
		switch {
		case strings.HasPrefix(row, id+"  "):
			lines = append(lines, row)
		case len(lines) > 0 && strings.HasPrefix(row, "  "):
			lines = append(lines, row)
		case len(lines) > 0:
			return strings.Join(lines, "\n")
		}
	}
	return strings.Join(lines, "\n")
}

func wantText(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Fatalf("missing %q in\n%s", want, got)
	}
}

func wantGone(t *testing.T, got, gone string) {
	t.Helper()
	if strings.Contains(got, gone) {
		t.Fatalf("unexpected %q in\n%s", gone, got)
	}
}

// cliData is what the CLI reports about the board: swarm status --json for
// the state and swarm board for the events.
func cliData(t *testing.T, e *swarmEnv) (*board.State, []board.Event) {
	t.Helper()
	var st board.State
	e.cli("coordinator").jsonOut(&st, "status")
	var events []board.Event
	for _, line := range strings.Split(strings.TrimSpace(e.cli("coordinator").must("board")), "\n") {
		var ev board.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("swarm board line %q: %v", line, err)
		}
		events = append(events, ev)
	}
	return &st, events
}

func taskIDs(st *board.State) []string {
	ids := make([]string, 0, len(st.Tasks))
	for id := range st.Tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func lastWorker(t *board.Task) string {
	if len(t.Attempts) == 0 {
		return ""
	}
	return t.Attempts[len(t.Attempts)-1].Worker
}

// boardWithATeam writes a board through the CLI that has something to show in
// every view: three tasks with dependencies, one of them blocked, two members
// and a message with terminal control characters in it.
func boardWithATeam(t *testing.T) *swarmEnv {
	t.Helper()
	e := newSwarm(t)
	coord := e.cli("coordinator")
	e.createTask("T0")
	e.createTask("T1", "T0")
	e.createTask("T2", "T0", "T1")
	coord.must("assign", "--task", "T0", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	coord.must("member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	coord.must("member", "start", "--member", "v1", "--role", "verifier", "--agent", "droid")
	e.cli("w1").must("task", "start", "--task", "T0")
	e.cli("w1").must("post", "--body-file", writeFile(t, e.tmp, "note.md", "\x1b[31mFAIL\x1b[0m\tok\r\nsecond line"), "--task", "T0")
	coord.must("block", "--task", "T0", "--reason", "needs a decision on the parser")
	return e
}

// TestA13_SidebarViewsMatchTheCLI covers T3: the three views of the panel
// agree with what the CLI reports for the same board.
func TestA13_SidebarViewsMatchTheCLI(t *testing.T) {
	e := boardWithATeam(t)
	st, events := cliData(t, e)

	// Graph: every task with its state and who holds it, an edge from each
	// task to the tasks that depend on it, and why a task is not moving.
	graph := listing(t, e, tui.Graph, 80, 60)
	for _, id := range taskIDs(st) {
		task := st.Tasks[id]
		own := part(graph, id)
		want := id + "  " + task.State
		if lastWorker(task) != "" {
			want += "  " + lastWorker(task)
		}
		if !strings.HasPrefix(own, want) {
			t.Fatalf("task %s shows %q, want it to start with %q", id, own, want)
		}
		// An edge A ▶ B is listed under A, the task B depends on.
		for _, other := range taskIDs(st) {
			for _, dep := range st.Tasks[other].Spec.Deps() {
				if dep == id {
					wantText(t, own, "▶ "+other)
				}
			}
		}
		for _, dep := range task.Spec.Deps() {
			wantGone(t, own, "▶ "+dep)
		}
		var waits []string
		for _, dep := range task.Spec.Deps() {
			if st.Tasks[dep].State != board.Integrated {
				waits = append(waits, dep)
			}
		}
		switch {
		case task.Reason != "":
			wantText(t, own, "Reason: "+task.Reason)
		case len(waits) > 0:
			wantText(t, own, "Waiting for "+strings.Join(waits, ", ")+" to integrate")
		}
	}
	wantText(t, graph, "Graph · A ▶ B means B depends on A")

	// Members: every member with its role, runtime state and task.
	members := listing(t, e, tui.Members, 80, 60)
	ids := make([]string, 0, len(st.Members))
	for id := range st.Members {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		m := st.Members[id]
		wantText(t, members, id+"  "+m.Role+"  "+m.RuntimeState)
		for taskID, task := range st.Tasks {
			if lastWorker(task) == id && task.State != board.Integrated {
				wantText(t, members, taskID+" ("+task.State+")")
			}
		}
	}

	// Board: every event with its id, type and task.
	boardView := listing(t, e, tui.Board, 80, 200)
	for _, ev := range events {
		line := fmt.Sprintf("#%d %s", ev.ID, ev.Type)
		if ev.Task != "" {
			line += " " + ev.Task
		}
		wantText(t, boardView, line)
	}

	// What an agent wrote shows as one plain line.
	wantText(t, boardView, "FAIL ok")
	wantGone(t, boardView, "second line")
	for _, view := range []string{graph, members, boardView} {
		for _, row := range strings.Split(view, "\n") {
			if strings.ContainsAny(row, "\x1b\r\t") {
				t.Fatalf("the pane shows a control character: %q", row)
			}
		}
	}

	// A narrow pane keeps every line within its width and still says it all.
	for _, c := range []struct {
		view tui.View
		w    int
		want string
	}{
		{tui.Graph, 30, "T0  blocked  w1"},
		{tui.Graph, 30, "  └▶ T2"},
		{tui.Members, 30, "T0 (blocked)"},
		{tui.Board, 20, fmt.Sprintf("#%d block T0", eventsOf(events, "block")[0].ID)},
	} {
		narrow := listing(t, e, c.view, c.w, 80)
		for _, row := range strings.Split(narrow, "\n") {
			if got := uniseg.StringWidth(row); got > c.w {
				t.Fatalf("%s in a %d-cell pane shows a line of %d cells: %q", c.view, c.w, got, row)
			}
		}
		wantText(t, narrow, c.want)
	}
}

func eventsOf(events []board.Event, typ string) []board.Event {
	var out []board.Event
	for _, ev := range events {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

// The panel reads a board that changes under it, filters the Board by task,
// and writes nothing into the swarm directory.
func TestA13_SidebarPanelFollowsTheBoardAndWritesNothing(t *testing.T) {
	e := boardWithATeam(t)
	a, sim, rows := panel(t, e, tui.Board, 80, 60)
	_, events := cliData(t, e)
	last := events[len(events)-1]
	wantText(t, strings.Join(rows, "\n"), fmt.Sprintf("#%d %s", last.ID, last.Type))

	// An event committed while the panel is open appears on its next read.
	note := e.cli("w1").submit("post", "--body-file", writeFile(t, e.tmp, "later.md", "written while the panel is open"), "--to", "coordinator")
	a.Poll()
	a.Draw(sim)
	rows = shown(sim)
	wantText(t, strings.Join(rows, "\n"), fmt.Sprintf("#%d note", note.EventID))
	wantText(t, strings.Join(rows, "\n"), "written while the panel is open")

	// f filters the Board to one task, as swarm board --task does.
	a.Key(tcell.NewEventKey(tcell.KeyRune, 'f', tcell.ModNone))
	a.Draw(sim)
	rows = shown(sim)
	wantText(t, strings.Join(rows, "\n"), "Recent events · Task T0")
	shown := 0
	for _, row := range rows {
		id, ok := eventID(row)
		if !ok {
			continue
		}
		shown++
		if ev := eventWithID(events, id); ev.Task != "T0" {
			t.Fatalf("the Board filtered to T0 lists event %d, which belongs to %q", id, ev.Task)
		}
	}
	if shown == 0 {
		t.Fatal("the Board filtered to T0 lists no event")
	}

	// Reading the board again and drawing it changes nothing in the directory.
	before := tree(t, e.dir)
	for i := 0; i < 3; i++ {
		a.Poll()
		a.Draw(sim)
	}
	if after := tree(t, e.dir); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Fatalf("the panel changed the swarm directory:\n%s\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
}

// A board with nothing to list yet says so in each view, and the Board lists
// the events the CLI lists.
func TestA13_SidebarShowsAFreshBoard(t *testing.T) {
	e := newSwarm(t)
	st, events := cliData(t, e)
	if len(st.Tasks) != 0 || len(st.Members) != 0 || len(events) != 1 {
		t.Fatalf("the fresh board has %d tasks, %d members and %d events", len(st.Tasks), len(st.Members), len(events))
	}
	wantText(t, listing(t, e, tui.Graph, 40, 30), "No tasks")
	wantText(t, listing(t, e, tui.Members, 40, 30), "No members")
	board := listing(t, e, tui.Board, 40, 30)
	wantText(t, board, fmt.Sprintf("#%d %s", events[0].ID, events[0].Type))
	wantGone(t, board, "has no events")
}

// A board the panel cannot read is reported in the panel, which keeps what it
// read last and goes on once the board reads again.
func TestA13_SidebarPanelShowsAReadError(t *testing.T) {
	e := boardWithATeam(t)
	a, sim, _ := panel(t, e, tui.Graph, 80, 20)
	log := filepath.Join(e.dir, "board.jsonl")
	committed, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, append(committed, []byte("{\"v\":1,\"id\":1000,\"ts\":\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	a.Poll()
	a.Draw(sim)
	wantText(t, strings.Join(shown(sim), "\n"), "Board read failed: ")
	wantText(t, strings.Join(shown(sim), "\n"), "T0  blocked  w1")

	if err := os.WriteFile(log, committed, 0o600); err != nil {
		t.Fatal(err)
	}
	note := e.cli("w1").submit("post", "--body-file", writeFile(t, e.tmp, "after.md", "committed after the repair"), "--to", "coordinator")
	a.Poll()
	a.Draw(sim)
	a.Key(tcell.NewEventKey(tcell.KeyTab, 0, tcell.ModNone))
	a.Draw(sim)
	shownNow := strings.Join(shown(sim), "\n")
	wantGone(t, shownNow, "Board read failed")
	wantText(t, shownNow, fmt.Sprintf("#%d note", note.EventID))
	wantText(t, shownNow, "committed after the repair")
}

// eventID returns the id of the event whose head line is row, the time and
// the id the Board starts it with.
func eventID(row string) (int64, bool) {
	fields := strings.Fields(row)
	if len(fields) < 2 || !strings.HasPrefix(fields[1], "#") {
		return 0, false
	}
	id, err := strconv.ParseInt(fields[1][1:], 10, 64)
	return id, err == nil
}

func eventWithID(events []board.Event, id int64) board.Event {
	for _, ev := range events {
		if ev.ID == id {
			return ev
		}
	}
	return board.Event{}
}

// tree describes every file of dir by path, size, time and content.
func tree(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		rel, _ := filepath.Rel(dir, path)
		out = append(out, fmt.Sprintf("%s %d %s %s", rel, info.Size(), info.ModTime(), hex.EncodeToString(sum[:8])))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// ---- Against a real Rex server --------------------------------------------

// stayAgent is the program of the pane the sidebar opens beside: it reports
// itself idle, as a harness does, and stays until the session is killed.
const stayAgent = `osc() { printf '\033]7501;state=%s:app=fakeagent\033\\' "$1"; }
osc idle
while IFS= read -r line; do :; done
`

type rexLayout struct {
	Rect    [4]float64 `json:"rect"`
	BlockID string     `json:"block_id"`
	Split   *struct {
		Before rexLayout `json:"before"`
		After  rexLayout `json:"after"`
	} `json:"split"`
}

type rexBlock struct {
	BlockID string `json:"block_id"`
	Label   string `json:"label"`
}

type rexWindow struct {
	WindowID       string `json:"window_id"`
	FocusedBlockID string `json:"focused_block_id"`
	Layers         []struct {
		Kind   string     `json:"kind"`
		Layout rexLayout  `json:"layout"`
		Blocks []rexBlock `json:"blocks"`
	} `json:"layers"`
}

// rexView is what "rex session inspect --json" reports.
type rexView struct {
	SessionID      string      `json:"session_id"`
	ActiveWindowID string      `json:"active_window_id"`
	Windows        []rexWindow `json:"windows"`
}

// paneNamed returns the block of the view labeled label, or "".
func (v rexView) paneNamed(label string) string {
	for _, w := range v.Windows {
		for _, l := range w.Layers {
			for _, b := range l.Blocks {
				if b.Label == label {
					return b.BlockID
				}
			}
		}
	}
	return ""
}

// tab returns the window that shows block, with the place its layout gives it.
func (v rexView) tab(block string) (rexWindow, *rexLayout) {
	for _, w := range v.Windows {
		for _, l := range w.Layers {
			for _, b := range l.Blocks {
				if b.BlockID == block {
					return w, l.Layout.place(block)
				}
			}
		}
	}
	return rexWindow{}, nil
}

// place returns the node of the layout tree that holds block, or nil.
func (l rexLayout) place(block string) *rexLayout {
	if l.Split == nil {
		if l.BlockID == block {
			return &l
		}
		return nil
	}
	if node := l.Split.Before.place(block); node != nil {
		return node
	}
	return l.Split.After.place(block)
}

// TestA13_RealRexSidebar drives a real Rex server. Run it with
// SWARM_E2E=1 SWARM_REX_BIN=/path/to/rex go test ./tests/acceptance -run TestA13_RealRexSidebar
//
// It creates a temporary session and kills it at the end. In that session it
// opens the sidebar beside a pane, checks that the pane keeps its focus and
// its layout, reads a board that changes while the panel is up, checks that
// the panel writes nothing, and closes the sidebar again.
func TestA13_RealRexSidebar(t *testing.T) {
	if os.Getenv("SWARM_E2E") != "1" {
		t.Skip("set SWARM_E2E=1 to run against a Rex server; the fake Rex tests above cover the toggle")
	}
	rex := rexrt.New(os.Getenv("SWARM_REX_BIN"))
	e := newSwarm(t)
	e.createTask("T1")
	label := "Swarm Sidebar " + e.state().Swarm.ID
	dir := t.TempDir()
	script := writeFile(t, dir, "agent.sh", stayAgent)
	term, err := rex.Launch(context.Background(), runtime.LaunchSpec{
		Session: fmt.Sprintf("swarm-sidebar-e2e-%d", os.Getpid()), Name: "agent", Dir: dir,
		Command: []string{"env", "sh", script}, KeepOpen: true,
	})
	if term.Session != "" {
		t.Cleanup(func() { _ = exec.Command(rex.Bin, "kill", term.Session).Run() })
	}
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	origin := term.Block

	inspect := func() rexView {
		t.Helper()
		out, err := exec.Command(rex.Bin, "session", "inspect", term.Session, "--json").Output()
		if err != nil {
			t.Fatalf("rex session inspect: %v %s", err, out)
		}
		var v rexView
		if err := json.Unmarshal(out, &v); err != nil {
			t.Fatalf("rex session inspect %s: %v", out, err)
		}
		return v
	}
	until := func(what string, done func() bool) {
		t.Helper()
		for start := time.Now(); !done(); {
			if time.Since(start) > 10*time.Second {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}

	before, place := inspect().tab(origin)
	if place == nil || place.Rect[2] != 1 {
		t.Fatalf("the pane %s does not fill its tab: %+v", origin, before)
	}
	until("the origin pane to be focused", func() bool {
		w, _ := inspect().tab(origin)
		return w.FocusedBlockID == origin
	})

	c := e.realCLI("coordinator")
	c.extra = map[string]string{"REX_BLOCK": origin, "SWARM_REX_BIN": rex.Bin}
	if out := c.must("sidebar"); !strings.Contains(out, "sidebar opened") {
		t.Fatalf("opening: %q", out)
	}
	var paneID string
	until("the sidebar pane", func() bool {
		paneID = inspect().paneNamed(label)
		return paneID != ""
	})
	wantRecords(t, e, term.Session+" "+paneID)

	// The origin pane keeps the focus and the tab keeps its window; the
	// sidebar takes a quarter of the tab beside everything that was there.
	tab, originPlace := inspect().tab(origin)
	if tab.FocusedBlockID != origin || tab.WindowID != before.WindowID {
		t.Fatalf("opening the sidebar moved the focus: %+v", tab)
	}
	if originPlace == nil || originPlace.Rect[2] > 0.8 {
		t.Fatalf("the origin pane keeps the whole tab: %+v", originPlace)
	}

	// The panel reads the board while events are committed to it.
	capture := func() string {
		out, _ := exec.Command(rex.Bin, "capture", "-s", term.Session, "-b", paneID, "--trim").Output()
		return string(out)
	}
	until("the panel to show the board", func() bool {
		return strings.Contains(capture(), "Board")
	})
	for i := 0; i < 3; i++ {
		res := e.cli("w1").submit("post", "--body-file",
			writeFile(t, e.tmp, fmt.Sprintf("note-%d.md", i), fmt.Sprintf("note %d", i)), "--to", "coordinator")
		until(fmt.Sprintf("the panel to show event %d", res.EventID), func() bool {
			return strings.Contains(capture(), fmt.Sprintf("#%d note", res.EventID))
		})
	}
	wantGone(t, capture(), "Board read failed")

	// While the panel is up and the board quiet, nothing in the swarm
	// directory changes.
	time.Sleep(2 * time.Second)
	quiet := tree(t, e.dir)
	time.Sleep(3 * time.Second)
	if again := tree(t, e.dir); strings.Join(again, "\n") != strings.Join(quiet, "\n") {
		t.Fatalf("the panel wrote into the swarm directory:\n%s\n%s", strings.Join(quiet, "\n"), strings.Join(again, "\n"))
	}

	if out := c.must("sidebar"); !strings.Contains(out, "sidebar closed") {
		t.Fatalf("closing: %q", out)
	}
	closed, closedPlace := inspect().tab(origin)
	if inspect().paneNamed(label) != "" || closed.FocusedBlockID != origin || closedPlace.Rect[2] != 1 {
		t.Fatalf("closing the sidebar changed the tab: %+v %+v", closed, closedPlace)
	}
	wantRecords(t, e)
}
