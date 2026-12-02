package main

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
	"rex-swarm/internal/sidebar/tui"
)

// The Monitor window is read at a glance, so everything it prints is bounded.
const (
	// feedWidth is the most terminal cells a line takes.
	feedWidth = 100
	// feedTasks is the most unfinished tasks one summary lists.
	feedTasks = 10
	// feedItems is the most things to handle one summary lists.
	feedItems = 8
	// feedScopeCells is the cells the scope of a task takes on its line.
	feedScopeCells = 34
	// feedQuoteCells is the cells a question is quoted with under Attention.
	feedQuoteCells = 24
	// feedAboutCells is the least cells a thing to handle is described with.
	feedAboutCells = 16
	// feedCommit is the characters a commit is named with.
	feedCommit = 12
)

var stateLabels = map[string]string{
	board.Pending:          "Pending",
	board.Ready:            "Ready",
	board.Assigned:         "Assigned",
	board.Running:          "Running",
	board.ReviewPending:    "To review",
	board.Reviewing:        "Reviewing",
	board.Verified:         "To merge",
	board.Integrated:       "Integrated",
	board.ChangesRequested: "Rework",
	board.Blocked:          "Blocked",
	board.Failed:           "Failed",
	board.Cancelled:        "Cancelled",
}

var phaseLabels = map[string]string{
	board.PhasePlanning:         "Planning",
	board.PhaseActive:           "Active",
	board.PhaseAwaitingApproval: "Awaiting approval",
	board.PhaseCompleted:        "Completed",
	board.PhaseFailed:           "Failed",
	board.PhaseCancelled:        "Cancelled",
}

// taskOrder lists the states of an unfinished task from the one that most
// needs a look to the one that is simply waiting its turn.
var taskOrder = []string{
	board.Blocked, board.Running, board.Assigned, board.ChangesRequested,
	board.Reviewing, board.ReviewPending, board.Verified, board.Ready, board.Pending,
}

// action is one thing the swarm waits for a person to do: what it is about,
// and the ways on, from the one to try first.
type action struct {
	about string
	ways  []way
}

// way is one way on: what it says is for a person to do or to look at, such
// as closing a window first, and what it runs is a command. Either can stand
// alone. A command is printed whole wherever the way has to go.
type way struct {
	says, runs, after string
}

// text is the way on one line: what it says, then what it runs.
func (w way) text() string {
	switch {
	case w.says == "":
		return w.runs + w.after
	case w.runs == "":
		return w.says
	}
	return w.says + " " + w.runs + w.after
}

// todo is one thing to handle and the way, or ways, on.
func todo(about string, ways ...way) action { return action{about, ways} }

type monitorOverview struct {
	tasks   []*board.Task
	counts  map[string]int
	actions []action
}

func (f *feed) overview(names tui.Names) monitorOverview {
	s := f.st
	v := monitorOverview{tasks: sortedTasks(s), counts: map[string]int{}}
	for _, t := range v.tasks {
		v.counts[t.State]++
	}
	rank := func(t *board.Task) int {
		i := slices.Index(taskOrder, t.State)
		if i < 0 {
			return len(taskOrder)
		}
		return i
	}
	slices.SortStableFunc(v.tasks, func(a, b *board.Task) int { return cmp.Compare(rank(a), rank(b)) })
	if s.Swarm != nil {
		v.actions = f.toHandle(s, names)
	}
	return v
}

