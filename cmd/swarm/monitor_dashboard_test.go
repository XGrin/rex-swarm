package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/uniseg"

	"rex-swarm/internal/board"
	"rex-swarm/internal/registry"
	"rex-swarm/internal/runtime"
)

func TestMonitorDashboardLayout(t *testing.T) {
	screen := tcell.NewSimulationScreen("")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	defer screen.Fini()

	st := board.NewState()
	st.Swarm = &board.Swarm{ID: "demo", Goal: "验证 Monitor"}
	st.Phase = board.PhaseActive
	st.Tasks["T1"] = &board.Task{ID: "T1", State: board.ReviewPending, Spec: board.Spec{Scope: "写一行问候语"}}
	d := monitorDashboard{feed: &feed{st: st}, activity: []keyEvent{
		{kind: "evidence", task: "T1", clock: "18:36:22", text: "Submitted evidence @1234567"},
		{kind: "stall", clock: "18:37:43", text: "Stall notice for coordinator: waiting_coordinator"},
	}}

	for _, width := range []int{80, 120} {
		screen.SetSize(width, 24)
		d.draw(screen)
		screen.Sync()
		display := dashboardScreenText(screen)
		for _, want := range []string{"Tasks", "Members 0", "Attention", "Recent activity", "Task@1 waiting for a verifier", "Submitted result @1234567"} {
			if !strings.Contains(display, want) {
				t.Fatalf("width %d lacks %q\n%s", width, want, display)
			}
		}
		if strings.Count(display, "写一行问候语") != 1 || strings.Contains(display, "waiting_coordinator") {
			t.Fatalf("width %d repeats a task or exposes an internal reason\n%s", width, display)
		}
		top := strings.Split(display, "\n")[6]
		if strings.Contains(top, "Attention") != (width == 120) {
			t.Fatalf("width %d displays the attention box on the wrong row\n%s", width, display)
		}
	}

	st.Phase = board.PhaseAwaitingApproval
	st.Swarm.Gate = &board.Gate{Commit: "0123456789abcdef"}
	d.view = dashboardAttention
	d.draw(screen)
	details := dashboardScreenText(screen)
	if strings.Contains(details, "Recent activity") || !strings.Contains(details, "swarm approve --commit 0123456789ab") {
		t.Fatalf("attention details did not reserve the view for the approval\n%s", details)
	}
}

func TestMonitorDashboardMembers(t *testing.T) {
	screen := tcell.NewSimulationScreen("")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	defer screen.Fini()
	screen.SetSize(80, 24)

	st := board.NewState()
	st.Swarm = &board.Swarm{ID: "team"}
	st.Phase = board.PhaseActive
	st.Members["coordinator"] = &board.Member{ID: "coordinator", Role: board.RoleCoordinator, Agent: "codex-sol", RuntimeState: string(runtime.Idle)}
	st.Members["w1"] = &board.Member{ID: "w1", Role: board.RoleWorker, Agent: "droid-flash", RuntimeState: string(runtime.Busy)}
	st.Members["v1"] = &board.Member{ID: "v1", Role: board.RoleVerifier, Agent: "agy", RuntimeState: string(runtime.WaitingPermission)}
	st.Members["w2"] = &board.Member{ID: "w2", Role: board.RoleWorker, Agent: "droid-flash", RuntimeState: string(runtime.Exited)}
	st.Tasks["T1"] = &board.Task{ID: "T1", State: board.Running, Attempts: []*board.Attempt{{Worker: "w1"}}}
	st.Tasks["T2"] = &board.Task{ID: "T2", State: board.Reviewing, Review: &board.Review{Verifier: "v1"}}
	d := monitorDashboard{
		feed:     &feed{st: st},
		registry: &registry.Config{Agents: []registry.Agent{{ID: "agy", Model: "gemini-4-hydrogen"}}},
		latest:   map[string]keyEvent{"w1": {clock: "11:45:00", kind: "evidence", text: "Submitted evidence @abc1234"}},
	}
	d.draw(screen)
	screen.Sync()
	display := dashboardScreenText(screen)
	for _, want := range []string{"Members 4", "coordinator Idle", "worker@1 Working Current Task@1", "verifier@1 Permission Current Task@2"} {
		if !strings.Contains(strings.Join(strings.Fields(display), " "), want) {
			t.Fatalf("overview lacks %q\n%s", want, display)
		}
	}

	d.key(tcell.NewEventKey(tcell.KeyRune, 'm', tcell.ModNone))
	d.key(tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone))
	d.draw(screen)
	screen.Sync()
	details := dashboardScreenText(screen)
	for _, want := range []string{"Model gemini-4-hydrogen", "Last 11:45:00 Submitted result @abc1234", "worker@2 Exited"} {
		if !strings.Contains(strings.Join(strings.Fields(details), " "), want) {
			t.Fatalf("member details lack %q\n%s", want, details)
		}
	}
	if strings.Contains(details, "coordinator") {
		t.Fatalf("scroll did not advance past the coordinator\n%s", details)
	}
	d.key(tcell.NewEventKey(tcell.KeyEsc, 0, tcell.ModNone))
	if d.view != dashboardOverview {
		t.Fatal("escape did not restore the overview")
	}
}

