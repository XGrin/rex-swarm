package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"rex-swarm/internal/board"
)

// Names formats identifiers from structured fields before they enter a description.
// The zero value uses the original IDs.
type Names struct {
	TaskLabel   func(id string) string
	MemberLabel func(role, id string) string
}

func (n Names) Task(id string) string {
	if n.TaskLabel != nil && id != "" {
		return n.TaskLabel(id)
	}
	return id
}

func (n Names) Member(role, id string) string {
	if n.MemberLabel != nil && id != "" {
		return n.MemberLabel(role, id)
	}
	return id
}

// Describe returns what an event says, in one line. s is the board as it
// stands once the event is applied: a merge names the target branch, a wake-up
// the member of its delivery, a question whether it blocks, and a registration
// the generation it gave the member. The Monitor feed prints these lines, and
// so does the Board view of the sidebar.
func Describe(ev *board.Event, s *board.State) string {
	return DescribeWithNames(ev, s, Names{})
}

func DescribeWithNames(ev *board.Event, s *board.State, names Names) string {
	var d eventData
	if len(ev.Data) > 0 {
		_ = json.Unmarshal(ev.Data, &d)
	}
	gen := 0
	if m := s.Members[d.Member]; m != nil {
		gen = m.Generation
	}
	return describe(ev, &d, s, gen, names)
}

// DescribeBatch returns the line of every event in a batch of events that
// ends at the board s: s is the board once the last event of the batch is
// applied. A reader that polls a board gets its events in such batches.
func DescribeBatch(events []board.Event, s *board.State) []string {
	out := make([]string, len(events))
	// A registration line reports the generation its event gave the member.
	// s holds the generations after the whole batch, so the registrations
	// that follow an event in the batch are counted back off.
	later := map[string]int{}
	for i := len(events) - 1; i >= 0; i-- {
		var d eventData
		if len(events[i].Data) > 0 {
			_ = json.Unmarshal(events[i].Data, &d)
		}
		gen := 0
		if m := s.Members[d.Member]; m != nil {
			gen = m.Generation - later[d.Member]
		}
		out[i] = describe(&events[i], &d, s, gen, Names{})
		if events[i].Type == "member_register" {
			later[d.Member]++
		}
	}
	return out
}

// eventData holds the data fields any event type may carry.
type eventData struct {
	Goal         string      `json:"goal"`
	TargetBranch string      `json:"target_branch"`
	Spec         *board.Spec `json:"spec"`
	Worker       string      `json:"worker"`
	Agent        string      `json:"agent"`
	BaseCommit   string      `json:"base_commit"`
	HeadCommit   string      `json:"head_commit"`
	Reason       string      `json:"reason"`
	Verifier     string      `json:"verifier"`
	Result       string      `json:"result"`
	Integration  string      `json:"integration_commit"`
	Commit       string      `json:"commit"`
	Mode         string      `json:"mode"`
	QuestionID   int64       `json:"question_id"`
	Member       string      `json:"member"`
	Role         string      `json:"role"`
	State        string      `json:"state"`
	DeliveryID   int64       `json:"delivery_id"`
	Sources      []int64     `json:"source_event_ids"`
	Target       string      `json:"target"`
}

