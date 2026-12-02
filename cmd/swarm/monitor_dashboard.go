package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/uniseg"
	"golang.org/x/term"

	"rex-swarm/internal/board"
	"rex-swarm/internal/registry"
	"rex-swarm/internal/runtime"
	"rex-swarm/internal/sidebar/tui"
)

func monitorScreen(c *cli) (tcell.Screen, error) {
	out, ok := c.out.(*os.File)
	if !ok || c.json || c.getenv("TERM") == "dumb" || !term.IsTerminal(int(out.Fd())) {
		return nil, nil
	}
	return tcell.NewScreen()
}

func (c *cli) runMonitorPresentation(ctx context.Context, store *board.Store, cfg *registry.Config, openScreen func(*cli) (tcell.Screen, error), run func(context.Context, func(error))) error {
	f := newFeed(c.out, store, time.Local)
	screen, screenErr := openScreen(c)
	if screen != nil {
		screenErr = runMonitorDashboard(ctx, screen, f, cfg, run)
		if screenErr == nil {
			return nil
		}
	}
	if screenErr != nil {
		fmt.Fprintf(c.eout, "swarm monitor: %v\n", screenErr)
	}
	if err := f.start(); err != nil {
		return err
	}
	report := func(err error) {
		fmt.Fprintf(c.eout, "%s swarm monitor: %v\n", time.Now().Format("15:04:05"), err)
	}
	run(ctx, func(err error) {
		if err != nil {
			report(err)
		}
		if err := f.flush(); err != nil {
			report(err)
		}
	})
	return nil
}

// runMonitorDashboard uses the same scheduler as the text feed. The screen
// owns all board replay and drawing, and scheduler errors travel in its tick.
func runMonitorDashboard(parent context.Context, s tcell.Screen, f *feed, cfg *registry.Config, run func(context.Context, func(error))) error {
	if err := s.Init(); err != nil {
		return err
	}
	defer s.Fini()
	s.HideCursor()

	ctx, cancel := context.WithCancel(parent)
	events := make(chan tcell.Event)
	go s.ChannelEvents(events, ctx.Done())
	ticks := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx, func(err error) {
			select {
			case ticks <- err:
			case <-ctx.Done():
			}
		})
	}()
	defer func() {
		cancel()
		<-done
	}()

	d := monitorDashboard{feed: f, registry: cfg}
	d.refresh(nil)
	d.draw(s)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-done:
			return nil
		case err := <-ticks:
			if d.refresh(err) {
				d.draw(s)
			}
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			switch ev := ev.(type) {
			case *tcell.EventResize:
				d.draw(s)
				s.Sync()
			case *tcell.EventKey:
				if ev.Key() == tcell.KeyCtrlC || ev.Key() == tcell.KeyRune && ev.Rune() == 'q' {
					return nil
				}
				if d.key(ev) {
					d.draw(s)
				}
			}
		}
	}
}

type dashboardView int

const (
	dashboardOverview dashboardView = iota
	dashboardAttention
	dashboardMembers
	dashboardGraph
)

type monitorDashboard struct {
	feed     *feed
	registry *registry.Config
	activity []keyEvent
	latest   map[string]keyEvent
	err      error
	view     dashboardView
	offset   int
}

func (d *monitorDashboard) refresh(tickErr error) bool {
	f := d.feed
	previousID, previousErr := f.cur.ID, fmt.Sprint(d.err)
	keys, readErr := f.read(monitorNames(f.st))
	for _, key := range keys {
		switch key.kind {
		case "init", "task_create", "member_register":
			continue // Already shown in the current state.
		}
		if key.from == board.ActorCoordinator || f.st.Members[key.from] != nil {
			if d.latest == nil {
				d.latest = make(map[string]keyEvent)
			}
			d.latest[key.from] = key
		}
		if len(d.activity) == feedEvents {
			copy(d.activity, d.activity[1:])
			d.activity = d.activity[:len(d.activity)-1]
		}
		d.activity = append(d.activity, key)
	}
	d.err = errors.Join(tickErr, readErr)
	return f.cur.ID != previousID || fmt.Sprint(d.err) != previousErr
}

