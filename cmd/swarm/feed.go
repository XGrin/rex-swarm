package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/rivo/uniseg"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
	"rex-swarm/internal/sidebar/tui"
)

const (
	// feedEvents is how many key events the Monitor window lists at start and
	// per tick.
	feedEvents = 8
	// feedTextCells is the least cells worth saying of an event once its
	// transitions took the rest of the line.
	feedTextCells = 12
)

// feed renders the board for people watching the Monitor window. It keeps the
// board's state by folding the events it reads: each key event is one line
// with the transitions it caused, and whenever the summary of the board
// changes, the latest summary follows it (see progress). The window only
// grows, so it reads the same in a terminal and in a pipe.
type feed struct {
	w     io.Writer
	store *board.Store
	loc   *time.Location
	now   func() time.Time
	st    *board.State
	cur   board.Cursor
	// asked holds the first line of the body of each question, by question id.
	asked map[int64]string
	// last is the summary printed last, without its time. The next one is
	// printed only when it would say something else.
	last string
	// tornDown is set once the resources of the swarm were reclaimed.
	tornDown bool
}

// keyEvent is an event that gets a line in the window.
type keyEvent struct {
	id    int64
	line  string
	clock string
	from  string
	task  string
	kind  string
	text  string
}

func newFeed(w io.Writer, store *board.Store, loc *time.Location) *feed {
	return &feed{w: w, store: store, loc: loc, now: time.Now, st: board.NewState(), asked: map[int64]string{}}
}

// start prints the swarm, its summary and the most recent key events.
func (f *feed) start() error {
	events, err := f.read(tui.Names{})
	if err != nil {
		return err
	}
	var out strings.Builder
	if sw := f.st.Swarm; sw != nil {
		fmt.Fprintln(&out, clip(fmt.Sprintf("swarm %s  Goal %s", sw.ID, sw.Goal), feedWidth))
	}
	f.last = f.summary()
	f.writeSummary(&out)
	if len(events) > 0 {
		fmt.Fprintln(&out, "Recent key events")
		for _, event := range events[max(len(events)-feedEvents, 0):] {
			fmt.Fprintln(&out, event.line)
		}
	}
	fmt.Fprintln(&out, "—— Live · all events: swarm board --after N ——")
	_, err = io.WriteString(f.w, out.String())
	return err
}

// flush prints the key events committed since the last call, then the summary
// when it changed. A tick that brought neither prints nothing.
func (f *feed) flush() error {
	keys, err := f.read(tui.Names{})
	if err != nil {
		return err
	}
	body := f.summary()
	if len(keys) == 0 && body == f.last {
		return nil
	}
	var out strings.Builder
	for _, ev := range keys[:min(len(keys), feedEvents)] {
		fmt.Fprintln(&out, ev.line)
	}
	if rest := len(keys) - feedEvents; rest > 0 {
		fmt.Fprintf(&out, "… %d more key events; see swarm board --after %d\n", rest, keys[feedEvents-1].id)
	}
	if body != f.last {
		f.last = body
		f.writeSummary(&out)
	}
	_, err = io.WriteString(f.w, out.String())
	return err
}

func (f *feed) read(names tui.Names) ([]keyEvent, error) {
	events, cur, err := f.store.EventsSince(f.cur)
	if err != nil {
		return nil, err
	}
	f.cur = cur
	var keys []keyEvent
	for i := range events {
		if ev, ok := f.apply(&events[i], names); ok {
			keys = append(keys, ev)
		}
	}
	return keys, nil
}

func (f *feed) summary() string { return strings.Join(f.progress(), "\n") }

// writeSummary prints the summary block under the time it was taken.
func (f *feed) writeSummary(out *strings.Builder) {
	lines := f.progress()
	prefix := "── " + f.now().In(f.loc).Format("15:04:05") + "  "
	const suffix = " ──"
	fmt.Fprintln(out, prefix+clip(lines[0], feedWidth-uniseg.StringWidth(prefix+suffix))+suffix)
	for _, line := range lines[1:] {
		fmt.Fprintln(out, line)
	}
}