// progress renders the text summary used when Monitor output is redirected.
func (f *feed) progress() []string {
	s := f.st
	if s.Swarm == nil {
		return []string{"Initialize the board with swarm init"}
	}
	v := f.overview(tui.Names{})
	var open []*board.Task
	var integrated, failed, cancelled []string
	for _, t := range v.tasks {
		switch t.State {
		case board.Integrated:
			integrated = append(integrated, t.ID)
		case board.Failed:
			failed = append(failed, t.ID)
		case board.Cancelled:
			cancelled = append(cancelled, t.ID)
		default:
			open = append(open, t)
		}
	}
	items := v.actions
	lines := []string{headline(s, v.counts, len(items))}
	if delivery := approved(s); delivery != "" {
		lines = append(lines, fmt.Sprintf("  Commit %s ready to deliver; Coordinator can run swarm merge --commit %s", delivery, delivery))
	}
	lines = append(lines, "Tasks")
	shown := min(len(open), feedTasks)
	for _, t := range open[:shown] {
		lines = append(lines, taskLine(s, t))
	}
	if rest := open[shown:]; len(rest) > 0 {
		left := map[string]int{}
		for _, t := range rest {
			left[t.State]++
		}
		var groups []string
		for _, state := range taskOrder {
			if left[state] > 0 {
				groups = append(groups, fmt.Sprintf("%s %d", stateLabels[state], left[state]))
			}
		}
		lines = append(lines, clip(fmt.Sprintf("  … %d more open tasks: %s", len(rest), strings.Join(groups, ", ")), feedWidth))
	}
	var done []string
	for _, group := range []struct {
		name string
		ids  []string
	}{{"Integrated", integrated}, {"Failed", failed}, {"Cancelled", cancelled}} {
		if len(group.ids) > 0 {
			done = append(done, group.name+" "+strings.Join(group.ids, " "))
		}
	}
	if len(done) > 0 {
		lines = append(lines, clip("  "+strings.Join(done, " · "), feedWidth))
	}
	if len(s.Tasks) == 0 {
		lines = append(lines, "  No tasks")
	}
	if len(items) > 0 {
		lines = append(lines, "Attention")
		for _, it := range items[:min(len(items), feedItems)] {
			lines = append(lines, actionLines(it)...)
		}
		if rest := len(items) - feedItems; rest > 0 {
			lines = append(lines, fmt.Sprintf("  … %d more items; see swarm status", rest))
		}
	}
	return lines
}

// headline is the first line of a summary: how far the swarm is and where it stands.
func headline(s *board.State, counts map[string]int, items int) string {
	count := func(states ...string) int {
		n := 0
		for _, state := range states {
			n += counts[state]
		}
		return n
	}
	parts := []string{fmt.Sprintf("Integrated %d/%d", counts[board.Integrated], len(s.Tasks))}
	for _, group := range []struct {
		name  string
		tasks int
	}{
		{"Work", count(board.Assigned, board.Running, board.ChangesRequested)},
		{"Review", count(board.ReviewPending, board.Reviewing)},
		{"Blocked", count(board.Blocked)},
		{"Attention", items},
	} {
		if group.tasks > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", group.name, group.tasks))
		}
	}
	parts = append(parts, "Phase "+phaseLabel(s))
	if s.Control.Stopped {
		parts = append(parts, "Scheduling off")
	}
	return strings.Join(parts, " · ")
}

// phaseLabel names the phase of s for the window. A swarm whose commit the
// user approved waits to be delivered, not to be approved.
func phaseLabel(s *board.State) string {
	if approved(s) != "" {
		return "Approved for delivery"
	}
	return phaseLabels[s.Phase]
}

// approved is the commit the user approved for delivery and that is not
// delivered yet, or "".
func approved(s *board.State) string {
	if s.Phase != board.PhaseAwaitingApproval || s.Swarm.Approval == nil {
		return ""
	}
	return shortCommit(s.Swarm.Approval.Commit, feedCommit)
}

// taskLine is one unfinished task: its id, a snippet of its scope, its state
// and what it waits for or who has it.
func taskLine(s *board.State, t *board.Task) string {
	line := "  " + pad(t.ID, 6) + "  " + pad(snippet(t.Spec.Scope, feedScopeCells), feedScopeCells) + "  " + pad(stateLabels[t.State], 10)
	if rest := taskRest(s, t, tui.Names{}); rest != "" {
		line += " " + rest
	}
	return strings.TrimRight(clip(line, feedWidth), " ")
}