func TestMonitorDashboardWidePanelsUseAvailableSpace(t *testing.T) {
	screen := tcell.NewSimulationScreen("")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	defer screen.Fini()

	st := board.NewState()
	st.Swarm = &board.Swarm{ID: "wide"}
	st.Phase = board.PhaseActive
	for i := 1; i <= 18; i++ {
		id := fmt.Sprintf("T%02d", i)
		st.Tasks[id] = &board.Task{ID: id, State: board.Ready}
	}
	member := strings.Repeat("v", 64)
	st.Members[member] = &board.Member{ID: member, Role: board.RoleVerifier, RuntimeState: string(runtime.WaitingPermission)}
	st.Tasks["T01"].State = board.Reviewing
	st.Tasks["T01"].Review = &board.Review{Verifier: member}
	scope := strings.Repeat("a", 40) + " 补充描述"
	st.Tasks["T01"].Spec.Scope = scope

	d := monitorDashboard{feed: &feed{st: st}}
	screen.SetSize(140, 45)
	d.draw(screen)
	screen.Sync()
	display := dashboardScreenText(screen)
	for _, want := range []string{"Task@18", scope, "Permission Current Task@01"} {
		if !strings.Contains(strings.Join(strings.Fields(display), " "), want) {
			t.Errorf("wide dashboard lacks %q\n%s", want, display)
		}
	}
}

func TestMonitorDashboardGraph(t *testing.T) {
	s := tcell.NewSimulationScreen("")
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Fini()

	st := board.NewState()
	st.Swarm = &board.Swarm{ID: "graph"}
	st.Phase = board.PhaseActive
	// The IDs put Task@1 before its prerequisite in lexical order.
	addGraphTask(st, "T9", board.Integrated)
	addGraphTask(st, "T1", board.Running, "T9")
	addGraphTask(st, "T2", board.Blocked, "T9")
	st.Tasks["T2"].Resume = &board.Resume{State: board.Assigned}
	st.Tasks["T2"].Reason = "等待人工确认"
	addGraphTask(st, "T3", board.ReviewPending, "T1")
	addGraphTask(st, "T4", board.Pending, "T2", "T3")
	addGraphTask(st, "T5", board.Pending, "T4")
	addGraphTask(st, "T6", board.Ready)
	d := monitorDashboard{feed: &feed{st: st}}
	d.key(tcell.NewEventKey(tcell.KeyRune, 'g', tcell.ModNone))

	for _, width := range []int{27, 48, 100} {
		s.SetSize(width, 32)
		d.draw(s)
		s.Sync()
		got := dashboardScreenText(s)
		lines := strings.Split(got, "\n")
		lastRow := -1
		for _, node := range []struct {
			text  string
			style tcell.Style
		}{
			{"Task@9 [Integrated]", dashboardGood},
			{"Task@1 [Running]", dashboardAccent},
			{"Task@2 [Blocked]", dashboardWarn},
			{"Task@3 [Review queue]", dashboardAccent},
			{"Task@4 [Pending]", dashboardDim},
			{"Task@5 [Pending]", dashboardDim},
			{"Task@6 [Ready]", dashboardDim},
		} {
			if strings.Count(got, node.text) != 1 {
				t.Fatalf("width %d should display %q once\n%s", width, node.text, got)
			}
			for y, line := range lines {
				if i := strings.Index(line, node.text); i >= 0 {
					x := uniseg.StringWidth(line[:i])
					_, _, style, _ := s.GetContent(x, y)
					if y <= lastRow || style != node.style {
						t.Fatalf("width %d incorrect order or color for %q\n%s", width, node.text, got)
					}
					lastRow = y
				}
			}
		}
		for _, want := range []string{"Task dependencies", "Waits for · Task@2,", "Waits for · Task@4", "Independent tasks", "等待人工确"} {
			if !strings.Contains(got, want) {
				t.Fatalf("width %d missing %q\n%s", width, want, got)
			}
		}
		if width == 27 {
			if !strings.Contains(got, "Integrated · Task@9") {
				t.Fatalf("compact graph lost the integrated prerequisite\n%s", got)
			}
			for i, line := range lines[:len(lines)-1] {
				if strings.Contains(line, "Waits for · Task@2,") && !strings.Contains(lines[i+1], "Task@3") {
					t.Fatalf("compact graph lost a prerequisite after wrapping\n%s", got)
				}
			}
			continue
		}
		if !strings.Contains(got, "Waits for · Task@2, Task@3") {
			t.Fatalf("width %d did not list both unfinished prerequisites\n%s", width, got)
		}
		if !strings.Contains(got, "├─● Task@1 [Running]") || !strings.Contains(got, "●─┘ Task@4 [Pending]") {
			t.Fatalf("width %d did not connect the fork and join\n%s", width, got)
		}
		for y, line := range lines {
			if i := strings.Index(line, "├─●"); i >= 0 {
				x := uniseg.StringWidth(line[:i])
				_, _, style, _ := s.GetContent(x, y)
				if style != dashboardDim {
					t.Fatalf("fork connector inherits the task color\n%s", got)
				}
			}
		}
	}
	d.key(tcell.NewEventKey(tcell.KeyEsc, 0, tcell.ModNone))
	if d.view != dashboardOverview {
		t.Fatal("escape did not restore overview from graph")
	}

	s.SetSize(100, 11)
	d.key(tcell.NewEventKey(tcell.KeyRune, 'g', tcell.ModNone))
	for range 30 {
		d.key(tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone))
	}
	d.draw(s)
	s.Sync()
	if got := dashboardScreenText(s); !strings.Contains(got, "Task@6 [Ready]") {
		t.Fatalf("scroll did not reach the end of the graph\n%s", got)
	}
}

