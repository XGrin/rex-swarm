package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/uniseg"

	"rex-swarm/internal/board"
	"rex-swarm/internal/sidebar"
)

// screen is a simulated pane that counts how often it was redrawn and keeps
// what it shows, so that a test can read it while Run keeps drawing.
type screen struct {
	tcell.SimulationScreen
	mu           sync.Mutex
	shows, syncs int
	finis        int
	last         string
}

func newScreen(t *testing.T, w, h int) *screen {
	t.Helper()
	s := openScreen()
	s.SetSize(w, h)
	s.SimulationScreen.Sync()
	for s.HasPendingEvent() {
		s.PollEvent() // the resize Sync posted
	}
	s.mu.Lock()
	s.shows, s.syncs = 0, 0
	s.mu.Unlock()
	return s
}

func openScreen() *screen {
	s := &screen{SimulationScreen: tcell.NewSimulationScreen("")}
	if err := s.Init(); err != nil {
		panic(err)
	}
	return s
}

func (s *screen) Show() {
	s.SimulationScreen.Show()
	s.painted(1, 0)
}

func (s *screen) Sync() {
	s.SimulationScreen.Sync()
	s.painted(0, 1)
}

// painted counts a draw and keeps what the screen shows after it. It runs on
// the goroutine that drew.
func (s *screen) painted(shows, syncs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shows, s.syncs = s.shows+shows, s.syncs+syncs
	s.last = strings.Join(text(s), "\n")
}

// shown is what the screen showed after its last draw.
func (s *screen) shown() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *screen) Fini() {
	s.mu.Lock()
	s.finis++
	s.mu.Unlock()
	s.SimulationScreen.Fini()
}

func (s *screen) drawn() (shows, syncs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shows, s.syncs
}

// paints is how often the screen was shown so far.
func (s *screen) paints() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shows
}

// text returns what the screen shows, one string per row.
func text(s tcell.SimulationScreen) []string {
	w, h := s.Size()
	out := make([]string, h)
	for y := 0; y < h; y++ {
		var b strings.Builder
		for x := 0; x < w; x++ {
			str, _, width := s.Get(x, y)
			b.WriteString(str)
			x += width - 1
		}
		out[y] = strings.TrimRight(b.String(), " ")
	}
	return out
}

// joined is what the screen shows, rows separated by line breaks.
func joined(s tcell.SimulationScreen) string { return strings.Join(text(s), "\n") }

// render lays rows out at width and returns their screen lines.
func render(rows []row, width int) []string {
	var out []string
	for _, r := range rows {
		wrap(r, width, func(l line) {
			line := strings.Repeat(" ", l.x)
			for _, c := range l.cells {
				line += c.text
			}
			out = append(out, line)
		})
	}
	return out
}

func lines(rows []row, width int) string { return strings.Join(render(rows, width), "\n") }

func key(k tcell.Key, r rune) *tcell.EventKey { return tcell.NewEventKey(k, r, tcell.ModNone) }

func runeKey(r rune) *tcell.EventKey { return key(tcell.KeyRune, r) }

// fixture is a swarm board that a test extends event by event.
type fixture struct {
	t     testing.TB
	store *board.Store
	dir   string
	n     int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	store, err := board.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, store: store, dir: dir}
	f.put(board.ActorCoordinator, "init", "", map[string]any{
		"swarm_id": "s1", "repo": "/repo", "goal": "g", "test_command": "go test ./...",
		"target_branch": "main", "base_commit": "base0",
		"limits": board.Limits{MaxRework: 3, MaxHandoffs: 2, MaxRestarts: 2},
	}, "")
	return f
}

// put appends one event and returns its id.
func (f *fixture) put(from, typ, task string, data any, body string) int64 {
	f.t.Helper()
	f.n++
	req := board.Request{RequestID: fmt.Sprintf("r%d", f.n), From: from, Type: typ, Task: task, Body: body}
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			f.t.Fatal(err)
		}
		req.Data = raw
	}
	res, err := f.store.Append(req)
	if err != nil {
		f.t.Fatalf("%s %s: %v", typ, task, err)
	}
	return res.EventID
}

func (f *fixture) task(id string, deps ...string) {
	if deps == nil {
		deps = []string{}
	}
	f.put(board.ActorCoordinator, "task_create", id, map[string]any{"spec": map[string]any{
		"scope": "internal/x", "forbidden": "none", "depends_on": deps,
		"done_definition": "go test ./... passes", "delivery": "evidence",
	}}, "")
}

func (f *fixture) register(member, role string) {
	f.put(board.ActorCoordinator, "member_register", "", map[string]any{
		"member": member, "role": role, "agent": "droid",
		"block_id": "b-" + member, "session_id": "s1", "pid": 42, "worktree": "/wt/" + member,
	}, "")
}

func (f *fixture) runtime(member, state string) {
	f.t.Helper()
	gen := f.state().Members[member].Generation
	f.put(board.ActorMonitor, "runtime_state", "", map[string]any{
		"member": member, "generation": gen, "state": state,
	}, "")
}

func (f *fixture) note(body string) int64 { return f.put("w1", "note", "", nil, body) }