// taskRest is what follows the state on a task line: the dependencies a task
// still waits to be integrated, or who has to move it, why it is blocked and
// what keeps it from getting on.
func taskRest(s *board.State, t *board.Task, names tui.Names) string {
	switch t.State {
	case board.Pending:
		var waiting []string
		for _, dep := range t.Spec.Deps() {
			if d := s.Tasks[dep]; d == nil || d.State != board.Integrated {
				waiting = append(waiting, names.Task(dep))
			}
		}
		return "Waiting for " + strings.Join(waiting, ",") + " to integrate"
	case board.Ready, board.Verified:
		return ""
	}
	var head, tail []string
	if t.State == board.Blocked {
		head = append(head, blockedReason(t))
	}
	if t.State == board.ChangesRequested {
		tail = append(tail, fmt.Sprintf("Rework %d/%d", t.ReworkCount, t.Limits.MaxRework))
	}
	if t.BaseStale {
		tail = append(tail, "Needs rebase")
	}
	if who, agent := holder(s, t); who != "" {
		role := board.RoleWorker
		if inReview(t) {
			role = board.RoleVerifier
		}
		head = append(head, memberName(names.Member(role, who), agent, runtimeMark(s.Members[who])))
	} else if t.State == board.ReviewPending {
		head = append(head, "Review queue")
	}
	return strings.Join(append(head, tail...), " · ")
}

// holder tells who has t to move it, with the agent it runs: the verifier
// while a review is open, else the worker of the current attempt. Both are ""
// when the task waits for nobody in particular, such as one that is verified.
func holder(s *board.State, t *board.Task) (string, string) {
	if inReview(t) {
		return named(s, t.Review.Verifier, "")
	}
	switch t.State {
	case board.Assigned, board.Running, board.ChangesRequested, board.Blocked:
		if len(t.Attempts) > 0 {
			a := t.Attempts[len(t.Attempts)-1]
			return named(s, a.Worker, a.Agent)
		}
	}
	return "", ""
}

// inReview reports whether t is at its verifier's: under review, or blocked
// while it was.
func inReview(t *board.Task) bool {
	under := func(state string) bool { return state == board.ReviewPending || state == board.Reviewing }
	return t.Review != nil && (under(t.State) || (t.State == board.Blocked && under(t.Resume.State)))
}

// named is member with the agent it runs: the one it is registered with, or
// fallback while it is not registered.
func named(s *board.State, member, fallback string) (string, string) {
	if m := s.Members[member]; m != nil {
		return member, m.Agent
	}
	return member, fallback
}

// memberName is how a member is named on a task line, followed by what keeps
// it from getting on when something does.
func memberName(member, agent, mark string) string {
	name := member
	if agent != "" {
		name += "·" + agent
	}
	if mark != "" {
		name += " (" + mark + ")"
	}
	return name
}

// blockedReason says why a blocked task cannot move: the question it waits
// for, or the reason recorded with the block.
func blockedReason(t *board.Task) string {
	if t.Resume.UnblockBy.QuestionID != 0 {
		return fmt.Sprintf("Question #%d", t.Resume.UnblockBy.QuestionID)
	}
	return tui.Summarize(t.Reason)
}

// runtimeMark names the state of a member that stops it from working. A member
// that is starting, busy, idle or rate limited gets none: the first three are
// its ordinary course, and rate limiting is the Monitor's to follow up.
func runtimeMark(m *board.Member) string {
	switch {
	case m == nil:
		return ""
	case m.Paused:
		return "Paused"
	case m.Stopped:
		return "Stopped"
	case m.RuntimeState == string(runtime.WaitingPermission):
		return "Permission needed"
	case m.RuntimeState == string(runtime.Exited):
		return "Exited"
	case m.RuntimeState == string(runtime.Unknown):
		return "Unknown state"
	}
	return ""
}