// describe says what ev did. gen is the generation a member_register event
// gave its member; no other event type reads it.
func describe(ev *board.Event, d *eventData, s *board.State, gen int, names Names) string {
	var target string
	if s.Swarm != nil {
		target = s.Swarm.TargetBranch
	}
	deliveryMember := ""
	if del := s.Deliveries[d.DeliveryID]; del != nil {
		deliveryMember = names.Member("", del.Member)
	}
	body := ev.Body
	switch ev.Type {
	case "init":
		return fmt.Sprintf("Goal: %s · Target branch %s", d.Goal, d.TargetBranch)
	case "task_create":
		if d.Spec != nil && len(d.Spec.Deps()) > 0 {
			deps := make([]string, 0, len(d.Spec.Deps()))
			for _, id := range d.Spec.Deps() {
				deps = append(deps, names.Task(id))
			}
			return "Created task; needs " + strings.Join(deps, ",")
		}
		return "Created task"
	case "task_update":
		return "Updated task brief or limits"
	case "assign", "handoff":
		return withReason(fmt.Sprintf("Assigned to %s (%s) @%s", names.Member(board.RoleWorker, d.Worker), d.Agent, short(d.BaseCommit)), d.Reason)
	case "restart":
		return withReason("Restarted worker", d.Reason)
	case "task_start":
		return "Started work"
	case "evidence":
		return "Submitted evidence @" + short(d.HeadCommit)
	case "review_assign":
		return "Review assigned to " + names.Member(board.RoleVerifier, d.Verifier)
	case "review_start":
		return "Started review"
	case "review_handoff":
		return withReason("Review handed off", d.Reason)
	case "verdict":
		if d.Result == "pass" {
			return "Review passed @" + short(d.HeadCommit)
		}
		return withReason("Requested changes", body)
	case "integration":
		return "Integrated @" + short(d.Integration) + "; tests passed"
	case "gate":
		return "Gate passed @" + short(d.Commit) + "; awaiting user approval"
	case "approve":
		return "User approved delivery @" + short(d.Commit)
	case "merged":
		return fmt.Sprintf("Delivered @%s to %s", short(d.Commit), target)
	case "invalidate":
		return withReason("Invalidated ("+d.Mode+")", d.Reason)
	case "question":
		q := "Question"
		if f := s.Questions[ev.ID]; f != nil && f.Blocking {
			q = "Blocking question"
		}
		return withReason(q+recipients(ev.To, names), body)
	case "answer":
		return withReason(fmt.Sprintf("Answered question #%d", d.QuestionID), body)
	case "note":
		return withReason("Note"+recipients(ev.To, names), body)
	case "block":
		return withReason("Blocked", d.Reason)
	case "resume":
		return "Resumed task"
	case "cancel":
		return withReason("Cancelled", body)
	case "fail":
		return withReason("Failed", body)
	case "member_launch":
		return "Recorded launch for " + names.Member(d.Role, d.Member)
	case "member_launch_cancel":
		return "Cancelled launch for " + names.Member("", d.Member)
	case "member_register":
		return fmt.Sprintf("Registered %s (%s, %s) generation %d", names.Member(d.Role, d.Member), d.Role, d.Agent, gen)
	case "member_stop":
		return withReason("Stopped "+names.Member("", d.Member), d.Reason)
	case "member_pause":
		return "Paused wakeups for " + names.Member("", d.Member)
	case "member_resume":
		return "Resumed wakeups for " + names.Member("", d.Member)
	case "runtime_state":
		return names.Member("", d.Member) + " → " + d.State
	case "delivery_create":
		ids := make([]string, len(d.Sources))
		for i, id := range d.Sources {
			ids[i] = fmt.Sprintf("#%d", id)
		}
		return fmt.Sprintf("Queued for %s: events %s", d.Member, strings.Join(ids, ","))
	case "delivery_send":
		switch d.Result {
		case board.DeliverySent:
			return fmt.Sprintf("Woke %s (delivery %d)", deliveryMember, d.DeliveryID)
		case board.DeliveryUncertain:
			return withReason(fmt.Sprintf("Delivery %d to %s uncertain; inspect the terminal", d.DeliveryID, deliveryMember), d.Reason)
		}
		return withReason(fmt.Sprintf("Wake failed for %s (delivery %d)", deliveryMember, d.DeliveryID), d.Reason)
	case "ack":
		return fmt.Sprintf("Acknowledged delivery %d", d.DeliveryID)
	case "delivery_timeout":
		return fmt.Sprintf("Delivery %d to %s unacknowledged", d.DeliveryID, deliveryMember)
	case "delivery_expire":
		return withReason(fmt.Sprintf("Expired delivery %d to %s", d.DeliveryID, deliveryMember), d.Reason)
	case "delivery_retry":
		return fmt.Sprintf("Retried delivery %d to %s", d.DeliveryID, deliveryMember)
	case "stall":
		return withReason("Stall notice for "+names.Member("", d.Target), d.Reason)
	}
	return Summarize(body)
}

func withReason(s, reason string) string {
	if reason == "" {
		return s
	}
	return s + ": " + Summarize(reason)
}

func recipients(to []string, names Names) string {
	if len(to) == 0 {
		return ""
	}
	labels := make([]string, 0, len(to))
	for _, id := range to {
		labels = append(labels, names.Member("", id))
	}
	return " → " + strings.Join(labels, ",")
}

func short(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}

// Summarize returns the first line of text an agent wrote as plain text, cut
// to fit in an event line.
func Summarize(text string) string {
	line := Plain(strings.TrimSpace(text))
	const max = 80
	if utf8.RuneCountInString(line) > max {
		return string([]rune(line)[:max]) + "…"
	}
	return line
}