func addGraphTask(st *board.State, id, state string, deps ...string) {
	st.Tasks[id] = &board.Task{ID: id, State: state, Spec: board.Spec{DependsOn: &deps}}
}

func TestMonitorGraphDistinguishesCrossingAndJoin(t *testing.T) {
	st := board.NewState()
	addGraphTask(st, "T1", board.Integrated)
	addGraphTask(st, "T2", board.Integrated)
	addGraphTask(st, "T3", board.Integrated, "T1")
	addGraphTask(st, "T4", board.Integrated, "T2")
	addGraphTask(st, "T5", board.Ready, "T1", "T3")
	rows := monitorGraphRows(st, 60)
	if rows[3].prefix != "├─╪─● " || rows[5].prefix != "●───┘ " {
		t.Fatalf("incorrect crossing and join: %+v", rows)
	}
}

func TestMonitorGraphSeparatesReusedLanes(t *testing.T) {
	type gap struct {
		after  string
		prefix string
	}
	for _, tc := range []struct {
		name string
		deps [][]string
		want []gap
	}{
		{"separate chains", [][]string{nil, {"T1"}, nil, {"T3"}}, []gap{{"Task@2 [Integrated]", ""}}},
		{"single chain", [][]string{nil, {"T1"}, {"T2"}, {"T3"}}, nil},
		{"fork to sibling leaves", [][]string{nil, {"T1"}, {"T1"}, {"T1"}}, []gap{{"Task@2 [Integrated]", "│   "}}},
		{"fork with transitive edge", [][]string{nil, {"T1"}, {"T1", "T2"}, {"T1"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := board.NewState()
			for i, deps := range tc.deps {
				addGraphTask(st, fmt.Sprintf("T%d", i+1), board.Integrated, deps...)
			}
			rows := monitorGraphRows(st, 60)
			var got []gap
			for i, row := range rows[1:] {
				if row.text == "" {
					prefix := row.prefix
					if strings.TrimSpace(prefix) == "" {
						prefix = ""
					}
					got = append(got, gap{rows[i].text, prefix})
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("graph gaps = %+v, want %+v\n%+v", got, tc.want, rows)
			}
		})
	}
}

func TestMonitorGraphWrapsChineseBlockReason(t *testing.T) {
	st := board.NewState()
	addGraphTask(st, "T1", board.Blocked)
	addGraphTask(st, "T2", board.Blocked)
	st.Tasks["T1"].Resume = &board.Resume{State: board.Assigned}
	st.Tasks["T2"].Resume = &board.Resume{State: board.Assigned}
	const reason = "等待人工确认上线窗口和数据库备份完成后恢复任务"
	st.Tasks["T1"].Reason = reason

	const width = 24
	details := appendGraphDetail(nil, "", "Reason", []string{reason}, width)
	if len(details) < 2 || !strings.HasPrefix(details[0].text, "  Reason · 等待人工") {
		t.Fatalf("first detail row did not use the available width: %+v", details)
	}
	rows := monitorGraphRows(st, width)
	if len(rows) != len(details)+3 || !slices.Equal(rows[2:len(rows)-1], details) ||
		rows[len(rows)-1].text != "Task@2 [Blocked]" {
		t.Fatalf("independent tasks did not show the nonempty reason only: %+v", rows)
	}
	var got strings.Builder
	for _, row := range details {
		if uniseg.StringWidth(row.text) > width {
			t.Fatalf("detail exceeds %d cells: %q", width, row.text)
		}
		got.WriteString(strings.TrimPrefix(strings.TrimSpace(row.text), "Reason · "))
	}
	if got.String() != reason {
		t.Fatalf("wrapped reason = %q, want %q", got.String(), reason)
	}
}

func TestMonitorGraphIndependentTaskWithUnknownDependency(t *testing.T) {
	st := board.NewState()
	deps := []string{"missing"}
	st.Tasks["T1"] = &board.Task{ID: "T1", State: board.Pending, Spec: board.Spec{DependsOn: &deps}}
	st.Tasks["T2"] = &board.Task{ID: "T2", State: board.Ready}
	rows := monitorGraphRows(st, 80)
	var text strings.Builder
	for _, row := range rows {
		fmt.Fprintln(&text, row.text)
	}
	for _, want := range []string{"Unknown deps · Task@missing", "Independent tasks\nTask@2 [Ready]"} {
		if !strings.Contains(text.String(), want) {
			t.Fatalf("graph lacks %q\n%s", want, text.String())
		}
	}
}

func TestMonitorDisplayReferences(t *testing.T) {
	st := board.NewState()
	st.Swarm = &board.Swarm{ID: "team"}
	st.Phase = board.PhaseActive
	st.Members["backend"] = &board.Member{ID: "backend", Role: board.RoleWorker}
	st.Members["w1"] = &board.Member{ID: "w1", Role: board.RoleVerifier}
	const reason = "api/v1/users 需要 v2，检查 T1；提交 evidence"
	reasonData := []byte(`{"reason":"api/v1/users 需要 v2，检查 T1；提交 evidence"}`)
	st.Tasks["T1"] = &board.Task{
		ID: "T1", State: board.Blocked, Reason: reason, Resume: &board.Resume{},
		Attempts: []*board.Attempt{{Worker: "backend"}},
	}
	d := monitorDashboard{feed: &feed{st: st}}
	names := monitorNames(st)
	if got := taskRest(st, st.Tasks["T1"], names); got != reason+" · worker@backend" {
		t.Fatalf("task detail = %q", got)
	}
	rows, _ := d.attentionRows(d.feed.overview(names), 100)
	if len(rows) == 0 || rows[0].text != "Task@1 blocked: "+reason {
		t.Fatalf("attention rows = %#v", rows)
	}
	for _, tc := range []struct {
		event board.Event
		want  string
	}{
		{board.Event{Type: "handoff", Data: []byte(`{"worker":"backend","agent":"droid","reason":"api/v1/users 需要 v2，检查 T1；提交 evidence"}`)}, "Assigned to worker@backend (droid) @: " + reason},
		{board.Event{Type: "review_assign", Data: []byte(`{"verifier":"w1"}`)}, "Review assigned to verifier@w1"},
		{board.Event{Type: "block", Data: reasonData}, "Blocked: " + reason},
		{board.Event{Type: "verdict", Body: reason}, "Requested changes: " + reason},
		{board.Event{Type: "fail", Body: reason}, "Failed: " + reason},
		{board.Event{Type: "cancel", Body: reason}, "Cancelled: " + reason},
		{board.Event{Type: "note", To: []string{"backend"}, Body: reason}, "Note → worker@backend: " + reason},
		{board.Event{Type: "question", Body: reason}, "Question: " + reason},
		{board.Event{Type: "answer", Body: reason, Data: []byte(`{"question_id":1}`)}, "Answered question #1: " + reason},
	} {
		description := eventText(&tc.event, st, names)
		if got := dashboardEventText(keyEvent{kind: tc.event.Type, text: description}); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.event.Type, got, tc.want)
		}
	}
}