func (d *monitorDashboard) key(ev *tcell.EventKey) bool {
	switch {
	case ev.Key() == tcell.KeyRune && ev.Rune() == 'm':
		d.toggle(dashboardMembers)
	case ev.Key() == tcell.KeyRune && ev.Rune() == 'a':
		d.toggle(dashboardAttention)
	case ev.Key() == tcell.KeyRune && ev.Rune() == 'g':
		d.toggle(dashboardGraph)
	case ev.Key() == tcell.KeyEsc && d.view != dashboardOverview:
		d.view = dashboardOverview
	case d.view != dashboardOverview && ev.Key() == tcell.KeyUp:
		d.offset = max(0, d.offset-1)
	case d.view != dashboardOverview && ev.Key() == tcell.KeyDown:
		d.offset++
	default:
		return false
	}
	return true
}

func (d *monitorDashboard) toggle(view dashboardView) {
	if d.view == view {
		d.view = dashboardOverview
		return
	}
	d.view, d.offset = view, 0
}

var (
	dashboardText   = tcell.StyleDefault
	dashboardDim    = dashboardText.Dim(true)
	dashboardAccent = dashboardText.Foreground(tcell.ColorLightSkyBlue).Bold(true)
	dashboardGood   = dashboardText.Foreground(tcell.ColorLightGreen).Bold(true)
	dashboardWarn   = dashboardText.Foreground(tcell.ColorOrange).Bold(true)
	dashboardBad    = dashboardText.Foreground(tcell.ColorLightCoral).Bold(true)
)

type dashboardLine struct {
	prefix string
	text   string
	style  tcell.Style
}

func dashboardTaskStatus(t *board.Task) string {
	if t.State == board.ReviewPending && !inReview(t) {
		return "Review queue"
	}
	return stateLabels[t.State]
}

func dashboardTaskStyle(state string) tcell.Style {
	switch state {
	case board.Blocked, board.ChangesRequested:
		return dashboardWarn
	case board.Failed:
		return dashboardBad
	case board.Integrated:
		return dashboardGood
	case board.Pending, board.Ready, board.Cancelled:
		return dashboardDim
	default:
		return dashboardAccent
	}
}

