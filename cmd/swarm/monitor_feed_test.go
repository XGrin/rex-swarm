package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/rivo/uniseg"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
	"rex-swarm/internal/runtime/fake"
)

// feedEnv is a swarm on a temporary board. Its tests drive the board through
// the real CLI while the feed reads it the way the Monitor window does.
type feedEnv struct {
	t    *testing.T
	repo string
	dir  string
	tmp  string
	term *fake.Runtime
	out  bytes.Buffer
	f    *feed
	// seen is all the window printed since the swarm was set up.
	seen strings.Builder
	// t0 is the frozen time of every summary block.
	t0 time.Time
	// extra names more variables every member runs with, such as the Rex the CLI calls.
	extra map[string]string
}

func newFeedEnv(t *testing.T, goal string) *feedEnv {
	t.Helper()
	repo := newRepo(t)
	e := &feedEnv{t: t, repo: repo, dir: filepath.Join(repo, ".swarm", "s1"), tmp: t.TempDir(), term: useFakeTerminals(t), t0: time.Date(2026, 11, 29, 15, 4, 5, 0, time.UTC)}
	e.ok("coordinator", "init", "--goal", goal, "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "true")
	return e
}

func (e *feedEnv) env(member string) env {
	out := env{"SWARM_DIR": e.dir, "SWARM_MEMBER": member, "SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"), "PATH": "/usr/bin"}
	for k, v := range e.extra {
		out[k] = v
	}
	return out
}

func (e *feedEnv) run(member string, args ...string) (int, string, string) {
	e.t.Helper()
	return swarm(e.t, e.env(member), args...)
}

// ok runs a command that has to succeed and returns its stdout.
func (e *feedEnv) ok(member string, args ...string) string {
	e.t.Helper()
	code, out, eout := e.run(member, args...)
	if code != 0 {
		e.t.Fatalf("swarm %v as %s: exit %d: %s%s", args, member, code, out, eout)
	}
	return out
}

