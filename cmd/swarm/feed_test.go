package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestMonitorFeed reads the Monitor window while the board moves: what it says
// when it opens, which events get a line, and when the summary comes back.
func TestMonitorFeed(t *testing.T) {
	e := newFeedEnv(t, "slug helpers")
	e.create("T1", "src")
	e.ok("coordinator", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")

	// The window opens with the state of the board, then its most recent key events.
	out := e.open()
	e.order(out,
		"swarm s1 Goal slug helpers",
		"── 15:04:05 Integrated 0/1 · Work 1 · Phase Active ──",
		"Tasks",
		"T1 src Assigned w1·droid",
		"Recent key events",
		"#1 coordinator init Goal: slug helpers · Target branch main",
		"#2 coordinator task_create T1 Created task · T1 Ready",
		"#3 coordinator assign T1 Assigned to w1 (droid… · T1 Ready→Assigned · Phase Planning→Active",
		"—— Live · all events: swarm board --after N ——")
	if got := e.flush(); got != "" {
		t.Fatalf("a tick without events printed %q", got)
	}

	// The launch intent and registration appear in order. The settled start
	// leaves the task summary unchanged.
	e.startMember("w1", "worker", "droid")
	out = e.flush()
	e.order(out,
		"#4 coordinator member_launch Recorded launch for w1",
		"#5 coordinator member_register Registered w1 (worker, droid) generation 1")
	e.lack(out, "── ")

	// Waking a member writes runtime_state, create, dispatch and send events. They
	// move the Monitor's plumbing, so of that tick only a note gets a line.
	e.idle("w1")
	e.ok("monitor", "monitor", "--once")
	e.ok("coordinator", "post", "--body-file", write(t, e.tmp, "note.md", "rebase on T0\nsecond line"), "--to", "w1")
	out = e.flush()
	e.order(out, "coordinator note Note → w1: rebase on T0")
	e.lack(out, "runtime_state", "delivery_", "ack ", "second line", "── ")

	// The worker starts: one line for the event, then the summary it changed.
	e.ok("w1", "task", "start", "--task", "T1")
	out = e.flush()
	e.order(out,
		"w1 task_start T1 Started work · T1 Assigned→Running",
		"── 15:04:05 Integrated 0/1 · Work 1 · Phase Active ──",
		"Tasks",
		"T1 src Running w1·droid")

	// A blocking question keeps the first line of its body, plain, and is listed
	// with the command that answers it.
	question := eventID(e.ok("w1", "--json", "question", "--task", "T1", "--blocking",
		"--body-file", write(t, e.tmp, "q.md", "\x1b[31mFAIL\x1b[0m\tTestSlug\r\nwhich base?")))
	out = e.flush()
	e.order(out,
		"w1 question T1 Blocking question: FAIL TestSlug · T1 Running→Blocked",
		"── 15:04:05 Integrated 0/1 · Blocked 1 · Attention 1 · Phase Active ──",
		"Tasks",
		"T1 src Blocked Question #"+itoa(question)+" · w1·droid",
		"Attention",
		"Question #"+itoa(question)+" T1/w1 “FAIL TestSlug” → swarm answer --question "+itoa(question)+" --body-file FILE")
	e.lack(out, "which base?")

	e.ok("coordinator", "answer", "--question", itoa(question), "--body-file", write(t, e.tmp, "a.md", "use HEAD"))
	out = e.flush()
	e.order(out,
		"coordinator answer Answered question #"+itoa(question)+": use HEAD · T1 Blocked→Running",
		"── 15:04:05 Integrated 0/1 · Work 1 · Phase Active ──",
		"T1 src Running w1·droid")
	e.lack(out, "Attention", "Question #")
	if got := e.flush(); got != "" {
		t.Fatalf("a tick without events printed %q", got)
	}

	// The number the window shows is where `swarm board` picks the full events up:
	// it returns what came after it, and only that.
	board := e.ok("monitor", "board", "--after", itoa(question))
	type event struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
		Body string `json:"body"`
	}
	var events []event
	for _, line := range strings.Split(strings.TrimSpace(board), "\n") {
		var ev event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("swarm board --after %d: %v\n%s", question, err, board)
		}
		events = append(events, ev)
	}
	if len(events) != 1 || events[0].ID != question+1 || events[0].Type != "answer" || events[0].Body != "use HEAD" {
		t.Fatalf("swarm board --after %d lists %+v", question, events)
	}
}

// TestMonitorFeedBurst reads a tick that brought more key events than the
// window lists: they stay in order, the rest is pointed at, and the summary
// comes once.
func TestMonitorFeedBurst(t *testing.T) {
	e := newFeedEnv(t, "many tasks")
	e.open()
	const tasks = feedEvents + 4
	for i := 1; i <= tasks; i++ {
		e.create(fmt.Sprintf("T%02d", i), "filler")
	}
	e.ok("coordinator", "stop")
	out := e.flush()
	e.order(out,
		"task_create T01 Created task · T01 Ready",
		fmt.Sprintf("task_create T%02d Created task · T%02d Ready", feedEvents, feedEvents),
		"… 5 more key events; see swarm board --after 9",
		fmt.Sprintf("── 15:04:05 Integrated 0/%d · Phase Planning · Scheduling off ──", tasks),
		"… 2 more open tasks: Ready 2")
	if got, want := strings.Count(out, "task_create"), feedEvents; got != want {
		t.Fatalf("window lists %d key events, want %d:\n%s", got, want, out)
	}
	if got, want := len(blocks(out)), 1; got != want {
		t.Fatalf("tick printed %d summaries, want %d:\n%s", got, want, out)
	}
	// What was left out is what the pointer says to read.
	if n := strings.Count(e.ok("monitor", "board", "--after", "9"), "\n"); n != 5 {
		t.Fatalf("swarm board --after 9 lists %d events, want the 5 left out", n)
	}
	if got := e.flush(); got != "" {
		t.Fatalf("a tick without events printed %q", got)
	}
}