func (d *monitorDashboard) draw(s tcell.Screen) {
	width, height := s.Size()
	s.Clear()
	defer s.Show()
	x := 1
	w := width - 2*x
	if w < 12 || height < 6 {
		return
	}

	st := d.feed.st
	names := monitorNames(st)
	overview := d.feed.overview(names)
	phase := "Awaiting initialization"
	title := "SWARM  /  MONITOR"
	goal := ""
	if st.Swarm != nil {
		phase = phaseLabel(st)
		goal = st.Swarm.Goal
		title += "   " + st.Swarm.ID
	}
	if st.Control.Stopped {
		phase = "Scheduling stopped"
	}
	if phaseWidth := uniseg.StringWidth(phase); w-phaseWidth >= 20 {
		putDashboard(s, x, 1, w-phaseWidth-2, title, dashboardAccent)
		putDashboard(s, x+w-phaseWidth, 1, phaseWidth, phase, dashboardAccent)
	} else {
		putDashboard(s, x, 1, w, title, dashboardAccent)
	}
	putDashboard(s, x, 2, w, goal, dashboardDim)
	y := 6
	available := height - y - 1
	wide := w >= 96 && available >= 12
	left := w*3/5 - 1
	right := w - left - 2
	taskWidth, actionWidth := w-4, w-4
	if wide && d.view == dashboardOverview {
		taskWidth, actionWidth = left-4, right-4
	}

	var tasks, recent []dashboardLine
	for _, t := range overview.tasks {
		status := dashboardTaskStatus(t)
		head := names.Task(t.ID) + "  " + status
		if room := taskWidth - uniseg.StringWidth(head+"  ·  "); room > 1 {
			if description := snippet(t.Spec.Scope, room); description != "" {
				head += "  ·  " + description
			}
		}
		tasks = append(tasks, dashboardLine{text: head, style: dashboardTaskStyle(t.State)})
		if detail := taskRest(st, t, names); detail != "" && detail != status {
			tasks = append(tasks, dashboardLine{text: "    " + detail, style: dashboardText})
		}
	}
	if len(tasks) == 0 {
		tasks = append(tasks, dashboardLine{text: "Waiting for tasks", style: dashboardDim})
	}

	attention, attentionStyle := d.attentionRows(overview, actionWidth)
	for i := len(d.activity) - 1; i >= 0; i-- {
		event := d.activity[i]
		description := dashboardEventText(event)
		if event.task != "" {
			description = monitorTaskName(event.task) + "  " + description
		}
		recent = append(recent, dashboardLine{text: event.clock + "  " + description, style: dashboardText})
	}
	if len(recent) == 0 {
		recent = append(recent, dashboardLine{text: "Waiting for activity", style: dashboardDim})
	}

	c := overview.counts
	blockedStyle := dashboardDim
	if c[board.Blocked] > 0 {
		blockedStyle = dashboardWarn
	}
	metrics := []dashboardLine{
		{text: fmt.Sprintf("Integrated %d/%d", c[board.Integrated], len(st.Tasks)), style: dashboardGood},
		{text: fmt.Sprintf("Work %d", c[board.Assigned]+c[board.Running]+c[board.ChangesRequested]), style: dashboardAccent},
		{text: fmt.Sprintf("Review %d", c[board.ReviewPending]+c[board.Reviewing]), style: dashboardText},
		{text: fmt.Sprintf("Blocked %d", c[board.Blocked]), style: blockedStyle},
	}
	for i, metric := range metrics {
		putDashboard(s, x+i*w/len(metrics), 4, w/len(metrics)-1, metric.text, metric.style)
	}

	membersWidth := w
	if wide && d.view == dashboardOverview {
		membersWidth = left
	}
	members := d.memberRows(overview.tasks, membersWidth-4, d.view == dashboardMembers)
	membersTitle := fmt.Sprintf("Members %d", len(tui.DisplayMembers(st)))
	help := "m  Members   g  Graph   a  Attention   q  Quit"
	switch {
	case d.view == dashboardAttention:
		dashboardBox(s, x, y, w, available, "Attention", attentionStyle, d.scrollRows(attention, available))
		help = "↑/↓  Scroll   Esc  Overview   q  Quit"
	case d.view == dashboardMembers:
		dashboardBox(s, x, y, w, available, membersTitle, dashboardAccent, members)
		help = "↑/↓  Scroll   Esc  Overview   q  Quit"
	case d.view == dashboardGraph:
		graph := monitorGraphRows(st, w-4)
		dashboardBox(s, x, y, w, available, "Task dependencies", dashboardAccent, d.scrollRows(graph, available))
		help = "↑/↓  Scroll   Esc  Overview   q  Quit"
	case wide:
		taskHeight := max(4, len(tasks)+2)
		memberHeight := max(4, len(members)+2)
		actionHeight := max(4, len(attention)+2)
		recentHeight := max(4, len(recent)+2)
		body := min(available, max(taskHeight+memberHeight+1, actionHeight+recentHeight+1))
		taskHeight = min(taskHeight, body-min(memberHeight, body/2)-1)
		actionHeight = min(actionHeight, body-min(recentHeight, body/2)-1)
		dashboardBox(s, x, y, left, taskHeight, "Tasks", dashboardAccent, tasks)
		dashboardBox(s, x, y+taskHeight+1, left, body-taskHeight-1, membersTitle, dashboardAccent, members)
		dashboardBox(s, x+left+2, y, right, actionHeight, "Attention", attentionStyle, attention)
		dashboardBox(s, x+left+2, y+actionHeight+1, right, body-actionHeight-1, "Recent activity", dashboardAccent, recent)
	case available >= 15:
		memberHeight := min(max(3, len(members)+2), min(8, available-12))
		space := available - memberHeight - 3
		actionHeight := min(max(3, len(attention)+2), max(3, space/3))
		recentHeight := min(max(3, len(recent)+2), max(3, (space-actionHeight)/2))
		taskHeight := space - actionHeight - recentHeight
		dashboardBox(s, x, y, w, taskHeight, "Tasks", dashboardAccent, tasks)
		y += taskHeight + 1
		dashboardBox(s, x, y, w, memberHeight, membersTitle, dashboardAccent, members)
		y += memberHeight + 1
		dashboardBox(s, x, y, w, actionHeight, "Attention", attentionStyle, attention)
		dashboardBox(s, x, y+actionHeight+1, w, recentHeight, "Recent activity", dashboardAccent, recent)
	case available >= 3:
		if attentionStyle == dashboardWarn {
			dashboardBox(s, x, y, w, available, "Attention", attentionStyle, attention)
		} else {
			dashboardBox(s, x, y, w, available, "Tasks", dashboardAccent, tasks)
		}
	}
	putDashboard(s, x, height-1, w, help, dashboardDim)
}