func TestMonitorDashboardAttentionStylesAndCommands(t *testing.T) {
	screen := tcell.NewSimulationScreen("")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	defer screen.Fini()
	screen.SetSize(98, 24) // first two-column width, 34 cells inside the right panel

	st := board.NewState()
	st.Swarm = &board.Swarm{ID: "delivery"}
	st.Phase = board.PhaseActive
	st.Tasks["T1"] = &board.Task{ID: "T1", State: board.ReviewPending, Spec: board.Spec{Scope: "待验收的任务"}}
	d := monitorDashboard{feed: &feed{st: st}}
	d.draw(screen)
	_, _, style, _ := screen.GetContent(73, 4) // fourth metric
	if style != dashboardDim {
		t.Fatalf("zero blocked tasks have style %v, want dim", style)
	}
	rows, style := d.attentionRows(d.feed.overview(monitorNames(st)), 34)
	if style != dashboardAccent || !strings.Contains(rows[0].text, "Task@1 waiting for a verifier") {
		t.Fatalf("routine review appears as an alert: %v %v", rows, style)
	}

	screen.SetSize(80, 14)
	d.draw(screen)
	if got := dashboardScreenText(screen); !strings.Contains(got, "Task@1  Review queue") {
		t.Fatalf("routine review hides the tasks in a short terminal\n%s", got)
	}
	d.err = errors.New("temporary read error")
	rows, style = d.attentionRows(d.feed.overview(monitorNames(st)), 34)
	if style != dashboardWarn || len(rows) < 2 || !strings.Contains(rows[len(rows)-1].text, "Task@1 waiting for a verifier") {
		t.Fatalf("a transient error hid the review reminder: %v %v", rows, style)
	}

	st.Tasks["T1"].State = board.Integrated
	st.Phase = board.PhaseAwaitingApproval
	st.Swarm.Approval = &board.Approval{Commit: "0123456789abcdef"}
	screen.SetSize(98, 24)
	d.draw(screen)
	screen.Sync()
	got := dashboardScreenText(screen)
	for _, want := range []string{"temporary read error", "Approved commit", "swarm merge \\", "--commit 0123456789ab"} {
		if !strings.Contains(got, want) {
			t.Errorf("narrow attention panel lacks %q\n%s", want, got)
		}
	}

	screen.SetSize(80, 5)
	d.draw(screen)
	if got := dashboardScreenText(screen); strings.Contains(got, "Blocked") || strings.Contains(got, "Graph") {
		t.Fatalf("metrics or help overlap in a five-row terminal\n%s", got)
	}
}