// toHandle lists what the swarm waits for a person to do, most urgent first:
// the commit that awaits approval, the questions that block a task, the
// members that cannot take part, the deliveries only a person may send again,
// and the tasks that are blocked or failed. A swarm that finished has one
// thing left, to be torn down.
func (f *feed) toHandle(s *board.State, names tui.Names) []action {
	var out []action
	terminal := board.TerminalPhase(s.Phase)
	for _, id := range slices.Sorted(maps.Keys(s.MemberLaunches)) {
		launch := s.MemberLaunches[id]
		name := names.Member(launch.Role, id)
		ways := []way{{says: "After closing the Rex window", runs: "swarm member launch-cancel --member " + id}}
		if !terminal && launch.Check(s) == nil {
			ways = append(ways, way{says: "If the window is gone, repeat the start command with --retry-launch"})
		}
		out = append(out, todo(name+" launch pending", ways...))
	}
	if terminal {
		// Nothing of the swarm moves any more. What it opened and checked out
		// is left to be reclaimed, once.
		if f.tornDown {
			return out
		}
		return append(out, todo("swarm "+phaseLabels[s.Phase]+"; windows and worktrees await cleanup", way{runs: "swarm teardown"}))
	}
	if s.Phase == board.PhaseAwaitingApproval && s.Swarm.Gate != nil && s.Swarm.Approval == nil {
		commit := shortCommit(s.Swarm.Gate.Commit, feedCommit)
		out = append(out, todo("Gate commit "+commit+" needs approval", way{runs: "SWARM_MEMBER=user swarm approve --commit " + commit}))
	}
	questions := map[int64]bool{}
	for _, q := range sortedQuestions(s) {
		t := s.Tasks[q.Task]
		if t == nil || q.AnswerID != 0 || t.State != board.Blocked || t.Resume.UnblockBy.QuestionID != q.ID {
			continue
		}
		questions[q.ID] = true
		about := fmt.Sprintf("Question #%d %s/%s", q.ID, names.Task(q.Task), names.Member("", q.From))
		if body := f.asked[q.ID]; body != "" {
			about += " “" + body + "”"
		}
		out = append(out, todo(about, way{runs: fmt.Sprintf("swarm answer --question %d --body-file FILE", q.ID)}))
	}
	for _, m := range sortedMembers(s) {
		if s.MemberLaunches[m.ID] != nil {
			continue
		}
		if it, ok := memberItem(s, m, names); ok {
			out = append(out, it)
		}
	}
	for _, d := range sortedDeliveries(s) {
		m := s.Members[d.Member]
		if m == nil || m.Generation != d.Generation {
			continue
		}
		member := names.Member(m.Role, m.ID)
		about := ""
		switch {
		case d.State == board.DeliveryUncertain:
			about = fmt.Sprintf("Delivery %d to %s uncertain: %s", d.ID, member, tui.Summarize(d.Reason))
		case d.State == board.DeliverySent && d.TimedOut:
			about = fmt.Sprintf("Delivery %d to %s unacknowledged", d.ID, member)
		default:
			continue
		}
		out = append(out, todo(about, way{says: "Inspect " + member + " terminal, then", runs: fmt.Sprintf("swarm delivery retry --delivery %d", d.ID)}))
	}
	for _, state := range []string{board.Blocked, board.Failed} {
		for _, t := range sortedTasks(s) {
			if t.State != state {
				continue
			}
			switch state {
			case board.Blocked:
				if !questions[t.Resume.UnblockBy.QuestionID] {
					out = append(out, todo(names.Task(t.ID)+" blocked: "+blockedReason(t), way{runs: "swarm resume --task " + t.ID, after: ", or handoff / cancel"}))
				}
			case board.Failed:
				out = append(out, todo(names.Task(t.ID)+" failed: "+tui.Summarize(t.Reason), way{says: "Use swarm task create for a replacement if needed"}))
			}
		}
	}
	return out
}

