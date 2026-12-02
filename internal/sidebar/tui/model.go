package tui

import (
	"slices"
	"time"

	"rex-swarm/internal/board"
)

// Recent is how many events the Board view keeps. A board with a longer
// history shows its last Recent events, and once the list is full a new event
// drops the oldest one.
const Recent = 200

// Model is the board as the panel shows it. Refresh hands out a read-only view
// of the board; Load copies what the views need into the model, where they
// sort and filter freely.
type Model struct {
	Swarm string
	Phase string
	// Last is the id of the last event the board was read at.
	Last    int64
	Tasks   []Task
	Members []Member
	// Events are the most recent ones, oldest first.
	Events []Event
	// Loaded reports whether the board has been read at least once.
	Loaded bool
}

// Task is one task as the Graph view shows it.
type Task struct {
	ID    string
	State string
	// Who has the task: the verifier while it is in review, else its last
	// worker. Also names the worker while a verifier has it.
	Who, Also string
	// Rework is the rework the task used, of Limit.
	Rework, Limit int
	// Reason is why the task is blocked, failed or cancelled.
	Reason string
	// Waits are the dependencies that are not integrated yet.
	Waits []string
	// Next are the tasks that depend on this one.
	Next []string
}

// Member is one member as the Members view shows it.
type Member struct {
	ID, Role, Agent string
	// Runtime is the state the Monitor observed last.
	Runtime string
	// Task is the task the member is working on or reviewing, with its state.
	Task, TaskState string
	// Unacked counts the deliveries the member has not acknowledged.
	Unacked         int
	Paused, Stopped bool
}

// Event is one event as the Board view shows it.
type Event struct {
	ID         int64
	At         string
	Type, Task string
	// From is the member that wrote the event.
	From string
	// Text is what the event says.
	Text string
}

// Load copies the board st and the batch of events that ends at it into the
// model. st is the board once its last event is applied. Nothing in st or
// events is changed.
func (m *Model) Load(st *board.State, events []board.Event) {
	m.Swarm, m.Phase, m.Last = "", st.Phase, st.LastEventID
	if st.Swarm != nil {
		m.Swarm = st.Swarm.ID
	}
	m.Tasks, m.Members = taskRows(st), memberRows(st)
	texts := DescribeBatch(events, st)
	for i := range events {
		m.Events = append(m.Events, event(&events[i], texts[i]))
	}
	if len(m.Events) > Recent {
		m.Events = slices.Delete(m.Events, 0, len(m.Events)-Recent)
	}
	m.Loaded = true
}

func event(ev *board.Event, text string) Event {
	at := ev.TS
	if t, err := time.Parse(time.RFC3339, ev.TS); err == nil {
		at = t.Format("15:04")
	}
	return Event{ID: ev.ID, At: at, Type: ev.Type, Task: ev.Task, From: ev.From, Text: text}
}

// active reports whether a task still awaits someone: work, a review or its
// integration.
func active(state string) bool {
	return !slices.Contains([]string{board.Pending, board.Ready, board.Integrated, board.Failed, board.Cancelled}, state)
}

// inReview reports whether a verifier holds the task.
func inReview(t *board.Task) bool {
	return t.Review != nil && (t.State == board.ReviewPending || t.State == board.Reviewing)
}

// sortedKeys returns the keys of m in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// taskRows copies the tasks in id order, the order swarm status lists them.
func taskRows(st *board.State) []Task {
	ids := sortedKeys(st.Tasks)
	at := make(map[string]int, len(ids))
	for i, id := range ids {
		at[id] = i
	}
	tasks := make([]Task, 0, len(ids))
	for _, id := range ids {
		t := st.Tasks[id]
		row := Task{ID: t.ID, State: t.State, Reason: t.Reason, Rework: t.ReworkCount, Limit: t.Limits.MaxRework}
		if len(t.Attempts) > 0 {
			row.Who = t.Attempts[len(t.Attempts)-1].Worker
		}
		if inReview(t) {
			row.Who, row.Also = t.Review.Verifier, row.Who
		}
		for _, dep := range t.Spec.Deps() {
			if d := st.Tasks[dep]; d == nil || d.State != board.Integrated {
				row.Waits = append(row.Waits, dep)
			}
		}
		tasks = append(tasks, row)
	}
	// The edge A ▶ B is listed under A, the task B depends on.
	for _, row := range tasks {
		for _, dep := range st.Tasks[row.ID].Spec.Deps() {
			if i, known := at[dep]; known {
				tasks[i].Next = append(tasks[i].Next, row.ID)
			}
		}
	}
	return tasks
}

// memberRows copies the members in id order, the order swarm status lists
// them, each with the task it has: the task of its last attempt while that is
// still under way, and the task it is reviewing.
func memberRows(st *board.State) []Member {
	visible := DisplayMembers(st)
	current := make(map[string]*board.Task, len(visible))
	claim := func(member string, t *board.Task) {
		if _, taken := current[member]; member != "" && !taken {
			current[member] = t
		}
	}
	for _, id := range sortedKeys(st.Tasks) {
		t := st.Tasks[id]
		if !active(t.State) {
			continue
		}
		if len(t.Attempts) > 0 {
			claim(t.Attempts[len(t.Attempts)-1].Worker, t)
		}
		if inReview(t) {
			claim(t.Review.Verifier, t)
		}
	}
	members := make([]Member, 0, len(visible))
	for _, m := range visible {
		row := Member{
			ID: m.ID, Role: m.Role, Agent: m.Agent, Runtime: m.RuntimeState,
			Unacked: unacked(st, m), Paused: m.Paused, Stopped: m.Stopped,
		}
		if t := current[m.ID]; t != nil {
			row.Task, row.TaskState = t.ID, t.State
		}
		members = append(members, row)
	}
	return members
}

const LaunchPending = "Launch pending"

// DisplayMembers overlays pending launches for the two terminal views.
func DisplayMembers(st *board.State) []*board.Member {
	members := make(map[string]*board.Member, len(st.Members)+len(st.MemberLaunches))
	for id, m := range st.Members {
		members[id] = m
	}
	for id, launch := range st.MemberLaunches {
		members[id] = &board.Member{ID: id, Role: launch.Role, Agent: launch.Agent,
			Generation: launch.Generation, RuntimeState: LaunchPending}
	}
	rows := make([]*board.Member, 0, len(members))
	for _, id := range sortedKeys(members) {
		rows = append(rows, members[id])
	}
	return rows
}

// unacked counts the deliveries of the member's current generation that were
// not acknowledged yet, as swarm status does.
func unacked(st *board.State, m *board.Member) int {
	n := 0
	for _, d := range st.MemberDeliveries(m.ID) {
		switch d.State {
		case board.DeliveryPending, board.DeliveryIntent, board.DeliverySent, board.DeliveryUncertain:
			n++
		}
	}
	return n
}