func (d *monitorDashboard) attentionRows(overview monitorOverview, width int) ([]dashboardLine, tcell.Style) {
	var rows []dashboardLine
	appendText := func(text, indent string, style tcell.Style) {
		for text = tui.Plain(text); text != ""; {
			line := fit(text, width-uniseg.StringWidth(indent))
			if line == "" {
				break
			}
			rows = append(rows, dashboardLine{text: indent + line, style: style})
			text = strings.TrimLeft(text[len(line):], " ")
		}
	}
	appendItem := func(item action, style tcell.Style) {
		appendText(item.about, "", style)
		for _, way := range item.ways {
			appendText(way.says, "  ", dashboardText)
			if way.runs != "" {
				lines := wrapCommand(way.runs, "  ", width)
				for _, line := range lines {
					rows = append(rows, dashboardLine{text: line, style: dashboardText})
				}
				if len(lines) == 0 {
					appendText("Widen the window to see the command", "  ", dashboardDim)
				}
			}
			appendText(strings.TrimPrefix(way.after, ", "), "  ", dashboardText)
		}
	}
	hasAlert := d.err != nil || len(overview.actions) > 0
	if st := d.feed.st; st.Swarm != nil {
		if commit := approved(st); commit != "" {
			appendItem(todo("Coordinator · Approved commit", way{runs: "swarm merge --commit " + commit}), dashboardAccent)
		}
	}
	if d.err != nil {
		appendText("Monitor: "+d.err.Error(), "", dashboardBad)
	}
	for _, item := range overview.actions {
		appendItem(item, dashboardWarn)
	}
	for _, task := range overview.tasks {
		if task.State == board.ReviewPending && !inReview(task) {
			appendText(monitorTaskName(task.ID)+" waiting for a verifier", "", dashboardAccent)
		}
	}

	switch {
	case hasAlert:
		return rows, dashboardWarn
	case len(rows) > 0:
		return rows, dashboardAccent
	default:
		return []dashboardLine{{text: "No action needed", style: dashboardDim}}, dashboardGood
	}
}

func (d *monitorDashboard) scrollRows(rows []dashboardLine, height int) []dashboardLine {
	d.offset = min(d.offset, max(0, len(rows)-max(1, height-2)))
	return rows[d.offset:]
}

func dashboardEventText(event keyEvent) string {
	switch event.kind {
	case "evidence":
		if text, ok := strings.CutPrefix(event.text, "Submitted evidence"); ok {
			return "Submitted result" + text
		}
	case "runtime_state":
		if member, state, ok := strings.Cut(event.text, " → "); ok {
			name, _ := dashboardMemberState(&board.Member{RuntimeState: state})
			return member + " · " + name
		}
	case "stall":
		switch {
		case strings.HasSuffix(event.text, ": waiting_coordinator"):
			return "Waiting for the coordinator"
		case strings.HasSuffix(event.text, ": all_waiting_user"):
			return "Waiting for user action"
		default:
			return strings.TrimSuffix(event.text, ": quiet")
		}
	}
	return event.text
}