// memberItem is what keeps m from taking part while something waits for it: a
// task only it can move, a delivery the Monitor has waiting for it, or its
// post as coordinator. A member with nothing waiting is left alone.
func memberItem(s *board.State, m *board.Member, names tui.Names) (action, bool) {
	task, reviewing, waiting := waitingOn(s, m)
	if task == "" && waiting == 0 && m.Role != board.RoleCoordinator {
		return action{}, false
	}
	where := ""
	switch {
	case task != "":
		where = " (" + names.Task(task) + " " + stateLabels[s.Tasks[task].State] + ")"
	case waiting > 0:
		where = fmt.Sprintf(" (%d pending)", waiting)
	}
	member := names.Member(m.Role, m.ID)
	item := func(state string, ways ...way) action { return todo(member+" "+state+where, ways...) }
	switch {
	case m.Stopped || m.RuntimeState == string(runtime.Exited):
		// member start opens a new window. A window that is still there is
		// taken as the member's own, which leaves a stopped member stopped,
		// and is refused for a program that exited: so that window goes first.
		// The CLI asks for the role, and for the agent unless a registry
		// snapshot and the task of a worker name it: both are said, so the
		// command runs as it is read.
		down := "Exited"
		if m.Stopped {
			down = "Stopped"
		}
		restart := way{says: "Close window, then", runs: fmt.Sprintf("swarm member start --member %s --role %s --agent %s", m.ID, m.Role, m.Agent)}
		if task == "" && m.Role == board.RoleWorker {
			// A worker is started for the task it holds, and has none.
			restart.says = "Assign a task and close the window, then"
		}
		if swap := handoffCommand(s, task, reviewing); swap != "" {
			return item(down, way{runs: "swarm " + swap}, restart), true
		}
		return item(down, restart), true
	case m.RuntimeState == string(runtime.WaitingPermission):
		return item("Waiting for permission", way{says: "Approve in the " + member + " terminal"}), true
	case m.RuntimeState == string(runtime.Unknown):
		return item("Runtime state unknown", way{says: "Check the Rex window for " + member}), true
	}
	return action{}, false
}

// handoffCommand names, without the swarm binary, the command that gives
// task to someone else. Work changes hands by handoff until the task reaches
// its handoff limit, a review by review handoff unless it is blocked, which
// is answered or resumed first. A task that cannot change hands gets "".
func handoffCommand(s *board.State, task string, reviewing bool) string {
	if task == "" {
		return ""
	}
	t := s.Tasks[task]
	switch {
	case !reviewing && t.HandoffCount < t.Limits.MaxHandoffs:
		return "handoff --task " + task + " (choose a new worker)"
	case reviewing && t.State != board.Blocked:
		return "review handoff --task " + task + " --reason R"
	}
	return ""
}

// waitingOn tells what waits for m: the task only it can move, with whether it
// has it as the verifier, and how many deliveries the Monitor has waiting for
// it. A delivery that is for a person to send again is a thing to handle of
// its own.
func waitingOn(s *board.State, m *board.Member) (task string, reviewing bool, waiting int) {
	for _, d := range s.MemberDeliveries(m.ID) {
		switch d.State {
		case board.DeliveryPending, board.DeliveryIntent:
			waiting++
		}
	}
	for _, t := range sortedTasks(s) {
		if who, _ := holder(s, t); who == m.ID {
			return t.ID, inReview(t), waiting
		}
	}
	return "", false, waiting
}

// Where a way on goes that does not stand beside what it is about.
const (
	// underArrow opens the first way on when it takes a line of its own.
	underArrow = "    →  "
	// underOr opens each way on from the second.
	underOr = "    or "
	// underCommand is where a command starts that takes a line of its own.
	underCommand = "    "
)

// actionLines print one thing to handle: what it is about, then the way on.
// A long about gives way first, down to feedAboutCells, so the way stays
// readable; a remark in brackets at its end goes whole before anything is cut.
// The first way on opens on the item line and each further one under the item
// with “or”. What a way has to say stays on the line it opens on; a command that
// does not fit there takes the next line, whole.
func actionLines(it action) []string {
	const room = feedWidth - 7
	about, first := it.about, it.ways[0]
	var lines []string
	switch {
	case uniseg.StringWidth(about)+uniseg.StringWidth(first.text()) <= room:
		lines = []string{"  " + about + "  →  " + first.text()}
	case uniseg.StringWidth(bareRemark(about))+uniseg.StringWidth(first.text()) <= room:
		lines = []string{"  " + bareRemark(about) + "  →  " + first.text()}
	case uniseg.StringWidth(first.text()) <= room-feedAboutCells:
		lines = []string{"  " + fitAbout(about, room-uniseg.StringWidth(first.text())) + "  →  " + first.text()}
	case first.says != "" && uniseg.StringWidth(bareRemark(about)+first.says) <= room:
		// What the way says stands beside the about. Its command does not,
		// and takes a line of its own: cut, it would not run.
		lines = wayLines("  "+fitAbout(about, room-uniseg.StringWidth(first.says))+"  →  ", first)
	default:
		lines = append([]string{"  " + fitAbout(about, feedWidth-2)}, wayLines(underArrow, first)...)
	}
	for _, w := range it.ways[1:] {
		lines = append(lines, wayLines(underOr, w)...)
	}
	return lines
}