func (e *feedEnv) state() *board.State {
	e.t.Helper()
	store, err := board.Open(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	s, err := store.State()
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// create adds a task to the swarm.
func (e *feedEnv) create(id, scope string, deps ...string) {
	e.t.Helper()
	quoted := make([]string, len(deps))
	for i, d := range deps {
		quoted[i] = fmt.Sprintf("%q", d)
	}
	spec := write(e.t, e.tmp, id+"-spec.json", fmt.Sprintf(`{"scope":%q,"forbidden":"none","depends_on":[%s],"done_definition":"tests pass","delivery":"evidence"}`, scope, strings.Join(quoted, ",")))
	e.ok("coordinator", "task", "create", "--task", id, "--spec", spec)
}

// startMember launches member with its harness and registers it.
func (e *feedEnv) startMember(member, role, agent string) {
	e.t.Helper()
	e.ok("coordinator", "member", "start", "--member", member, "--role", role, "--agent", agent)
}

// idle marks member's terminal as safely wakeable, as the Monitor requires before it types a pointer.
func (e *feedEnv) idle(member string) {
	e.t.Helper()
	m := e.state().Members[member]
	e.term.Set(m.BlockID, runtime.Status{State: runtime.Idle, OwnerPID: m.PID, ForegroundPID: m.PID})
}

// observe has the terminal of member report state to the Monitor's health
// check, and returns what the window printed since.
func (e *feedEnv) observe(member string, state runtime.State) string {
	e.t.Helper()
	m := e.state().Members[member]
	e.term.Set(m.BlockID, runtime.Status{State: state, OwnerPID: m.PID, ForegroundPID: m.PID})
	e.ok("monitor", "monitor", "--once")
	return e.flush()
}

// closeWindow closes the window of member in Rex, which is what the window
// asks for before a member is started again.
func (e *feedEnv) closeWindow(member string) {
	e.t.Helper()
	s := e.state()
	m := s.Members[member]
	if _, err := e.term.Stop(context.Background(), memberWindow(s, m.Role, member), m.BlockID); err != nil {
		e.t.Fatalf("close the window of %s: %v", member, err)
	}
}

// restart runs, as the coordinator would, the member start the window names
// for member in out, and returns the exit code of the CLI with its stderr.
func (e *feedEnv) restart(out, member string) (int, string) {
	e.t.Helper()
	cmd := shownCommand(out, "swarm member start --member "+member+" ")
	if cmd == "" {
		e.t.Fatalf("the window names no member start for %s:\n%s", member, out)
	}
	// A shell takes a backslash at the end of a line and the indentation of
	// the next as nothing, which leaves the command as it is read.
	args := strings.Fields(strings.ReplaceAll(cmd, "\\", " "))
	e.closeWindow(member)
	code, _, eout := e.run("coordinator", args[1:]...)
	return code, eout
}

// shownCommand is the command in out that opens with lead, as one line. The
// window breaks a command too long for a line between its arguments, ending
// every line but the last with a backslash.
func shownCommand(out, lead string) string {
	lines := strings.Split(squash(out), "\n")
	for i, line := range lines {
		at := strings.Index(line, lead)
		if at < 0 {
			continue
		}
		cmd := []string{line[at:]}
		for strings.HasSuffix(cmd[len(cmd)-1], "\\") && i+1 < len(lines) {
			i++
			cmd = append(cmd, lines[i])
		}
		return strings.Join(cmd, " ")
	}
	return ""
}

// commitWork commits content as src/a.go on the task branch of member's worktree.
func (e *feedEnv) commitWork(member, content string) {
	e.t.Helper()
	wt := e.state().Members[member].Worktree
	write(e.t, wt, "src/a.go", content)
	gitIn(e.t, wt, "add", ".")
	gitIn(e.t, wt, "commit", "-q", "-m", "work")
}

// evidence submits the head of member's worktree for task and returns the id of the evidence event.
func (e *feedEnv) evidence(member, task string) int64 {
	e.t.Helper()
	file := write(e.t, e.tmp, "evidence.json", `{"tests":[{"command":"true","exit_code":0,"log":"logs/test.log"}]}`)
	return eventID(e.ok(member, "--json", "evidence", "--task", task, "--commit", "HEAD", "--file", file))
}

// review has verifier pass or fail the current evidence of task.
func (e *feedEnv) review(task, verifier, result, body string) {
	e.t.Helper()
	e.ok("coordinator", "review", "assign", "--task", task, "--verifier", verifier)
	e.ok(verifier, "review", "start", "--task", task)
	e.verdict(task, verifier, result, body)
}

// verdict has verifier judge the current evidence of task.
func (e *feedEnv) verdict(task, verifier, result, body string) {
	e.t.Helper()
	e.ok(verifier, "verdict", "--evidence", itoa(e.state().Tasks[task].Evidence.ID), "--result", result,
		"--file", write(e.t, e.tmp, "verdict.md", body), "--log", "logs/review.log")
}

// work takes task from assigned to verified through member and verifier.
func (e *feedEnv) work(task, member, verifier, content string) {
	e.t.Helper()
	e.ok(member, "task", "start", "--task", task)
	e.commitWork(member, content)
	e.evidence(member, task)
	e.review(task, verifier, "pass", "looks good")
}

// mon writes an event the way the Monitor does, for a state a scripted terminal would be overkill for.
func (e *feedEnv) mon(typ string, data any) {
	e.t.Helper()
	store, err := board.Open(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := store.Append(board.Request{RequestID: fmt.Sprintf("%s-test:%s:%d", e.t.Name(), typ, time.Now().UnixNano()), From: board.ActorMonitor, Type: typ, Data: raw}); err != nil {
		e.t.Fatalf("monitor %s: %v", typ, err)
	}
}

// delivery returns the id of the one delivery to member that is in state.
func (e *feedEnv) delivery(member, state string) int64 {
	e.t.Helper()
	var found []int64
	for _, d := range e.state().Deliveries {
		if d.Member == member && d.State == state {
			found = append(found, d.ID)
		}
	}
	if len(found) != 1 {
		e.t.Fatalf("%s has %d %s deliveries, want 1", member, len(found), state)
	}
	return found[0]
}

// ack has member acknowledge what the Monitor sent it, as a member does once it read it.
func (e *feedEnv) ack(member string) {
	e.t.Helper()
	for _, d := range e.state().MemberDeliveries(member) {
		if d.State == board.DeliverySent {
			e.ok(member, "ack", "--delivery", itoa(d.ID))
		}
	}
}

// held is the newest delivery to member that the Monitor has not sent. The
// Monitor derives a delivery a moment after the event, so it is waited for.
func (e *feedEnv) held(member string) int64 {
	e.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var id int64
		for _, d := range e.state().MemberDeliveries(member) {
			if d.State == board.DeliveryPending && d.ID > id {
				id = d.ID
			}
		}
		if id > 0 {
			return id
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s has no pending delivery", member)
		}
	}
}

func eventID(out string) int64 {
	var res struct {
		EventID int64 `json:"event_id"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.EventID == 0 {
		panic(fmt.Sprintf("output %q", out))
	}
	return res.EventID
}

// open starts reading the board the way the Monitor window does and returns what it printed.
func (e *feedEnv) open() string {
	e.t.Helper()
	store, err := board.Open(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	e.out.Reset()
	e.f = newFeed(&e.out, store, time.UTC)
	e.f.now = func() time.Time { return e.t0 }
	if err := e.f.start(); err != nil {
		e.t.Fatal(err)
	}
	out := e.out.String()
	e.safe(out)
	e.seen.WriteString(out)
	return out
}

// flush reads what was committed since the last read and returns what the window printed.
func (e *feedEnv) flush() string {
	e.t.Helper()
	e.out.Reset()
	if err := e.f.flush(); err != nil {
		e.t.Fatal(err)
	}
	out := e.out.String()
	e.safe(out)
	e.seen.WriteString(out)
	return out
}

// safe fails when the window printed a control character or a line wider than the window allows.
func (e *feedEnv) safe(out string) {
	e.t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if i := strings.IndexFunc(line, unicode.IsControl); i >= 0 {
			e.t.Fatalf("line keeps control character %q: %q", line[i], line)
		}
		if w := uniseg.StringWidth(line); w > feedWidth {
			e.t.Fatalf("line is %d cells wide, want at most %d: %q", w, feedWidth, line)
		}
	}
}

// squash reads runs of spaces as one, so an expectation names what the window
// said and in which order rather than how it was padded.
func squash(out string) string {
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	return strings.Join(lines, "\n")
}

// want checks that the window said each of wants.
func (e *feedEnv) want(out string, wants ...string) {
	e.t.Helper()
	for _, want := range wants {
		if !strings.Contains(squash(out), want) {
			e.t.Fatalf("window lacks %q:\n%s", want, out)
		}
	}
}

// lack checks that the window said none of wants.
func (e *feedEnv) lack(out string, wants ...string) {
	e.t.Helper()
	for _, want := range wants {
		if strings.Contains(squash(out), want) {
			e.t.Fatalf("window has %q:\n%s", want, out)
		}
	}
}

// order checks that the window said wants one after the other.
func (e *feedEnv) order(out string, wants ...string) {
	e.t.Helper()
	got := squash(out)
	at := 0
	for _, want := range wants {
		i := strings.Index(got[at:], want)
		if i < 0 {
			e.t.Fatalf("window lacks %q in order:\n%s", want, out)
		}
		at += i + len(want)
	}
}

// aligned checks that the state of every task line in out starts in the same column.
func (e *feedEnv) aligned(out string) {
	e.t.Helper()
	lines := taskLines(out)
	if len(lines) < 2 {
		e.t.Fatalf("need two task lines to align:\n%s", out)
	}
	for _, line := range lines {
		off, width := splitCells(line, 46)
		if width != 46 || taskState(line[off:]) == "" {
			e.t.Fatalf("task line does not start its state in column 46: %q", line)
		}
	}
}

// splitCells returns where the cell-th column of line begins, and how many cells precede it.
func splitCells(line string, cell int) (int, int) {
	rest, state, width := line, -1, 0
	for rest != "" && width < cell {
		var w int
		_, rest, w, state = uniseg.FirstGraphemeClusterInString(rest, state)
		width += w
	}
	return len(line) - len(rest), width
}

// taskLines returns the task lines in out. A task line is indented, and the six cells of its id end in the padding before its scope.
func taskLines(out string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if len(line) > 10 && line[0] == ' ' && line[8] == ' ' && line[9] == ' ' {
			lines = append(lines, line)
		}
	}
	return lines
}

// taskState reads the label a task line starts its state with.
func taskState(rest string) string {
	for state, label := range stateLabels {
		if strings.HasPrefix(rest, label) {
			return state
		}
	}
	return ""
}

// blocks returns the headlines of the summary blocks in out.
func blocks(out string) []string {
	var found []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "── ") {
			found = append(found, line)
		}
	}
	return found
}

var afterHint = regexp.MustCompile(`swarm board --after (\d+)`)

// TestMonitorFeedProgress follows a swarm from its first assignment to delivery and
// reads the window after every step: who has each task, what it waits for and
// how far the swarm is.
func TestMonitorFeedProgress(t *testing.T) {
	e := newFeedEnv(t, "slug helpers")
	e.create("T1", "给 slug 加校验与去重，并在重复时报错")
	e.create("T2", "slug helpers 的单元测试", "T1")
	e.create("T0", "验收矩阵的自动化测试")
	e.ok("coordinator", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	e.startMember("w1", "worker", "droid")
	e.startMember("v1", "verifier", "codex")

	// The window opens with the state of the board and its most recent key events.
	out := e.open()
	e.order(out,
		"swarm s1 Goal slug helpers",
		"── 15:04:05 Integrated 0/3 · Work 1 · Phase Active ──",
		"Tasks",
		"T1 给 slug 加校验与去重… Assigned w1·droid",
		"T0 验收矩阵的自动化测试 Ready",
		"T2 slug helpers 的单元测试 Pending Waiting for T1 to integrate",
		"Recent key events",
		"coordinator assign T1 Assigned to w1 (droid… · T1 Ready→Assigned · Phase Planning→Active",
		"coordinator member_register Registered v1 (verifier, codex) generation 1",
		"—— Live · all events: swarm board --after N ——")
	e.aligned(out)

	// The worker starts, and the evidence it submits waits for a verifier.
	e.ok("w1", "task", "start", "--task", "T1")
	e.commitWork("w1", "package src\n\nfunc A() {}\n")
	e.evidence("w1", "T1")
	out = e.flush()
	e.order(out,
		"w1 task_start T1 Started work · T1 Assigned→Running",
		"w1 evidence T1 Submitted evidence @",
		"· T1 Running→To review",
		"── 15:04:05 Integrated 0/3 · Review 1 · Phase Active ──",
		"T1 给 slug 加校验与去重… To review Review queue",
		"T0 验收矩阵的自动化测试 Ready")
	e.lack(out, "w1·droid")

	// A verifier has the task while the review is open.
	e.ok("coordinator", "review", "assign", "--task", "T1", "--verifier", "v1")
	e.ok("v1", "review", "start", "--task", "T1")
	out = e.flush()
	e.order(out,
		"coordinator review_assign T1 Review assigned to v1",
		"v1 review_start T1 Started review · T1 To review→Reviewing",
		"── ",
		"T1 给 slug 加校验与去重… Reviewing v1·codex")
	e.aligned(out)

	// A verdict that asks for changes names the worker again and counts the rework.
	e.verdict("T1", "v1", "changes", "TestSlug fails on empty input")
	out = e.flush()
	e.order(out,
		"v1 verdict T1 Requested changes: TestSlug fails on empty input · T1 Reviewing→Rework",
		"── 15:04:05 Integrated 0/3 · Work 1 · Phase Active ──",
		"T1 给 slug 加校验与去重… Rework w1·droid · Rework 1/3")

	// The Monitor sends the task straight back, which is one key event among its plumbing.
	e.ok("monitor", "monitor", "--once")
	out = e.flush()
	e.order(out,
		"core assign T1 Assigned to w1 (droid) @",
		": automatic rework · T1 Rework→Assigned",
		"── ",
		"T1 给 slug 加校验与去重… Assigned w1·droid")
	e.lack(out, "Rework 1/3", "delivery_", "ack ")

	e.ok("w1", "task", "start", "--task", "T1")
	e.commitWork("w1", "package src\n\nfunc A() { _ = 0 }\n")
	e.evidence("w1", "T1")
	e.review("T1", "v1", "pass", "looks good")
	out = e.flush()
	e.order(out,
		"v1 verdict T1 Review passed @",
		"· T1 Reviewing→To merge",
		"── 15:04:05 Integrated 0/3 · Phase Active ──",
		"T1 给 slug 加校验与去重… To merge",
		"T0 验收矩阵的自动化测试 Ready")

	// An integration counts, and lets the task that waited for it be assigned.
	e.ok("coordinator", "integrate", "--task", "T1")
	out = e.flush()
	e.order(out,
		"coordinator integration T1 Integrated",
		"· T1 To merge→Integrated · T2 Pending→Ready",
		"── 15:04:05 Integrated 1/3 · Phase Active ──",
		"Tasks",
		"T0 验收矩阵的自动化测试 Ready",
		"T2 slug helpers 的单元测试 Ready",
		"Integrated T1")
	e.lack(out, "T1 给 slug")

	e.ok("coordinator", "cancel", "--task", "T0", "--reason", "superseded")
	out = e.flush()
	e.order(out,
		"coordinator cancel T0 Cancelled: superseded · T0 Ready→Cancelled",
		"── ",
		"Tasks",
		"T2 slug helpers 的单元测试 Ready",
		"Integrated T1 · Cancelled T0")

	e.ok("coordinator", "assign", "--task", "T2", "--worker", "w1", "--agent", "droid", "--base", "integration")
	e.work("T2", "w1", "v1", "package src\n\nfunc B() {}\n")
	e.ok("coordinator", "integrate", "--task", "T2")
	out = e.flush()
	e.order(out,
		"coordinator integration T2 Integrated @",
		"· T2 To merge→Integrated",
		"── 15:04:05 Integrated 2/3 · Phase Active ──",
		"Tasks",
		"Integrated T1 T2 · Cancelled T0")

	// The gate hands the commit to the user, with the command that approves it.
	e.ok("coordinator", "gate")
	gate := e.state().Swarm.Gate.Commit
	out = e.flush()
	e.order(out,
		"coordinator gate Gate passed @"+gate[:7]+"; awaiting user… · Phase Active→Awaiting approval",
		"── 15:04:05 Integrated 2/3 · Attention 1 · Phase Awaiting approval ──",
		"Tasks",
		"Integrated T1 T2 · Cancelled T0",
		"Attention",
		"Gate commit "+gate[:12]+" needs approval → SWARM_MEMBER=user swarm approve --commit "+gate[:12])
	e.lack(out, "Work ", "Review ")

	// The user's approval leaves nothing for a person to do: the commit now
	// waits for the coordinator to deliver it. Both run what the window names,
	// with the commit as short as it is shown.
	e.ok("user", "approve", "--commit", gate[:feedCommit])
	out = e.flush()
	e.order(out,
		"user approve User approved delivery @",
		"── 15:04:05 Integrated 2/3 · Phase Approved for delivery ──",
		"Commit "+gate[:12]+" ready to deliver; Coordinator can run swarm merge --commit "+gate[:12])
	e.lack(out, "Attention", "needs approval")

	// A Monitor opened in the meantime reads the same, and stays quiet.
	out = e.open()
	e.order(out,
		"── 15:04:05 Integrated 2/3 · Phase Approved for delivery ──",
		"Commit "+gate[:12]+" ready to deliver; Coordinator can run swarm merge --commit "+gate[:12])
	e.lack(out, "Attention", "Gate commit")
	if got := e.flush(); got != "" {
		t.Fatalf("a tick without events printed %q", got)
	}

	e.ok("coordinator", "merge", "--commit", gate[:feedCommit])
	out = e.flush()
	e.order(out,
		"coordinator merged Delivered @",
		"to main",
		"· Phase Awaiting approval→Completed",
		"── 15:04:05 Integrated 2/3 · Attention 1 · Phase Completed ──",
		"Tasks",
		"Integrated T1 T2 · Cancelled T0",
		"Attention",
		"swarm Completed; windows and worktrees await cleanup → swarm teardown")
	e.lack(out, "ready to deliver")

	// The teardown reclaims them, and with it goes the last thing to handle.
	e.ok("coordinator", "teardown")
	e.order(e.flush(), "coordinator teardown Reclaimed resources", "── 15:04:05 Integrated 2/3 · Phase Completed ──")
	e.lack(e.flush(), "Attention", "await cleanup")
}

// TestMonitorFeedActions reads the window while things pile up that only a
// person can move on, and while lists grow past what one block shows.
func TestMonitorFeedActions(t *testing.T) {
	e := newFeedEnv(t, "actions")
	e.create("T1", "解析 CSV 表头")
	e.create("T2", "导出 CSV", "T1")
	e.create("T3", "文档")
	e.ok("coordinator", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	e.startMember("w1", "worker", "droid")
	e.startMember("v1", "verifier", "codex")
	e.open()
	e.ok("w1", "task", "start", "--task", "T1")
	e.flush()
	e.idle("v1")

	// A member waiting for permission is listed with the task it holds, and marked on that task's line.
	out := e.observe("w1", runtime.WaitingPermission)
	e.order(out,
		"monitor runtime_state w1 → waiting_permission",
		"── 15:04:05 Integrated 0/3 · Work 1 · Attention 1 · Phase Active ──",
		"T1 解析 CSV 表头 Running w1·droid (Permission needed)",
		"Attention",
		"w1 Waiting for permission (T1 Running) → Approve in the w1 terminal")

	// A member whose program exited is given its task, or started again. The
	// window names the member start with the role and the agent the CLI asks for.
	out = e.observe("w1", runtime.Exited)
	e.order(out,
		"monitor runtime_state w1 → exited",
		"w1·droid (Exited)",
		"w1 Exited (T1 Running) → swarm handoff --task T1 (choose a new worker)",
		"or Close window, then swarm member start --member w1 --role worker --agent droid")
	e.lack(out, "Waiting for permission")

	out = e.observe("w1", runtime.Unknown)
	e.order(out,
		"monitor runtime_state w1 → unknown",
		"w1 Runtime state unknown (T1 Running) → Check the Rex window for w1")

	// A dispatch that was interrupted is uncertain: only someone who looked at the
	// terminal may send it again. The pointer waits because w1 cannot be woken.
	e.ok("coordinator", "post", "--body-file", write(t, e.tmp, "w1.md", "the header row is quoted"), "--to", "w1")
	e.ok("monitor", "monitor", "--once")
	pending := e.delivery("w1", board.DeliveryPending)
	e.mon("delivery_dispatch", map[string]any{"delivery_id": pending, "generation": 1})
	e.ok("monitor", "monitor", "--once")
	out = e.flush()
	e.order(out,
		"monitor delivery_send Delivery "+itoa(pending)+" to w1 uncertain; inspect the terminal: dispatch was…",
		"Delivery "+itoa(pending)+" to w1 uncertain… → Inspect w1 terminal, then swarm delivery retry --delivery "+itoa(pending))

	// A pointer the member never acknowledged times out without being sent again.
	e.ok("coordinator", "post", "--body-file", write(t, e.tmp, "note.md", "check the header row"), "--to", "v1")
	e.ok("monitor", "monitor", "--once")
	e.ok("monitor", "monitor", "--once", "--ack-timeout", "1ns")
	sent := e.delivery("v1", board.DeliverySent)
	out = e.flush()
	e.order(out,
		"monitor delivery_timeout Delivery "+itoa(sent)+" to v1 unacknowledged",
		"Delivery "+itoa(sent)+" to v1 unacknowledged → Inspect v1 terminal, then swarm delivery retry --delivery "+itoa(sent))
	e.lack(out, "delivery_create", "delivery_dispatch", "Woke v1")

	// A member that was stopped keeps its task until someone hands it on or starts it again.
	e.ok("coordinator", "member", "stop", "--member", "w1", "--reason", "crashed")
	out = e.flush()
	e.order(out,
		"coordinator member_stop Stopped w1: crashed",
		"w1 Stopped (T1 Running) → swarm handoff --task T1 (choose a new worker)",
		"or Close window, then swarm member start --member w1 --role worker --agent droid")

	// Blocked and failed tasks say why. A long reason with terminal escapes stays one plain, short line.
	reason := strings.Repeat("等待 fixture 修复，", 12) + "\x1b[31m\r下一行"
	e.ok("coordinator", "block", "--task", "T3", "--reason", reason)
	e.ok("coordinator", "fail", "--task", "T2", "--reason", "superseded by T9")
	out = e.flush()
	e.order(out,
		"coordinator block T3 Blocked: 等待 fixture 修复，等待 fixture 修复… · T3 Ready→Blocked",
		"coordinator fail T2 Failed: superseded by T9 · T2 Pending→Failed",
		"── 15:04:05 Integrated 0/3 · Work 1 · Blocked 1 · Attention 5 · Phase Active ──",
		"Tasks",
		"T3 文档 Blocked 等待 fixture 修复，等待 fixture 修复，等待…",
		"T1 解析 CSV 表头 Running w1·droid (Stopped)",
		"Failed T2",
		"Attention",
		"w1 Stopped (T1 Running)",
		"Delivery "+itoa(pending)+" to w1 uncertain… → Inspect w1 terminal, then swarm delivery retry --delivery "+itoa(pending),
		"Delivery "+itoa(sent)+" to v1 unacknowledged → Inspect v1 terminal, then swarm delivery retry --delivery "+itoa(sent),
		"T3 blocked: 等待 fixture 修复，等待 fixture 修复… → swarm resume --task T3, or handoff / cancel",
		"T2 failed: superseded by T9 → Use swarm task create for a replacement if needed")

	e.ok("coordinator", "stop")
	out = e.flush()
	e.order(out, "coordinator stop Stopped scheduling", "── 15:04:05 Integrated 0/3", "· Scheduling off ──")

	// Past what one block lists, the rest of a list is counted.
	for i := 10; i <= 20; i++ {
		e.create(fmt.Sprintf("T%d", i), "filler")
	}
	for i := 10; i <= 13; i++ {
		e.ok("coordinator", "block", "--task", fmt.Sprintf("T%d", i), "--reason", "queued")
	}
	out = e.flush()
	e.order(out, "── 15:04:05 Integrated 0/14 · Work 1 · Blocked 5 · Attention 9 · Phase Active · Scheduling off ──", "Tasks")
	if got, want := len(taskLines(out)), feedTasks; got != want {
		t.Fatalf("summary lists %d tasks, want %d:\n%s", got, want, out)
	}
	e.order(out,
		"… 3 more open tasks: Ready 3",
		"Failed T2",
		"Attention",
		"w1 Stopped (T1 Running)",
		"T10 blocked: queued",
		"T13 blocked: queued",
		"T3 blocked: 等待 fixture 修复",
		"… 1 more items; see swarm status")
	e.aligned(out)

	// What the window names to send again, and to take a task on, runs as it is read.
	for _, id := range []int64{pending, sent} {
		lead := "swarm delivery retry --delivery " + itoa(id)
		if cmd := shownCommand(out, lead); cmd != lead {
			t.Fatalf("the window names %q, want %q", cmd, lead)
		}
		e.ok("user", "delivery", "retry", "--delivery", itoa(id))
	}
	if cmd := shownCommand(out, "swarm resume --task T3"); cmd != "swarm resume --task T3, or handoff / cancel" {
		t.Fatalf("the window names %q", cmd)
	}
	e.ok("coordinator", "resume", "--task", "T3")
	out = e.flush()
	e.lack(out, "uncertain", "unacknowledged", "T3 blocked: ")
}

func TestSnippet(t *testing.T) {
	cases := []struct {
		scope string
		want  string
	}{
		{"src", "src"},
		// A brief that opens with the owner starts after it: the owner is on the line already.
		{"负责人 w1 / claude-glm。用户反馈原面板内容繁杂，决定直接在已存在的 Rex Monitor 窗口中看进度。", "用户反馈原面板内容繁杂…"},
		{"负责人 droid-flash / w3，从 e341e381 的实现收尾。新增只读数据读取。", "从 e341e381 的实现收尾"},
		{"新增 swarm stop 与 swarm teardown（TDD §8.4、§13.3、A12）。1) 先停下。", "新增 swarm stop 与 swarm teardown…"},
		{"验收矩阵 A01–A13 的自动化测试（TDD §17.1）。", "验收矩阵 A01–A13 的自动化测试…"},
		{"\x1b[31mred\x1b[0m\ttext\r\nsecond line", "red text"},
	}
	for _, c := range cases {
		if got := snippet(c.scope, feedScopeCells); got != c.want {
			t.Errorf("snippet(%q) = %q, want %q", c.scope, got, c.want)
		}
	}
	if got := snippet("负责人 w1 / x。", feedScopeCells); got != "" {
		t.Errorf("a scope that only names the owner gives %q", got)
	}
}

func TestClipAndPad(t *testing.T) {
	for _, c := range []struct {
		text string
		max  int
		want string
	}{
		{"abc", 5, "abc"},
		{"abcdef", 5, "abcd…"},
		// A word is left whole when the cut would split it, a clause in Chinese is not.
		{"派给 w2（droid）@e80d56e", 14, "派给 w2…"},
		{"派给 w2（droid）@e80d56e", 16, "派给 w2（droid…"},
		{"等待 fixture 修复，等待", 9, "等待…"},
		{"投递 14 给 w1 结果不确定，需要人工查看终端：dispatch was interrupted", 52, "投递 14 给 w1 结果不确定，需要人工查看终端…"},
		{"为监控窗口加有界摘要并在变化时刷新", 20, "为监控窗口加有界摘…"},
		{"\x1b[31mred\x1b[0m\r\nnext", 20, "red"},
	} {
		if got := clip(c.text, c.max); got != c.want {
			t.Errorf("clip(%q, %d) = %q, want %q", c.text, c.max, got, c.want)
		}
	}
	// A character that takes a grapheme cluster is never cut in half.
	if got := clip("👍🏽👍🏽👍🏽", 5); got != "👍🏽👍🏽…" {
		t.Errorf("clip splits a cluster: %q", got)
	}
	for _, c := range []struct {
		text  string
		width int
		want  string
	}{
		{"已派", 6, "已派  "},
		{"w1", 6, "w1    "},
		{"执行中", 6, "执行中"},
		{"too wide", 4, "too wide"},
	} {
		if got := pad(c.text, c.width); got != c.want {
			t.Errorf("pad(%q, %d) = %q, want %q", c.text, c.width, got, c.want)
		}
	}
}

// TestMonitorFeedLongGoal reads the first line of the window when the goal is
// longer than a line: the whole line keeps to the width of the window.
func TestMonitorFeedLongGoal(t *testing.T) {
	e := newFeedEnv(t, strings.Repeat("深入调研任务", 30))
	e.create("T1", "src")
	first, _, _ := strings.Cut(e.open(), "\n")
	if want := "swarm s1  Goal " + strings.Repeat("深入调研任务", 7) + "…"; first != want {
		t.Errorf("first line is %q, want %q", first, want)
	}
}

// TestMonitorFeedVerifierDown reads the window when the verifier of a task
// under review cannot go on: the step it names is the one the CLI takes for a
// review, which is not the handoff of a worker, and the member start it names
// runs as it is read.
func TestMonitorFeedVerifierDown(t *testing.T) {
	e := newFeedEnv(t, "review")
	e.create("T1", "解析 CSV 表头")
	e.ok("coordinator", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	e.startMember("w1", "worker", "droid")
	e.startMember("v1", "verifier", "codex")
	e.startMember("v2", "verifier", "codex")
	e.open()
	e.ok("w1", "task", "start", "--task", "T1")
	e.commitWork("w1", "package src\n\nfunc A() {}\n")
	e.evidence("w1", "T1")

	// The verifier's program exits in the middle of the review.
	e.ok("coordinator", "review", "assign", "--task", "T1", "--verifier", "v1")
	e.ok("v1", "review", "start", "--task", "T1")
	out := e.observe("v1", runtime.Exited)
	e.order(out,
		"monitor runtime_state v1 → exited",
		"T1 解析 CSV 表头 Reviewing v1·codex (Exited)",
		"v1 Exited (T1 Reviewing) → swarm review handoff --task T1 --reason R",
		"or Close window, then swarm member start --member v1 --role verifier --agent codex")
	e.lack(out, "swarm handoff")

	// What the window names is what the CLI takes. The handoff of a worker is not.
	code, _, eout := e.run("coordinator", "handoff", "--task", "T1", "--worker", "w2", "--agent", "droid", "--base", "HEAD")
	if code == 0 || !strings.Contains(eout, "STATE_CONFLICT") {
		t.Fatalf("handoff of a task under review: exit %d, want STATE_CONFLICT: %s", code, eout)
	}
	e.ok("coordinator", "review", "handoff", "--task", "T1", "--reason", "verifier exited")
	e.order(e.flush(), "coordinator review_handoff T1 Review handed off: verifier… · T1 Reviewing→To review")

	// A verifier that was stopped has the same two ways on. Once its window is
	// closed, the member start the window names is what starts it again.
	e.ok("coordinator", "review", "assign", "--task", "T1", "--verifier", "v1")
	e.ok("v1", "review", "start", "--task", "T1")
	e.ok("coordinator", "member", "stop", "--member", "v1", "--reason", "crashed")
	out = e.flush()
	e.order(out,
		"coordinator member_stop Stopped v1: crashed",
		"v1 Stopped (T1 Reviewing) → swarm review handoff --task T1 --reason R",
		"or Close window, then swarm member start --member v1 --role verifier --agent codex")
	if code, eout := e.restart(out, "v1"); code != 0 {
		t.Fatalf("member start of a stopped verifier as the window names it: exit %d: %s", code, eout)
	}
	if v1 := e.state().Members["v1"]; v1.Generation != 2 || v1.Stopped {
		t.Fatalf("after the member start the window names, v1 is generation %d and stopped %t: want 2 and false", v1.Generation, v1.Stopped)
	}
	e.ok("coordinator", "review", "handoff", "--task", "T1", "--reason", "v1 was stopped")
	e.flush()

	// A review that is blocked on its verifier's question cannot be handed on
	// until the question is answered: starting the verifier again is the way,
	// and it is the member start with the role and the agent the CLI asks for.
	e.ok("coordinator", "review", "assign", "--task", "T1", "--verifier", "v2")
	e.ok("v2", "review", "start", "--task", "T1")
	question := eventID(e.ok("v2", "--json", "question", "--task", "T1", "--blocking",
		"--body-file", write(t, e.tmp, "q.md", "which fixture?")))
	out = e.observe("v2", runtime.Exited)
	e.order(out,
		"v2 question T1 Blocking question: which fixture? · T1 Reviewing→Blocked",
		"Attention 2",
		"Question #"+itoa(question)+" T1/v2 “which fixture?” → swarm answer --question "+itoa(question)+" --body-file FILE",
		"v2 Exited → Close window, then swarm member start --member v2 --role verifier --agent codex")
	e.lack(out, "review handoff")
	if code, _, eout := e.run("coordinator", "review", "handoff", "--task", "T1", "--reason", "verifier exited"); code == 0 || !strings.Contains(eout, "STATE_CONFLICT") {
		t.Fatalf("review handoff of a blocked review: exit %d, want STATE_CONFLICT: %s", code, eout)
	}
	if code, eout := e.restart(out, "v2"); code != 0 {
		t.Fatalf("member start of the verifier of a blocked review as the window names it: exit %d: %s", code, eout)
	}
	if t1 := e.state().Tasks["T1"]; t1.State != board.Blocked || t1.Review.Verifier != "v2" {
		t.Fatalf("after v2 started again, T1 is %s with verifier %q: want blocked with v2", t1.State, t1.Review.Verifier)
	}
	e.flush()
	t.Logf("monitor window:\n%s", e.seen.String())
}

// TestMonitorFeedHandoffLimit reads the window when the worker of a task that
// changed hands as often as allowed cannot go on: the task stays with it, so
// the way on is to start it again.
func TestMonitorFeedHandoffLimit(t *testing.T) {
	e := newFeedEnv(t, "handoffs")
	e.create("T1", "src")
	e.ok("coordinator", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	e.ok("coordinator", "member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	e.open()
	worker := "w1"
	for _, next := range []string{"w2", "w3"} {
		e.ok("coordinator", "member", "stop", "--member", worker, "--reason", "out of quota")
		e.ok("coordinator", "handoff", "--task", "T1", "--worker", next, "--agent", "droid", "--base", "HEAD")
		e.ok("coordinator", "member", "start", "--member", next, "--role", "worker", "--agent", "droid")
		e.flush()
		worker = next
	}

	// The program of the last worker exits. The task stays with it, and the
	// member start the window names is what starts it again once its window is closed.
	out := e.observe("w3", runtime.Exited)
	e.order(out,
		"monitor runtime_state w3 → exited",
		"w3 Exited → Close window, then swarm member start --member w3 --role worker --agent droid")
	e.lack(out, "handoff --task T1")
	if code, _, eout := e.run("coordinator", "handoff", "--task", "T1", "--worker", "w4", "--agent", "droid", "--base", "HEAD"); code == 0 || !strings.Contains(eout, "STATE_CONFLICT") {
		t.Fatalf("handoff past the limit: exit %d, want STATE_CONFLICT: %s", code, eout)
	}
	if code, eout := e.restart(out, "w3"); code != 0 {
		t.Fatalf("member start as the window names it: exit %d: %s", code, eout)
	}
	if w3 := e.state().Members["w3"]; w3.Generation != 2 {
		t.Fatalf("after the member start the window names, w3 is at generation %d, want 2", w3.Generation)
	}
}

// TestMonitorFeedCoordinatorDown reads the window when the coordinator itself
// cannot take part: nothing moves until someone sees to its terminal, or
// starts it again.
func TestMonitorFeedCoordinatorDown(t *testing.T) {
	e := newFeedEnv(t, "coordinator")
	e.create("T1", "src")
	e.ok("coordinator", "member", "start", "--member", "coordinator", "--role", "coordinator", "--agent", "droid")
	e.open()
	out := e.observe("coordinator", runtime.WaitingPermission)
	e.order(out,
		"monitor runtime_state coordinator → waiting_permission",
		"Attention 1",
		"coordinator Waiting for permission → Approve in the coordinator terminal")

	// With its program gone, the command that starts it again is too long to
	// stand beside what it is about: what to do first stays on the item line,
	// and the command takes a line of its own, whole.
	out = e.observe("coordinator", runtime.Exited)
	e.order(out,
		"monitor runtime_state coordinator → exited",
		"coordinator Exited → Close window, then",
		"swarm member start --member coordinator --role coordinator --agent droid")
	if code, eout := e.restart(out, "coordinator"); code != 0 {
		t.Fatalf("member start as the window names it: exit %d: %s", code, eout)
	}
	if c := e.state().Members["coordinator"]; c.Generation != 2 {
		t.Fatalf("after the member start the window names, the coordinator is at generation %d, want 2", c.Generation)
	}
	t.Logf("monitor window:\n%s", e.seen.String())
}

// TestMonitorFeedWaitingMember reads the window when a member that holds no
// task cannot take what was sent to it: the note waits with the Monitor, and
// the window says what lets it through.
func TestMonitorFeedWaitingMember(t *testing.T) {
	e := newFeedEnv(t, "waiting")
	e.create("T1", "解析 CSV 表头")
	e.startMember("v1", "verifier", "codex")
	e.open()

	// A verifier between reviews waits for a permission, so the note to it is not typed.
	e.ok("coordinator", "post", "--body-file", write(t, e.tmp, "v1.md", "confirm your account"), "--to", "v1")
	out := e.observe("v1", runtime.WaitingPermission)
	e.order(out,
		"coordinator note Note → v1: confirm your account",
		"monitor runtime_state v1 → waiting_permission",
		"Attention 1",
		"v1 Waiting for permission (1 pending) → Approve in the v1 terminal")
	e.lack(out, "delivery_create", "delivery_dispatch")
	// A window opened in the meantime reads the same.
	e.order(e.open(), "v1 Waiting for permission (1 pending) → Approve in the v1 terminal")

	// Once the permission was given, the Monitor types the note and nothing waits for a person.
	e.idle("v1")
	e.ok("monitor", "monitor", "--once")
	e.lack(e.flush(), "Waiting for permission", "pending")

	// A worker whose program exited with a note on the way holds no task to be
	// started for: the window says that it takes one, and the member start it
	// names then brings the note along.
	e.ok("coordinator", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	e.startMember("w1", "worker", "droid")
	e.ok("coordinator", "cancel", "--task", "T1", "--reason", "done without")
	e.observe("w1", runtime.Exited)
	e.ok("coordinator", "post", "--body-file", write(t, e.tmp, "w1.md", "check the header row again"), "--to", "w1")
	e.ok("monitor", "monitor", "--once")
	out = e.flush()
	e.order(out,
		"coordinator note Note → w1: check the header row again",
		"w1 Exited (1 pending) → Assign a task and close the window, then", "swarm member start --member w1 --role worker --agent droid")
	e.closeWindow("w1")
	if code, _, eout := e.run("coordinator", "member", "start", "--member", "w1", "--role", "worker", "--agent", "droid"); code == 0 || !strings.Contains(eout, "must hold exactly one active task") {
		t.Fatalf("member start of a worker without a task: exit %d, want a conflict about the task: %s", code, eout)
	}
	e.create("T2", "导出 CSV")
	e.ok("coordinator", "assign", "--task", "T2", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	if code, eout := e.restart(out, "w1"); code != 0 {
		t.Fatalf("member start as the window names it, with a task assigned: exit %d: %s", code, eout)
	}
	if d := e.state().Deliveries[e.delivery("w1", board.DeliveryPending)]; d.Generation != 2 {
		t.Fatalf("the note waits for generation %d of w1, want the one just started", d.Generation)
	}
	e.flush()
	t.Logf("monitor window:\n%s", e.seen.String())
}

// TestMonitorFeedLongMember reads the window when a member has a long name.
// The command that starts it again is longer than what stands beside what it
// is about: what to do first stays on the item line, and the command takes a
// line of its own, whole, so that it runs as it is read.
func TestMonitorFeedLongMember(t *testing.T) {
	e := newFeedEnv(t, "long names")
	e.create("T1", "解析 CSV 表头")
	e.ok("coordinator", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	e.startMember("w1", "worker", "droid")
	const east = "verifier-payments-api-east"
	e.startMember(east, "verifier", "codex")
	e.open()
	e.ok("w1", "task", "start", "--task", "T1")
	e.commitWork("w1", "package src\n\nfunc A() {}\n")
	e.evidence("w1", "T1")

	// In the middle of a review the task can change hands, or the verifier start again.
	e.ok("coordinator", "review", "assign", "--task", "T1", "--verifier", east)
	e.ok(east, "review", "start", "--task", "T1")
	out := e.observe(east, runtime.Exited)
	e.order(out,
		east+" Exited (T1 Reviewing) → swarm review handoff --task T1 --reason R",
		"or Close window, then",
		"swarm member start --member "+east+" --role verifier --agent codex")

	// A review blocked on its verifier's question leaves starting the verifier
	// again as the only way, and the window names the command whole.
	e.ok("coordinator", "review", "handoff", "--task", "T1", "--reason", "verifier exited")
	e.ok("coordinator", "review", "assign", "--task", "T1", "--verifier", east)
	e.ok(east, "review", "start", "--task", "T1")
	question := eventID(e.ok(east, "--json", "question", "--task", "T1", "--blocking",
		"--body-file", write(t, e.tmp, "q.md", "which fixture?")))
	out = e.observe(east, runtime.Exited)
	e.order(out,
		"swarm answer --question "+itoa(question)+" --body-file FILE",
		east+" Exited (T1 Blocked) → Close window, then",
		"swarm member start --member "+east+" --role verifier --agent codex")
	e.lack(out, "--agent…", "swarm member start --member "+east+" --role verifier --agent codex，")
	if code, eout := e.restart(out, east); code != 0 {
		t.Fatalf("member start as the window names it: exit %d: %s", code, eout)
	}
	if v := e.state().Members[east]; v.Generation != 2 {
		t.Fatalf("after the member start the window names, %s is at generation %d, want 2", east, v.Generation)
	}
	e.flush()
	t.Logf("monitor window:\n%s", e.seen.String())
}

// TestMonitorFeedWidestMember reads the window when a member has the longest
// name the board takes: the command that starts it again is broken between its
// arguments, and the lines run as the one command.
func TestMonitorFeedWidestMember(t *testing.T) {
	const (
		review = "verifier-payments-api-east-secondary-review-instance-00000000001"
		porter = "worker-payments-api-east-secondary-migration-instance-0000000001"
	)
	e := newFeedEnv(t, "widest names")
	e.create("T1", "解析 CSV 表头")
	e.ok("coordinator", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	e.startMember("w1", "worker", "droid")
	e.startMember(review, "verifier", "codex")
	e.open()
	e.ok("w1", "task", "start", "--task", "T1")
	e.commitWork("w1", "package src\n\nfunc A() {}\n")
	e.evidence("w1", "T1")

	// The verifier of a blocked review exits.
	e.ok("coordinator", "review", "assign", "--task", "T1", "--verifier", review)
	e.ok(review, "review", "start", "--task", "T1")
	e.ok(review, "--json", "question", "--task", "T1", "--blocking", "--body-file", write(t, e.tmp, "q.md", "which fixture?"))
	out := e.observe(review, runtime.Exited)
	e.order(out,
		review+" Exited → Close window, then",
		"swarm member start --member "+review+" \\",
		"--role verifier --agent codex")
	if code, eout := e.restart(out, review); code != 0 {
		t.Fatalf("member start as the window names it: exit %d: %s", code, eout)
	}
	if v := e.state().Members[review]; v.Generation != 2 {
		t.Fatalf("after the member start the window names, the verifier is at generation %d, want 2", v.Generation)
	}
	e.flush()

	// A worker between tasks exits with a note on the way: it takes a task
	// before it can be started again, and the recovery hint can take a separate line.
	e.create("T2", "导出 CSV")
	e.ok("coordinator", "assign", "--task", "T2", "--worker", porter, "--agent", "droid", "--base", "HEAD")
	e.startMember(porter, "worker", "droid")
	e.ok("coordinator", "cancel", "--task", "T2", "--reason", "done without")
	e.observe(porter, runtime.Exited)
	e.ok("coordinator", "post", "--body-file", write(t, e.tmp, "porter.md", "check the header row"), "--to", porter)
	e.ok("monitor", "monitor", "--once")
	out = e.flush()
	e.order(out,
		porter+" Exited (1 pending)",
		"→ Assign a task and close the window, then",
		"swarm member start --member "+porter+" \\",
		"--role worker --agent droid")
	e.create("T3", "导入 CSV")
	e.ok("coordinator", "assign", "--task", "T3", "--worker", porter, "--agent", "droid", "--base", "HEAD")
	if code, eout := e.restart(out, porter); code != 0 {
		t.Fatalf("member start as the window names it, with a task assigned: exit %d: %s", code, eout)
	}
	e.flush()
	t.Logf("monitor window:\n%s", e.seen.String())
}

// TestActionLines reads how a way on is laid out next to what it is about.
func TestActionLines(t *testing.T) {
	restart := way{says: "Close window, then", runs: "swarm member start --member verifier-payments-api-east --role verifier --agent codex"}
	for _, c := range []struct {
		name string
		it   action
		want string
	}{
		{"a way that fits without the parenthetical stays on the same line",
			todo("v1 Exited (T1 Blocked)", way{says: "Close window, then", runs: "swarm member start --member v1 --role verifier --agent codex"}),
			"  v1 Exited  →  Close window, then swarm member start --member v1 --role verifier --agent codex"},
		{"a command too long to stand there takes the next line, whole",
			todo("verifier-payments-api-east Exited (T1 Blocked)", restart),
			"  verifier-payments-api-east Exited (T1 Blocked)  →  Close window, then\n" +
				"    swarm member start --member verifier-payments-api-east --role verifier --agent codex"},
		{"a further way on opens under the item, and is laid out the same way",
			todo("verifier-payments-api-east Exited (T1 Reviewing)", way{runs: "swarm review handoff --task T1 --reason R"}, restart),
			"  verifier-payments-api-east Exited (T1 Reviewing)  →  swarm review handoff --task T1 --reason R\n" +
				"    or Close window, then\n" +
				"    swarm member start --member verifier-payments-api-east --role verifier --agent codex"},
	} {
		if got := strings.Join(actionLines(c.it), "\n"); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

// TestCommandLines reads how a command is laid out: on one line when it fits
// after start, else broken between its arguments, a flag with its value, with
// every line but the last ending in a backslash.
func TestCommandLines(t *testing.T) {
	if got, want := strings.Join(commandLines("swarm teardown", underArrow), "\n"), underArrow+"swarm teardown"; got != want {
		t.Errorf("a command that fits: %q, want %q", got, want)
	}
	member, agent := strings.Repeat("m", 64), strings.Repeat("a", 64)
	cmd := "swarm member start --member " + member + " --role coordinator --agent " + agent
	lines := commandLines(cmd, underCommand)
	// A shell takes the backslash at the end of a line and the indentation of
	// the next as nothing.
	joined := strings.Join(strings.Fields(strings.ReplaceAll(strings.Join(lines, " "), "\\", " ")), " ")
	if joined != cmd {
		t.Errorf("a command broken over lines reads %q, want %q", joined, cmd)
	}
	for i, line := range lines {
		if uniseg.StringWidth(line) > feedWidth {
			t.Errorf("line %d is %d cells wide: %q", i, uniseg.StringWidth(line), line)
		}
		if broke := i < len(lines)-1; broke != strings.HasSuffix(line, " \\") {
			t.Errorf("line %d ends in a backslash: %t, want %t: %q", i, strings.HasSuffix(line, " \\"), broke, line)
		}
	}
	if got, want := strings.Join(arguments("swarm member start --member v1 --role verifier --allow-pool-override --reason R"), "|"),
		"swarm|member|start|--member v1|--role verifier|--allow-pool-override|--reason R"; got != want {
		t.Errorf("arguments = %q, want %q", got, want)
	}
}