func (d *monitorDashboard) memberRows(tasks []*board.Task, width int, details bool) []dashboardLine {
	st := d.feed.st
	members := tui.DisplayMembers(st)
	if len(members) == 0 {
		return []dashboardLine{{text: "No members", style: dashboardDim}}
	}
	assigned := make(map[string][]string)
	for _, task := range tasks {
		if id, _ := holder(st, task); id != "" {
			assigned[id] = append(assigned[id], monitorTaskName(task.ID))
		}
	}
	rank := func(m *board.Member) int {
		switch {
		case m.Role == board.RoleCoordinator:
			return 0
		case m.Stopped || m.RuntimeState == string(runtime.Exited):
			return 3
		case len(assigned[m.ID]) > 0 || m.Paused || m.RuntimeState != string(runtime.Idle):
			return 1
		default:
			return 2
		}
	}
	slices.SortStableFunc(members, func(a, b *board.Member) int { return cmp.Compare(rank(a), rank(b)) })
	start := 0
	if details {
		d.offset = min(d.offset, len(members)-1)
		start = d.offset
	}
	idWidth := max(12, min(width/3, 18))
	if details {
		idWidth = max(idWidth, min(width/2, 64))
	}
	var rows []dashboardLine
	for _, member := range members[start:] {
		state, style := dashboardMemberState(member)
		last, hasLast := d.latest[member.ID]
		task := "Task —"
		switch {
		case len(assigned[member.ID]) > 0:
			task = "Current " + strings.Join(assigned[member.ID], ",")
		case hasLast && last.task != "":
			task = "Last " + monitorTaskName(last.task)
		}
		if member.Paused && !member.Stopped && state != "Exited" {
			state += " · Paused"
			style = dashboardWarn
		}
		name := monitorMemberName(member.Role, member.ID)
		line := pad(clip(name, idWidth), idWidth) + "  " + pad(state, 14) + "  " + task
		if !details && member.Agent != "" {
			line += "  ·  " + member.Agent
			if hasLast && width >= 70 {
				line += "  ·  " + last.clock
			}
		}
		rows = append(rows, dashboardLine{text: line, style: style})
		if !details {
			continue
		}
		if member.Agent != "" {
			model := "  Agent " + member.Agent
			if d.registry != nil {
				if entry, ok := d.registry.AgentByID(member.Agent); ok && entry.Model != "" {
					model += "  ·  Model " + entry.Model
				}
			}
			rows = append(rows, dashboardLine{text: model, style: dashboardText})
		}
		if hasLast {
			rows = append(rows, dashboardLine{text: "  Last " + last.clock + "  " + dashboardEventText(last), style: dashboardDim})
		}
	}
	return rows
}

func dashboardMemberState(m *board.Member) (string, tcell.Style) {
	if m.RuntimeState == tui.LaunchPending {
		return tui.LaunchPending, dashboardWarn
	}
	if m.Stopped {
		return "Stopped", dashboardDim
	}
	switch m.RuntimeState {
	case string(runtime.Exited):
		return "Exited", dashboardDim
	case string(runtime.WaitingPermission):
		return "Permission", dashboardWarn
	case string(runtime.RateLimited):
		return "Rate limited", dashboardWarn
	case string(runtime.Busy):
		return "Working", dashboardAccent
	}
	switch m.RuntimeState {
	case "starting":
		return "Starting", dashboardAccent
	case string(runtime.Idle):
		return "Idle", dashboardGood
	default:
		return "Unknown state", dashboardWarn
	}
}

func dashboardBox(s tcell.Screen, x, y, w, h int, title string, accent tcell.Style, rows []dashboardLine) {
	if w < 8 || h < 3 {
		return
	}
	border := dashboardDim
	if accent == dashboardWarn {
		border = accent
	}
	rule := strings.Repeat("─", w-2)
	s.PutStrStyled(x, y, "╭"+rule+"╮", border)
	s.PutStrStyled(x, y+h-1, "╰"+rule+"╯", border)
	for i := 1; i < h-1; i++ {
		s.SetContent(x, y+i, '│', nil, border)
		s.SetContent(x+w-1, y+i, '│', nil, border)
	}
	putDashboard(s, x+2, y, w-4, " "+title+" ", accent)
	count := min(len(rows), h-2)
	for i, row := range rows[:count] {
		prefixWidth := uniseg.StringWidth(row.prefix)
		if prefixWidth != 0 {
			putDashboard(s, x+2, y+i+1, w-4, row.prefix, dashboardDim)
		}
		putDashboard(s, x+2+prefixWidth, y+i+1, w-4-prefixWidth, row.text, row.style)
	}
	if count < len(rows) {
		putDashboard(s, x+w-5, y+h-1, 3, " … ", border)
	}
}

func putDashboard(s tcell.Screen, x, y, width int, text string, style tcell.Style) {
	if width > 0 {
		s.PutStrStyled(x, y, clip(tui.Plain(text), width), style)
	}
}