// apply folds ev into the feed's state and returns its line, or false for an
// event that only moves plumbing. The line says what the event did and which
// tasks it moved.
func (f *feed) apply(ev *board.Event, names tui.Names) (keyEvent, bool) {
	phase := f.st.Phase
	before := make(map[string]string, len(f.st.Tasks))
	for id, t := range f.st.Tasks {
		before[id] = t.State
	}
	// Committed events always apply; a failure here would also stop the
	// store from loading, so it is shown rather than handled.
	err := board.Apply(f.st, ev)
	f.tornDown = f.tornDown || ev.Type == "teardown"
	if ev.Type == "question" {
		f.asked[ev.ID] = clip(tui.Summarize(ev.Body), feedQuoteCells)
	}
	if err == nil && plumbing(ev) {
		return keyEvent{}, false
	}
	clock, description := f.clock(ev.TS), eventText(ev, f.st, names)
	line := fmt.Sprintf("%s #%-3d %-11s %-16s %-6s", clock, ev.ID, ev.From, ev.Type, ev.Task)
	suffix := f.moves(ev, before, phase)
	if err != nil {
		suffix += fmt.Sprintf(" (replay failed: %v)", err)
	}
	// The transitions come first when the line is long: a text that would be
	// cut to a few cells is left out.
	room := feedWidth - uniseg.StringWidth(line+suffix) - 1
	if room < uniseg.StringWidth(description) {
		// Drop column padding when a transition competes with the description.
		// This keeps the assignee or event reason visible in the same line.
		line = strings.TrimRight(fmt.Sprintf("%s #%d %s %s %s", clock, ev.ID, ev.From, ev.Type, ev.Task), " ")
		room = feedWidth - uniseg.StringWidth(line+suffix) - 1
	}
	if room >= feedTextCells {
		line += " " + clip(description, room)
	}
	line = strings.TrimRight(line, " ") + suffix
	return keyEvent{id: ev.ID, line: clip(line, feedWidth), clock: clock, from: ev.From, task: ev.Task, kind: ev.Type, text: description}, true
}

// plumbing reports whether ev only moves the Monitor's own plumbing or a
// member's ordinary course. Such events still build the state and stay in
// `swarm board`; they just do not take a line in the window.
func plumbing(ev *board.Event) bool {
	var d struct {
		Result string `json:"result"`
		State  string `json:"state"`
	}
	_ = json.Unmarshal(ev.Data, &d)
	switch ev.Type {
	case "delivery_create", "delivery_dispatch", "ack":
		return true
	case "delivery_send":
		return d.Result == board.DeliverySent
	case "runtime_state":
		return d.State == "starting" || d.State == string(runtime.Idle) || d.State == string(runtime.Busy)
	}
	return false
}

// eventText is what ev did, in a few words.
func eventText(ev *board.Event, s *board.State, names tui.Names) string {
	switch ev.Type {
	case "stop":
		return "Stopped scheduling"
	case "resume_scheduling":
		return "Resumed scheduling"
	case "teardown":
		return "Reclaimed resources"
	}
	return tui.DescribeWithNames(ev, s, names)
}

// moves names the tasks that changed state with ev and a change of phase.
// The event's own task comes first with its transition; tasks that moved the
// same way are named together. An event can move tasks other than its own: an
// answer resumes the asker's task, an integration sends downstream tasks on.
func (f *feed) moves(ev *board.Event, before map[string]string, phase string) string {
	var own []string
	moved := map[string][]string{}
	var order []string
	for _, t := range sortedTasks(f.st) {
		old, existed := before[t.ID]
		switch {
		case !existed:
			own = append(own, t.ID+" "+stateLabels[t.State])
		case old == t.State:
			continue
		case t.ID == ev.Task:
			own = append(own, fmt.Sprintf("%s %s→%s", t.ID, stateLabels[old], stateLabels[t.State]))
		default:
			turn := fmt.Sprintf("%s→%s", stateLabels[old], stateLabels[t.State])
			if len(moved[turn]) == 0 {
				order = append(order, turn)
			}
			moved[turn] = append(moved[turn], t.ID)
		}
	}
	parts := make([]string, 0, len(own)+len(order)+1)
	for _, o := range own {
		parts = append(parts, o)
	}
	for _, turn := range order {
		parts = append(parts, strings.Join(moved[turn], ",")+" "+turn)
	}
	if f.st.Phase != phase && phase != "" {
		parts = append(parts, fmt.Sprintf("Phase %s→%s", phaseLabels[phase], phaseLabels[f.st.Phase]))
	}
	if len(parts) == 0 {
		return ""
	}
	return " · " + strings.Join(parts, " · ")
}

func (f *feed) clock(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ts
	}
	return t.In(f.loc).Format("15:04:05")
}