func (f *fixture) state() *board.State {
	f.t.Helper()
	st, err := f.store.State()
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

// swarmBoard is the board the view tests read: w1 holds T0, which is blocked,
// and T1 and T2 wait for it.
func swarmBoard(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.task("T0")
	f.task("T1", "T0")
	f.task("T2", "T0", "T1")
	f.register("w1", board.RoleWorker)
	f.register("v1", board.RoleVerifier)
	f.runtime("w1", "idle")
	f.runtime("v1", "idle")
	f.put(board.ActorCoordinator, "assign", "T0", map[string]any{
		"worker": "w1", "agent": "droid", "base_commit": "base0",
	}, "")
	t0 := f.state().Tasks["T0"]
	f.put("w1", "task_start", "T0", map[string]any{
		"assignment_epoch": t0.Epoch, "spec_version": t0.SpecVersion,
	}, "")
	f.runtime("w1", "busy")
	f.put("w1", "note", "T0", nil, "the parser is in internal/x")
	f.put(board.ActorCoordinator, "block", "T0", map[string]any{"reason": "needs a decision on the parser"}, "")
	return f
}

// open reads the board through sidebar.Reader, the way the panel does.
func open(t *testing.T, f *fixture) *sidebar.Reader {
	t.Helper()
	src, err := sidebar.Open(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	return src
}

// loaded is the board of f as the panel copies it on its first read.
func loaded(t *testing.T, f *fixture) Model {
	t.Helper()
	st, events, err := open(t, f).Refresh()
	if err != nil {
		t.Fatal(err)
	}
	var m Model
	m.Load(st, events)
	return m
}

func wantLines(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func wantSome(t *testing.T, got string, there ...string) {
	t.Helper()
	for _, w := range there {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in\n%s", w, got)
		}
	}
}

func wantNone(t *testing.T, got string, gone ...string) {
	t.Helper()
	for _, w := range gone {
		if strings.Contains(got, w) {
			t.Fatalf("unexpected %q in\n%s", w, got)
		}
	}
}

func TestPlainKeepsOneSafeLine(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain", "hello 世界", "hello 世界"},
		{"ansi color and tab", "\x1b[31mFAIL\x1b[0m\tok", "FAIL ok"},
		{"osc title ended by bell", "a\x1b]0;title\ab", "ab"},
		{"osc title ended by st", "a\x1b]0;title\x1b\\b", "ab"},
		{"cursor move", "up\x1b[2Adown", "updown"},
		{"two characters", "\x1bQnext", "next"},
		{"crlf keeps the first line", "first line\r\nsecond", "first line"},
		{"cr keeps the first line", "first\rsecond", "first"},
		{"lf keeps the first line", "first\nsecond", "first"},
		{"bell, backspace and delete", "a\x07b\x08c\x7fd", "abcd"},
		{"c1 controls", "a\u009b31mb\u0085c", "a31mbc"},
		{"escape at the end", "trailing\x1b", "trailing"},
		{"invalid utf-8", "a\xffb", "a\uFFFDb"},
	}
	for _, c := range cases {
		if got := Plain(c.in); got != c.want {
			t.Errorf("Plain(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSummarizeCutsTheFirstLine(t *testing.T) {
	if got, want := Summarize("  one\ttwo  "), "one two"; got != want {
		t.Errorf("Summarize = %q, want %q", got, want)
	}
	if got := Summarize(strings.Repeat("字", 81)); utf8.RuneCountInString(got) != 81 || !strings.HasSuffix(got, "…") {
		t.Errorf("a long text is not cut to 80 characters and an ellipsis: %q", got)
	}
}

// A reader gets events in a batch with the board as it stands at its end, so
// a registration line counts back the registrations that follow it.
func TestDescribeBatchGivesEachRegistrationItsGeneration(t *testing.T) {
	f := newFixture(t)
	f.register("w1", board.RoleWorker)
	f.runtime("w1", "idle")
	f.register("w1", board.RoleWorker)
	st, events, _, err := f.store.StateSince(board.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(DescribeBatch(events, st)[1:], "|")
	want := "Registered w1 (worker, droid) generation 1|w1 → idle|Registered w1 (worker, droid) generation 2"
	if got != want {
		t.Fatalf("batch lines = %q, want %q", got, want)
	}
	if last := Describe(&events[3], st); last != "Registered w1 (worker, droid) generation 2" {
		t.Fatalf("the board after the last registration gives %q", last)
	}
}

func TestBoardListsTheRecentEvents(t *testing.T) {
	m := loaded(t, swarmBoard(t))
	if n := len(m.Events); n != 13 {
		t.Fatalf("the Board keeps %d events, want the 13 of the board", n)
	}
	shown := render(m.rows(Board, ""), 80)
	all := strings.Join(shown, "\n")
	wantSome(t, all,
		"#1 init", "coordinator · Goal: g · Target branch main",
		"#2 task_create T0", "#9 assign T0", "coordinator · Assigned to w1 (droid) @base0",
		"#10 task_start T0", "w1 · Started work",
		"#12 note T0", "w1 · Note: the parser is in internal/x",
		"#13 block T0", "coordinator · Blocked: needs a decision on the parser")

	// A head line starts with the time of the event, as the Monitor feed shows it.
	clock := regexp.MustCompile(`^\d\d:\d\d #9 assign T0$`)
	if !slices.ContainsFunc(shown, clock.MatchString) {
		t.Fatalf("no head line carries the time of event 9:\n%s", all)
	}

	// Filtering to a task keeps the events of that task, as swarm board --task does.
	filtered := lines(m.rows(Board, "T0"), 80)
	wantSome(t, filtered, "#2 task_create T0", "#9 assign T0", "#13 block T0")
	wantNone(t, filtered, "#1 init", "#3 task_create", "member_register", "runtime_state")
	wantLines(t, lines(m.rows(Board, "T9"), 80), "T9 has no events")
}

// The Board is bounded: of a longer history it keeps the latest events.
func TestBoardKeepsOnlyTheRecentEvents(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < Recent+50; i++ {
		f.note(fmt.Sprintf("note %d", i))
	}
	m := loaded(t, f)
	if len(m.Events) != Recent || m.Events[0].ID != 52 || m.Events[Recent-1].ID != int64(Recent+51) {
		t.Fatalf("the Board keeps %d events from #%d to #%d, want %d from #52", len(m.Events), m.Events[0].ID, m.Events[Recent-1].ID, Recent)
	}
	wantSome(t, lines(m.rows(Board, ""), 80), fmt.Sprintf("#%d note", Recent+51))
	wantNone(t, lines(m.rows(Board, ""), 80), "#51 note")
}

func TestGraphEdgesPointFromATaskToTheTasksThatDependOnIt(t *testing.T) {
	m := loaded(t, swarmBoard(t))
	wantLines(t, lines(m.rows(Graph, ""), 80),
		"T0  blocked  w1\n"+
			"  ├▶ T1\n"+
			"  └▶ T2\n"+
			"  Reason: needs a decision on the parser\n"+
			"T1  pending\n"+
			"  └▶ T2\n"+
			"  Waiting for T0 to integrate\n"+
			"T2  pending\n"+
			"  Waiting for T0, T1 to integrate")
}

// While a verifier holds a task, the Graph names the verifier and the worker
// behind it, and each of them lists the task as theirs.
func TestViewsNameTheVerifierOfATaskInReview(t *testing.T) {
	st := board.NewState()
	st.Tasks["T0"] = &board.Task{ID: "T0", State: board.Reviewing,
		Attempts: []*board.Attempt{{Worker: "w1"}}, Review: &board.Review{Verifier: "v1"}}
	for id, role := range map[string]string{"v1": board.RoleVerifier, "w1": board.RoleWorker} {
		st.Members[id] = &board.Member{ID: id, Role: role, Agent: "droid", RuntimeState: "idle"}
	}
	var m Model
	m.Load(st, nil)
	wantLines(t, lines(m.rows(Graph, ""), 80), "T0  reviewing  v1 (w1)")
	wantLines(t, lines(m.rows(Members, ""), 80),
		"v1  verifier  idle\n"+
			"  droid · T0 (reviewing)\n"+
			"w1  worker  idle\n"+
			"  droid · T0 (reviewing)")
}

// A task waits only for the dependencies that are not integrated or do not
// exist yet, and shows the worker of its last attempt once its review is over.
// A member's unacknowledged deliveries are those of its current generation.
func TestViewsOfDependenciesAwaitedLastWorkersAndOpenDeliveries(t *testing.T) {
	st := board.NewState()
	st.Swarm = &board.Swarm{ID: "s1"}
	deps, later := []string{"A", "D"}, []string{"Z"}
	st.Tasks["A"] = &board.Task{ID: "A", State: board.Integrated, Attempts: []*board.Attempt{{Worker: "w1"}}}
	st.Tasks["B"] = &board.Task{ID: "B", State: board.Pending, Spec: board.Spec{DependsOn: &deps}}
	st.Tasks["C"] = &board.Task{ID: "C", State: board.Verified, Attempts: []*board.Attempt{{Worker: "w1"}},
		Review: &board.Review{Verifier: "v1", State: board.ReviewDone}}
	st.Tasks["D"] = &board.Task{ID: "D", State: board.Pending}
	st.Tasks["E"] = &board.Task{ID: "E", State: board.Pending, Spec: board.Spec{DependsOn: &later}}
	st.Tasks["F"] = &board.Task{ID: "F", State: board.Running, ReworkCount: 1, Limits: board.Limits{MaxRework: 2},
		Attempts: []*board.Attempt{{Worker: "w1"}, {Worker: "w2"}}}
	for id, m := range map[string]*board.Member{
		"w1": {ID: "w1", Role: board.RoleWorker, Agent: "droid", RuntimeState: "idle", Generation: 2, Paused: true},
		"w2": {ID: "w2", Role: board.RoleWorker, Agent: "droid", RuntimeState: "busy"},
		"v1": {ID: "v1", Role: board.RoleVerifier, Agent: "droid", RuntimeState: "idle", Generation: 1, Stopped: true},
	} {
		st.Members[id] = m
	}
	for id, d := range map[int64]*board.Delivery{
		5: {ID: 5, Member: "w1", Generation: 2, State: board.DeliveryAcked},
		6: {ID: 6, Member: "w1", Generation: 2, State: board.DeliverySent},
		7: {ID: 7, Member: "w1", Generation: 1, State: board.DeliverySent},
		8: {ID: 8, Member: "v1", Generation: 1, State: board.DeliveryPending},
	} {
		st.Deliveries[id] = d
	}
	var m Model
	m.Load(st, nil)
	// The edge A ▶ B is listed under A, and under D too, as B depends on both.
	wantLines(t, lines(m.rows(Graph, ""), 80),
		"A  integrated  w1\n"+
			"  └▶ B\n"+
			"B  pending\n"+
			"  Waiting for D to integrate\n"+
			"C  verified  w1\n"+
			"D  pending\n"+
			"  └▶ B\n"+
			"E  pending\n"+
			"  Waiting for Z to integrate\n"+
			"F  running  w2  Rework 1/2")
	// A member has the task of its last attempt while that is under way.
	wantLines(t, lines(m.rows(Members, ""), 80),
		"v1  verifier  idle  stopped\n"+
			"  droid\n"+
			"  Unacknowledged deliveries: 1\n"+
			"w1  worker  idle  paused\n"+
			"  droid · C (verified)\n"+
			"  Unacknowledged deliveries: 1\n"+
			"w2  worker  busy\n"+
			"  droid · F (running)")
}

func TestMembersListRoleRuntimeStateAndTask(t *testing.T) {
	f := swarmBoard(t)
	f.put(board.ActorMonitor, "delivery_create", "", map[string]any{
		"member": "v1", "source_event_ids": []int64{13},
	}, "")
	wantLines(t, lines(loaded(t, f).rows(Members, ""), 80),
		"v1  verifier  idle\n"+
			"  droid\n"+
			"  Unacknowledged deliveries: 1\n"+
			"w1  worker  busy\n"+
			"  droid · T0 (blocked)")
}

func TestEmptyBoardHasAViewForEachList(t *testing.T) {
	m := loaded(t, newFixture(t))
	wantLines(t, lines(m.rows(Members, ""), 80), "No members")
	wantLines(t, lines(m.rows(Graph, ""), 80), "No tasks")
	wantLines(t, lines(m.rows(Board, "T0"), 80), "T0 has no events")
	wantSome(t, lines(m.rows(Board, ""), 80), "#1 init")
}

// The views change nothing in the board Refresh handed out, and keep no part
// of it: the model is the panel's own data.
func TestViewsLeaveTheBoardAsHandedOut(t *testing.T) {
	f := swarmBoard(t)
	st, events, err := open(t, f).Refresh()
	if err != nil {
		t.Fatal(err)
	}
	before := string(raw(t, st))
	var m Model
	m.Load(st, events)
	for v := Board; v <= Graph; v++ {
		render(m.rows(v, ""), 30)
	}
	if after := string(raw(t, st)); after != before {
		t.Fatalf("the views changed the board:\n%s\n%s", before, after)
	}
	st.Tasks["T0"], st.Members["w1"] = nil, nil
	wantSome(t, lines(m.rows(Graph, ""), 80), "T0  blocked  w1")
	wantSome(t, lines(m.rows(Members, ""), 80), "w1  worker  busy")
}

func raw(t *testing.T, st *board.State) []byte {
	t.Helper()
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Every line of every view fits a narrow pane, two-cell characters included,
// and what agents wrote shows as plain text.
// A character that takes no cell of its own, such as a zero-width space or a
// combining mark, stays with the character before it.
func TestEachKeepsZeroWidthCharactersWithTheCellBeforeThem(t *testing.T) {
	var got []cell
	each("e\u200bb\u0301\u0301c", styleBold, func(c cell) bool {
		got = append(got, c)
		return true
	})
	if len(got) != 3 {
		t.Fatalf("each passed %d cells, want 3: %+v", len(got), got)
	}
	for i, want := range []string{"e\u200b", "b\u0301\u0301", "c"} {
		if got[i].text != want || got[i].width != 1 || got[i].style != styleBold {
			t.Fatalf("cell %d = %+v, want %q in one cell", i, got[i], want)
		}
	}
}

// A row that wraps at a space does not begin its next line with it.
func TestAWrappedLineSkipsTheSpaceItBreaksAt(t *testing.T) {
	var r row
	r.indent = 2
	r.add("one two three", stylePlain)
	wantLines(t, lines([]row{r}, 5), "  one\n  two\n  thr\n  ee")
}

func TestNarrowPaneWrapsEveryLineWithinItsWidth(t *testing.T) {
	f := swarmBoard(t)
	f.put("w1", "note", "T0", nil,
		"解析器接口保持不变即可 \x1b[31mred\x1b[0m ok\r\nsecond line")
	m := loaded(t, f)
	for _, w := range []int{2, 7, 12, 13, 30} {
		for v := Board; v <= Graph; v++ {
			rows := m.rows(v, "")
			for i, line := range render(rows, w) {
				if got := uniseg.StringWidth(line); got > w {
					t.Errorf("%s in a %d-cell pane, line %d is %d cells wide:\n%q", v, w, i, got, line)
				}
			}
			if got := len(render(rows, w)) - sum(counts(rows, w)); got != 0 {
				t.Errorf("%s in a %d-cell pane drew %d lines more than it counted", v, w, got)
			}
		}
	}
	board := render(m.rows(Board, ""), 12)
	for _, line := range board {
		if strings.ContainsAny(line, "\x1b\r\n\t") {
			t.Errorf("the pane shows control characters: %q", line)
		}
	}
	// Two-cell characters fill a line up to its edge, then wrap whole.
	wantSome(t, lines(m.rows(Board, ""), 12), "red", "  解析器接口\n  保持不变即")
	wantNone(t, lines(m.rows(Board, ""), 12), "second line")
}

func sum(ns []int) int {
	n := 0
	for _, v := range ns {
		n += v
	}
	return n
}

// Everything an agent or a coordinator wrote reaches the screen as plain
// text: the lines of the events, and also the fields the views show as they
// are, such as a task's reason or a member's agent. Terminal control
// sequences are dropped, and only the first line is kept.
func TestEverythingTheViewsShowIsPlainText(t *testing.T) {
	st := board.NewState()
	st.LastEventID, st.Phase = 1, board.PhaseActive
	st.Swarm = &board.Swarm{ID: "s\x1b]0;title\x071", TargetBranch: "ma\x07in"}
	st.Tasks["T1"] = &board.Task{ID: "T1", State: board.Blocked, Reason: "\x1b[31mred\x1b[0m\twhy\r\nsecond line",
		Attempts: []*board.Attempt{{Worker: "w1"}}}
	st.Members["w1"] = &board.Member{ID: "w1", Role: board.RoleWorker, Agent: "dro\x1b[2Jid", RuntimeState: "idle"}
	init, err := json.Marshal(map[string]string{"goal": "ru\x1b[0m\nnext\tline", "target_branch": "ma\x07in"})
	if err != nil {
		t.Fatal(err)
	}
	var m Model
	m.Load(st, []board.Event{{ID: 1, TS: time.Now().Format(time.RFC3339), Type: "init", From: "coord\x1b[5minator", Data: init}})

	for v := Board; v <= Graph; v++ {
		for _, w := range []int{80, 12, 7} {
			for i, line := range render(m.rows(v, ""), w) {
				if strings.IndexFunc(line, unicode.IsControl) >= 0 {
					t.Errorf("%s in a %d-cell pane shows control characters, line %d: %q", v, w, i, line)
				}
			}
		}
	}
	boardLines := render(m.rows(Board, ""), 80)
	if len(boardLines) != 2 || !regexp.MustCompile(`^\d\d:\d\d #1 init$`).MatchString(boardLines[0]) {
		t.Fatalf("the Board shows %q", boardLines)
	}
	wantLines(t, boardLines[1], "  coordinator · Goal: ru")
	wantLines(t, lines(m.rows(Members, ""), 80), "w1  worker  idle\n  droid · T1 (blocked)")
	wantLines(t, lines(m.rows(Graph, ""), 80), "T1  blocked  w1\n  Reason: red why")

	// The header, too.
	s := newScreen(t, 60, 6)
	a := New(nil, time.Second, Board)
	a.model, a.width = m, 0
	a.Draw(s)
	wantSome(t, joined(s), "s1 · active · Event 1")
	wantNone(t, joined(s), "title")
}

func TestAppRedrawsOnlyAfterAChange(t *testing.T) {
	src := open(t, swarmBoard(t))
	s := newScreen(t, 40, 12)
	a := New(src, time.Second, Board)

	a.Draw(s)
	if shows, _ := s.drawn(); shows != 1 {
		t.Fatalf("the first draw drew %d times, want once", shows)
	}
	a.Poll()
	a.Draw(s)
	wantSome(t, joined(s), "Board  Members  Graph", "Recent events", "#13 block T0", "coordinator · Blocked: needs a decisio")

	// An idle board and a key that cannot move the view change nothing on screen.
	a.Poll()
	a.Draw(s)
	a.Key(key(tcell.KeyDown, 0))
	a.Draw(s)
	if shows, _ := s.drawn(); shows != 2 {
		t.Fatalf("an idle poll and a key without effect drew %d more times", shows-2)
	}

	a.Key(key(tcell.KeyTab, 0))
	a.Draw(s)
	members := joined(s)
	wantSome(t, members, "Members", "v1  verifier  idle", "w1  worker  busy", "  droid · T0 (blocked)")
	a.Key(runeKey('f')) // filters the Board only
	a.Draw(s)
	if got, _ := s.drawn(); got != 3 || joined(s) != members {
		t.Fatalf("f changed the Members view or drew it again")
	}
	a.Key(key(tcell.KeyTab, 0))
	a.Draw(s)
	wantSome(t, joined(s), "Graph · A ▶ B means B depends on A", "T0  blocked  w1", "  └▶ T2", "  Waiting for T0, T1 to integrate")

	// f moves the Board's filter through the tasks and back to every task.
	a.Key(key(tcell.KeyBacktab, 0))
	a.Key(key(tcell.KeyBacktab, 0))
	a.Key(runeKey('f'))
	a.Draw(s)
	wantSome(t, joined(s), "Recent events · Task T0", "#13 block T0")
	wantNone(t, joined(s), "#1 init", "member_register")

	// The filter belongs to the Board; the other views keep their titles.
	for _, c := range []struct {
		key  tcell.Key
		want string
	}{
		{tcell.KeyTab, "Members"},
		{tcell.KeyTab, "Graph · A ▶ B means B depends on A"},
		{tcell.KeyBacktab, "Members"},
		{tcell.KeyBacktab, "Recent events · Task T0"},
	} {
		a.Key(key(c.key, 0))
		a.Draw(s)
		wantLines(t, text(s)[1], c.want)
	}
	a.Key(runeKey('f'))
	a.Draw(s)
	wantSome(t, joined(s), "Recent events · Task T1", "#3 task_create T1")
	wantNone(t, joined(s), "#13 block T0")
	a.Key(runeKey('f'))
	a.Key(runeKey('f'))
	a.Draw(s)
	wantLines(t, text(s)[1], "Recent events")
}

func TestAppKeepsTheReadersPlaceAndFollowsTheEnd(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 60; i++ {
		f.note(fmt.Sprintf("note %d", i))
	}
	s := newScreen(t, 20, 8)
	a := New(open(t, f), time.Second, Board)
	a.Poll()
	a.Draw(s)
	a.Key(key(tcell.KeyHome, 0))
	a.Draw(s)
	wantSome(t, joined(s), "#1 init", "#2 note")
	body := strings.Join(text(s)[2:], "\n")
	draws, _ := s.drawn()
	a.Key(key(tcell.KeyUp, 0))
	a.Draw(s)
	if got, _ := s.drawn(); got != draws || strings.Join(text(s)[2:], "\n") != body {
		t.Fatalf("moving up from the first line moved the view or drew it again")
	}

	// Events that arrive while the reader is scrolled up leave the view alone.
	for i := 60; i < 90; i++ {
		f.note(fmt.Sprintf("note %d", i))
	}
	a.Poll()
	a.Draw(s)
	if got := strings.Join(text(s)[2:], "\n"); got != body {
		t.Fatalf("new events moved a view that was scrolled up:\n%s\nwant\n%s", got, body)
	}

	a.Key(key(tcell.KeyEnd, 0))
	a.Draw(s)
	wantSome(t, joined(s), "#91 note")
	f.note("the latest")
	a.Poll()
	a.Draw(s)
	wantSome(t, joined(s), "#92 note", "Note: the lat")

	// Once the Board is full, the rows it drops take the view with it: a reader
	// that was scrolled up keeps its first row in view while that row stays,
	// and shows the oldest row once it is gone.
	a.Key(key(tcell.KeyHome, 0))
	a.scrollTo(a.starts[10]) // the head of event 6
	a.Draw(s)
	first := text(s)[2]
	for i := 92; i < Recent+3; i++ {
		f.note(fmt.Sprintf("note %d", i))
	}
	a.Poll()
	a.Draw(s)
	if got := text(s)[2]; got != first || !strings.HasSuffix(first, "#6 note") {
		t.Fatalf("the first row in view moved from %q to %q", first, got)
	}
	for i := Recent + 3; i < Recent+6; i++ {
		f.note(fmt.Sprintf("note %d", i))
	}
	a.Poll()
	a.Draw(s)
	if got := text(s)[2]; !strings.HasSuffix(got, "#7 note") {
		t.Fatalf("the oldest row is not in view once the first one is gone: %q", got)
	}

	// A narrower pane wraps the same rows into more lines and is repainted whole.
	s.SetSize(10, 8)
	s.SimulationScreen.Sync()
	a.Resized()
	a.Draw(s)
	if _, syncs := s.drawn(); syncs != 1 {
		t.Fatalf("a resize repainted the whole screen %d times, want once", syncs)
	}
	a.Key(key(tcell.KeyTab, 0))
	a.Draw(s)
	if _, syncs := s.drawn(); syncs != 1 {
		t.Fatalf("a draw after the resize repainted the whole screen again (%d syncs)", syncs)
	}
	for i, line := range text(s) {
		if w := uniseg.StringWidth(line); w > 10 {
			t.Fatalf("line %d is %d cells wide in a 10-cell pane: %q", i, w, line)
		}
	}
}

// q, Esc and Ctrl+C close the panel, and no other key does.
func TestKeysCloseThePanel(t *testing.T) {
	a := New(nil, time.Second, Board)
	for _, k := range []*tcell.EventKey{
		key(tcell.KeyEsc, 0), key(tcell.KeyCtrlC, 0), runeKey('q'),
		key(tcell.KeyRune, 0), runeKey('Q'), runeKey('x'), key(tcell.KeyEnter, 0), key(tcell.KeyBackspace, 0),
	} {
		if got := a.Key(k); got != (k.Key() == tcell.KeyEsc || k.Key() == tcell.KeyCtrlC || k.Rune() == 'q') {
			t.Fatalf("key %v closes the panel: %v", k.Key(), got)
		}
	}
}

// The arrow keys scroll the view by a line, PgUp and PgDn by a page, Home and
// End to its first and last line. A key that moves nothing draws nothing.
func TestScrollingKeysMoveTheView(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 60; i++ {
		f.note(fmt.Sprintf("note %d", i))
	}
	s := newScreen(t, 20, 8)
	a := New(open(t, f), time.Second, Board)
	a.Poll()
	a.Draw(s)
	end, page := a.maxTop(), a.body
	for _, c := range []struct {
		key tcell.Key
		top int
	}{
		{tcell.KeyHome, 0}, {tcell.KeyHome, 0},
		{tcell.KeyDown, 1}, {tcell.KeyPgDn, 1 + page}, {tcell.KeyPgUp, 1}, {tcell.KeyUp, 0}, {tcell.KeyUp, 0},
		{tcell.KeyPgUp, 0}, {tcell.KeyEnd, end}, {tcell.KeyEnd, end}, {tcell.KeyPgDn, end}, {tcell.KeyDown, end},
		{tcell.KeyPgUp, end - page}, {tcell.KeyPgDn, end},
	} {
		before, paints := a.top, s.paints()
		a.Key(key(c.key, 0))
		if a.top != c.top {
			t.Fatalf("%v from line %d moved the view to line %d, want %d", c.key, before, a.top, c.top)
		}
		a.Draw(s)
		if got := s.paints(); (got != paints) != (a.top != before) {
			t.Fatalf("%v: the panel was drawn %d times, moved %v", c.key, got-paints, a.top != before)
		}
	}
}

// The Board is a log and opens at its end. Members and Graph open at their
// first row, wherever the reader scrolled to before.
func TestMembersAndGraphOpenAtTheirFirstRow(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 20; i++ {
		f.task(fmt.Sprintf("T%02d", i))
	}
	f.register("w1", board.RoleWorker)
	f.register("v1", board.RoleVerifier)
	f.runtime("w1", "idle")
	f.runtime("v1", "idle")
	s := newScreen(t, 40, 6)
	a := New(open(t, f), time.Second, Board)
	a.Poll()
	a.Draw(s)
	a.Key(key(tcell.KeyHome, 0))
	a.Key(key(tcell.KeyDown, 0)) // the Board is scrolled up a little
	a.Draw(s)
	a.Key(key(tcell.KeyTab, 0))
	a.Draw(s)
	wantLines(t, strings.Join(text(s)[2:5], "\n"), "v1  verifier  idle\n  droid\nw1  worker  idle")
	a.Key(key(tcell.KeyTab, 0))
	a.Draw(s)
	wantLines(t, strings.Join(text(s)[2:5], "\n"), "T00  ready\nT01  ready\nT02  ready")
}

// The body ends where the footer begins: each row is counted at the width it
// is drawn at, and the line after the last one of the body leaves the footer
// as it is.
func TestTheBodyEndsWhereTheFooterBegins(t *testing.T) {
	f := newFixture(t)
	f.note(strings.Repeat("x", 48)) // its line is one cell too long for the pane
	for i := 0; i < 3; i++ {
		f.note(strings.Repeat("字", 80)) // three lines in the pane
	}
	s := newScreen(t, 60, 6)
	a := New(open(t, f), time.Second, Board)
	a.Poll()
	a.Draw(s)

	// The line that does not fit under the first note takes the next one.
	a.scrollTo(a.starts[2]) // the head of the first note
	a.Draw(s)
	rows := text(s)
	if !regexp.MustCompile(`^\d\d:\d\d #2 note$`).MatchString(rows[2]) {
		t.Fatalf("the body starts with %q", rows[2])
	}
	wantLines(t, strings.Join(rows[3:5], "\n"), "  w1 · Note: "+strings.Repeat("x", 47)+"\n  x")

	// The lines after the second note's first two stay off the footer.
	a.scrollTo(a.starts[4]) // the head of the second note
	a.Draw(s)
	rows = text(s)
	if !regexp.MustCompile(`^\d\d:\d\d #3 note$`).MatchString(rows[2]) {
		t.Fatalf("the body starts with %q", rows[2])
	}
	detail := render([]row{a.rows[5]}, 60)
	if len(detail) < 3 {
		t.Fatalf("the second note takes %d lines, want three or more", len(detail))
	}
	wantLines(t, rows[3], detail[0])
	wantLines(t, rows[4], detail[1])
	wantLines(t, rows[5], "q Quit · Tab Change view · f Filter task · ↑↓ Scroll")
}

// The line about the swarm in the header gives way when the pane is too narrow
// for it beside the view tabs, and the footer names the keys of each view.
func TestHeaderAndFooterFitThePane(t *testing.T) {
	a := New(open(t, swarmBoard(t)), time.Second, Board)
	a.Poll()
	s := newScreen(t, 20, 8)
	a.Draw(s)
	wantLines(t, text(s)[0], "  Board  Members  Gr")
	wantLines(t, text(s)[7], "q Quit · Tab Change")

	s = newScreen(t, 60, 8)
	a.Resized()
	a.Draw(s)
	wantLines(t, text(s)[0], "  Board  Members  Graph"+strings.Repeat(" ", 15)+"s1 · active · Event 13")
	for i, hint := range [...]string{
		"q Quit · Tab Change view · f Filter task · ↑↓ Scroll",
		"q Quit · Tab Change view · ↑↓ Scroll",
		"q Quit · Tab Change view · ↑↓ Scroll",
	} {
		a.show(View(i))
		a.Draw(s)
		rows := text(s)
		wantLines(t, rows[len(rows)-1], hint)
	}
}

// damage appends a torn event to the board log; repair puts the log back.
func damage(t *testing.T, f *fixture) func() {
	t.Helper()
	log := filepath.Join(f.dir, "board.jsonl")
	committed, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, append(committed, []byte("{\"v\":1,\"id\":1000,\"ts\":\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.WriteFile(log, committed, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A read that fails is shown and the panel keeps the board it read last. The
// error goes once a read succeeds, and the events of the meantime arrive.
func TestAppShowsAReadError(t *testing.T) {
	f := swarmBoard(t)
	s := newScreen(t, 60, 12)
	a := New(open(t, f), time.Second, Graph)
	a.Poll()
	a.Draw(s)
	wantSome(t, joined(s), "s1 · active · Event 13")
	wantNone(t, joined(s), "Board read failed")

	repair := damage(t, f)
	a.Poll()
	a.Draw(s)
	// The error takes a row of its own; the board stays where it was.
	wantSome(t, joined(s), "Board read failed: ", "T0  blocked  w1", "  ├▶ T1", "  Waiting for T0 to integrate")
	shows, _ := s.drawn()
	a.Poll()
	a.Draw(s)
	if got, _ := s.drawn(); got != shows {
		t.Fatalf("the same failed read drew the panel again")
	}
	if !a.Key(runeKey('q')) || a.err == nil {
		t.Fatalf("closing the panel on an unreadable board reported %v", a.err)
	}

	repair()
	f.note("committed after the repair")
	a.Poll()
	a.Draw(s)
	wantNone(t, joined(s), "Board read failed")
	if a.err != nil {
		t.Fatalf("the error stays after a good read: %v", a.err)
	}
	a.Key(key(tcell.KeyTab, 0))
	a.Draw(s)
	wantSome(t, joined(s), "#14 note", "Note: committed after the repair")
}

func TestRunReadsTheBoardUntilQ(t *testing.T) {
	f := newFixture(t)
	s := openScreen()
	a := New(open(t, f), 20*time.Millisecond, Board)
	done := make(chan error, 1)
	go func() { done <- a.Run(s) }()
	t.Cleanup(func() {
		// A failed assertion must not leave the panel running.
		s.InjectKey(tcell.KeyRune, 'q', tcell.ModNone)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Run did not exit on q")
		}
		if _, _, finis := s.counts(); finis != 1 {
			t.Errorf("the screen was finalized %d times, want once", finis)
		}
	})
	await(t, s, "#1 init")
	// The ticker wakes the panel: an event committed while it runs appears by itself.
	f.note("written while the panel runs")
	await(t, s, "written while the panel runs")
	s.InjectKey(tcell.KeyTab, 0, tcell.ModNone)
	await(t, s, "No members")
	s.InjectKey(tcell.KeyRune, 'q', tcell.ModNone)
}

func (s *screen) counts() (int, int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shows, s.syncs, s.finis
}

// await fails the test unless the screen shows want within a while.
func await(t *testing.T, s *screen, want string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(s.shown(), want); {
		if time.Now().After(deadline) {
			t.Fatalf("the panel did not show %q:\n%s", want, s.shown())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A panel closed on a board it could not read reports the failed read.
func TestRunReportsTheFailedReadOnExit(t *testing.T) {
	f := swarmBoard(t)
	damage(t, f)
	s := openScreen()
	go func() {
		for start, shows := time.Now(), 0; shows == 0 && time.Since(start) < 10*time.Second; {
			time.Sleep(5 * time.Millisecond)
			shows, _, _ = s.counts()
		}
		s.InjectKey(tcell.KeyRune, 'q', tcell.ModNone)
	}()
	err := New(open(t, f), time.Hour, Board).Run(s)
	if err == nil || !strings.Contains(err.Error(), "sidebar: refresh") {
		t.Fatalf("Run on an unreadable board = %v, want the failed read", err)
	}
	if _, _, finis := s.counts(); finis != 1 {
		t.Fatalf("the screen was finalized %d times, want once", finis)
	}
}

func TestParseView(t *testing.T) {
	for name, want := range map[string]View{"board": Board, "Members": Members, "GRAPH": Graph} {
		if v, err := ParseView(name); err != nil || v != want {
			t.Errorf("ParseView(%q) = %v, %v, want %v", name, v, err, want)
		}
	}
	for _, name := range []string{"table", "G", "", " Boards"} {
		if _, err := ParseView(name); err == nil {
			t.Fatalf("ParseView took %q as a view", name)
		}
	}
}
