package tui

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/gdamore/tcell/v2"

	"rex-swarm/internal/board"
)

// View is one of the panel's views of the board.
type View int

const (
	// Board lists the recent events, filtered by task on request.
	Board View = iota
	// Members list the members with their role, runtime state and task.
	Members
	// Graph lists the tasks with the tasks that depend on them.
	Graph
)

var viewNames = [...]string{"Board", "Members", "Graph"}

// String returns the view's name, which is also what selects it.
func (v View) String() string { return viewNames[v] }

// ParseView returns the view named name, as the views are named on screen.
func ParseView(name string) (View, error) {
	for i := range viewNames {
		if strings.EqualFold(viewNames[i], name) {
			return View(i), nil
		}
	}
	return Board, fmt.Errorf("unknown view %q, want %s, %s or %s", name, viewNames[Board], viewNames[Members], viewNames[Graph])
}

var (
	stylePlain = tcell.StyleDefault
	styleBold  = tcell.StyleDefault.Bold(true)
	styleDim   = tcell.StyleDefault.Dim(true)
	// styleMark sets a line apart: the view in use, or a read error.
	styleMark = tcell.StyleDefault.Bold(true).Reverse(true)
)

// rows returns the lines of view v. task filters the Board to the events of
// that task; the other views ignore it.
func (m Model) rows(v View, task string) []row {
	switch v {
	case Members:
		return m.memberView()
	case Graph:
		return m.graphView()
	}
	return m.boardView(task)
}

// boardView lists the recent events, oldest first, each as a head line with
// its time, id, type and task, and a line with its author and what it says.
func (m Model) boardView(task string) []row {
	rows := make([]row, 0, 2*len(m.Events))
	for _, e := range m.Events {
		if task != "" && e.Task != task {
			continue
		}
		id := strconv.FormatInt(e.ID, 10)
		head := row{key: "event " + id}
		head.add(e.At+" ", styleDim)
		head.add("#"+id+" ", styleBold)
		head.add(e.Type, stylePlain)
		if e.Task != "" {
			head.add(" "+e.Task, stylePlain)
		}
		rows = append(rows, head)
		detail := row{key: head.key + " text", indent: 2}
		detail.add(e.From, styleDim)
		if e.Text != "" {
			detail.add(" · ", styleDim)
			detail.add(e.Text, stylePlain)
		}
		rows = append(rows, detail)
	}
	if len(rows) == 0 {
		rows = append(rows, note("no events", task+" has no events"))
	}
	return rows
}

// memberView lists the members, each as a head line with its role and runtime
// state and a line with its agent and task.
func (m Model) memberView() []row {
	rows := make([]row, 0, 2*len(m.Members))
	for _, mb := range m.Members {
		head := row{key: "member " + mb.ID}
		head.add(mb.ID, styleBold)
		head.add("  "+mb.Role+"  "+mb.Runtime, stylePlain)
		if mb.Paused {
			head.add("  paused", styleDim)
		}
		if mb.Stopped {
			head.add("  stopped", styleDim)
		}
		rows = append(rows, head)
		detail := row{key: head.key + " task", indent: 2}
		detail.add(mb.Agent, stylePlain)
		if mb.Task != "" {
			detail.add(" · "+mb.Task+" ("+mb.TaskState+")", stylePlain)
		}
		rows = append(rows, detail)
		if mb.Unacked > 0 {
			open := row{key: head.key + " deliveries", indent: 2}
			open.add(fmt.Sprintf("Unacknowledged deliveries: %d", mb.Unacked), styleDim)
			rows = append(rows, open)
		}
	}
	if len(rows) == 0 {
		rows = append(rows, note("no members", "No members"))
	}
	return rows
}

// graphView lists the tasks, each as a head line with its state and who has
// it, a line per task that depends on it, and a line with why it is not
// moving: the reason it is blocked, or the dependencies it waits for.
func (m Model) graphView() []row {
	rows := make([]row, 0, 2*len(m.Tasks))
	for _, t := range m.Tasks {
		head := row{key: "task " + t.ID}
		head.add(t.ID, styleBold)
		head.add("  "+t.State, stylePlain)
		if t.Who != "" {
			head.add("  "+t.Who, stylePlain)
		}
		if t.Also != "" {
			head.add(" ("+t.Also+")", styleDim)
		}
		if t.Rework > 0 {
			head.add(fmt.Sprintf("  Rework %d/%d", t.Rework, t.Limit), styleDim)
		}
		rows = append(rows, head)
		for i, next := range t.Next {
			branch := "├▶ "
			if i == len(t.Next)-1 {
				branch = "└▶ "
			}
			edge := row{key: head.key + " ▶ " + next, indent: 2}
			edge.add(branch, styleDim)
			edge.add(next, stylePlain)
			rows = append(rows, edge)
		}
		if why := waiting(t); why != "" {
			reason := row{key: head.key + " reason", indent: 2}
			reason.add(why, stylePlain)
			rows = append(rows, reason)
		}
	}
	if len(rows) == 0 {
		rows = append(rows, note("no tasks", "No tasks"))
	}
	return rows
}

// waiting says why a task is not moving: its recorded reason, or else the
// dependencies a pending task still waits to be integrated.
func waiting(t Task) string {
	switch {
	case t.Reason != "":
		return "Reason: " + t.Reason
	case t.State == board.Pending && len(t.Waits) > 0:
		return "Waiting for " + strings.Join(t.Waits, ", ") + " to integrate"
	}
	return ""
}

// note is the one line a view shows while it has nothing to list.
func note(key, text string) row {
	var r row
	r.key = key
	r.add(text, styleDim)
	return r
}