// wayLines print a way on from prefix, the line it starts on. What it says
// stays there, and its command follows on the same line when it fits, and
// whole on the next otherwise.
func wayLines(prefix string, w way) []string {
	switch {
	case uniseg.StringWidth(prefix+w.text()) <= feedWidth:
		return []string{prefix + w.text()}
	case w.runs == "":
		return []string{clip(prefix+w.says, feedWidth)}
	}
	var lines []string
	if w.says == "" {
		lines = commandLines(w.runs, prefix)
	} else {
		lines = append([]string{clip(prefix+w.says, feedWidth)}, commandLines(w.runs, underCommand)...)
	}
	if w.after != "" {
		lines = append(lines, underCommand+strings.TrimPrefix(w.after, ", "))
	}
	return lines
}

// commandLines print a command whole after start. One that does not fit there
// is broken between its arguments, a flag staying with its value, and every
// line but the last ends in a backslash, so that the lines together run as
// the one command.
func commandLines(cmd, start string) []string {
	return wrapCommand(cmd, start, feedWidth)
}

func wrapCommand(cmd, start string, width int) []string {
	if uniseg.StringWidth(start+cmd) <= width {
		return []string{start + cmd}
	}
	if width <= uniseg.StringWidth(start)+4 {
		return nil
	}
	indent := start + "  "
	var words []string
	for _, arg := range arguments(cmd) {
		if uniseg.StringWidth(indent+arg)+2 > width {
			words = append(words, strings.Fields(arg)...)
		} else {
			words = append(words, arg)
		}
	}
	var lines []string
	line, used := start, false
	for i, word := range words {
		limit := width
		if i < len(words)-1 {
			limit -= 2
		}
		if used && uniseg.StringWidth(line+" "+word) > limit {
			lines = append(lines, line+" \\")
			line, used = indent, false
		}
		if used {
			line += " "
		}
		for uniseg.StringWidth(line+word) > limit {
			// An individual token can be wider than the window. Join its
			// pieces with a bare backslash-newline so the shell sees no space.
			piece := fit(word, min(limit, width-1)-uniseg.StringWidth(line))
			if piece == "" {
				return nil
			}
			lines = append(lines, line+piece+"\\")
			word, line = strings.TrimPrefix(word, piece), ""
		}
		line += word
		used = true
	}
	return append(lines, line)
}

// arguments splits a command where it may be broken over lines: a flag and
// the value that follows it stay together.
func arguments(cmd string) []string {
	var args []string
	for _, f := range strings.Fields(cmd) {
		if n := len(args) - 1; n >= 0 && strings.HasPrefix(args[n], "-") && !strings.HasPrefix(f, "-") {
			args[n] += " " + f
			continue
		}
		args = append(args, f)
	}
	return args
}

// fitAbout is about in width cells: whole when it fits, without the remark in
// brackets at its end when that fits, else cut.
func fitAbout(about string, width int) string {
	if uniseg.StringWidth(about) <= width {
		return about
	}
	if bare := bareRemark(about); bare != about && uniseg.StringWidth(bare) <= width {
		return bare
	}
	return clip(about, width)
}

// bareRemark is about without the remark in brackets at its end, or about
// itself when it ends with none.
func bareRemark(about string) string {
	if i := strings.LastIndex(about, " ("); i > 0 && strings.HasSuffix(about, ")") {
		return about[:i]
	}
	return about
}