func TestMonitorDashboardScrollsAttention(t *testing.T) {
	screen := tcell.NewSimulationScreen("")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	defer screen.Fini()
	screen.SetSize(70, 15)

	st := board.NewState()
	st.Swarm = &board.Swarm{ID: "attention"}
	st.Phase = board.PhaseActive
	for i := 1; i <= 12; i++ {
		id := fmt.Sprintf("T%02d", i)
		st.Tasks[id] = &board.Task{ID: id, State: board.Blocked, Reason: "等待回复", Resume: &board.Resume{}}
	}
	d := monitorDashboard{feed: &feed{st: st}}
	d.key(tcell.NewEventKey(tcell.KeyRune, 'a', tcell.ModNone))
	d.draw(screen)
	if got := dashboardScreenText(screen); !strings.Contains(got, "Esc  Overview") || strings.Contains(got, "swarm resume --task T12") {
		t.Fatalf("unexpected top of attention view\n%s", got)
	}
	for range 100 {
		d.key(tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone))
	}
	d.draw(screen)
	screen.Sync()
	if got := dashboardScreenText(screen); !strings.Contains(got, "swarm resume --task T12") {
		t.Fatalf("scroll did not reach the final attention item\n%s", got)
	}
}

func dashboardScreenText(screen tcell.SimulationScreen) string {
	cells, width, height := screen.GetContents()
	var out strings.Builder
	for row := 0; row < height; row++ {
		for col := 0; col < width; {
			text := string(cells[row*width+col].Runes)
			out.WriteString(text)
			col += max(1, uniseg.StringWidth(text))
		}
		out.WriteByte('\n')
	}
	return out.String()
}