func shortCommit(commit string, n int) string {
	if len(commit) > n {
		return commit[:n]
	}
	return commit
}

func sortedQuestions(s *board.State) []*board.Question {
	ids := make([]int64, 0, len(s.Questions))
	for id := range s.Questions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]*board.Question, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.Questions[id])
	}
	return out
}

func sortedDeliveries(s *board.State) []*board.Delivery {
	out := make([]*board.Delivery, 0, len(s.Deliveries))
	for _, d := range s.Deliveries {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b *board.Delivery) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// ownerLead opens the scope of a task brief with who owns the task instead of
// the work, as in "负责人 w1 / claude-glm。". The owner is on the task line
// already, so the snippet starts after it.
var ownerLead = regexp.MustCompile(`^负责人[：:\s]*[^，,。；;]*[，,。；;]`)

// snippet reduces a scope to its first clause that fits in max cells. A clause
// that ends a sentence is shown whole; one that does not, or a scope with no
// clause break in reach, is cut and marked as cut.
func snippet(text string, max int) string {
	s := strings.TrimSpace(tui.Plain(text))
	if loc := ownerLead.FindStringIndex(s); loc != nil && loc[0] == 0 {
		s = strings.TrimSpace(s[loc[1]:])
	}
	if uniseg.StringWidth(s) <= max {
		return strings.TrimRight(s, "。 ")
	}
	// The last clause break that fits ends the snippet.
	rest, state, width := s, -1, 0
	end, sentence := -1, false
	for rest != "" {
		var cluster string
		var w int
		cluster, rest, w, state = uniseg.FirstGraphemeClusterInString(rest, state)
		if width+w > max-1 {
			break
		}
		width += w
		if r, _ := utf8.DecodeRuneInString(cluster); strings.ContainsRune(clauseBreaks, r) {
			end, sentence = len(s)-len(rest)-len(cluster), strings.ContainsRune("；;。", r)
		}
	}
	if end > 0 {
		if sentence {
			return s[:end]
		}
		return s[:end] + "…"
	}
	// No clause ends in reach: take the most that fits.
	return cut(s, max)
}

// clauseBreaks ends a clause of prose, and openers begins a bracketed remark
// or what a colon introduces.
const (
	clauseBreaks = "，,、；;。"
	openers      = "（(【[「“《：:"
)

// clip cuts text to at most max cells and marks a cut with an ellipsis.
func clip(text string, max int) string {
	text = tui.Plain(text)
	if uniseg.StringWidth(text) <= max {
		return text
	}
	return cut(text, max)
}

// cut is text cut to max cells and marked as cut. A cut that would split a
// word written in Latin letters or digits ends before the word instead, as
// long as that keeps half of max.
func cut(text string, max int) string {
	head := fit(text, max-1)
	if rest := text[len(head):]; splitsWord(head, rest) {
		if i := strings.LastIndexAny(head, " \t"+openers); i > 0 && uniseg.StringWidth(head[:i]) >= max/2 {
			head = head[:i]
		}
	}
	return strings.TrimRight(head, openers+" ") + "…"
}

// splitsWord reports whether the cut between head and rest falls inside a word.
func splitsWord(head, rest string) bool {
	last, _ := utf8.DecodeLastRuneInString(head)
	next, _ := utf8.DecodeRuneInString(rest)
	return inWord(last) && inWord(next)
}

func inWord(r rune) bool { return r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r)) }

// fit returns the start of text that fits in max cells. A character is never cut in half.
func fit(text string, max int) string {
	var b strings.Builder
	rest, state, width := text, -1, 0
	for rest != "" {
		var cluster string
		var w int
		cluster, rest, w, state = uniseg.FirstGraphemeClusterInString(rest, state)
		if width+w > max {
			break
		}
		b.WriteString(cluster)
		width += w
	}
	return b.String()
}

// pad follows text with spaces up to width cells.
func pad(text string, width int) string {
	if n := width - uniseg.StringWidth(text); n > 0 {
		return text + strings.Repeat(" ", n)
	}
	return text
}
