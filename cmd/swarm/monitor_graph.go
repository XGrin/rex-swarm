package main

import (
	"maps"
	"slices"
	"strings"

	"github.com/rivo/uniseg"

	"rex-swarm/internal/board"
	"rex-swarm/internal/sidebar/tui"
)

// Display names use Rex's window labels. Board IDs still key events,
// assignments, and the copyable commands shown in the Monitor.
func monitorMemberName(role, id string) string {
	return windowLabel(role, id)
}

func monitorTaskName(id string) string {
	if number, ok := strings.CutPrefix(id, "T"); ok && numericMemberID(number) {
		return "Task@" + number
	}
	if numericMemberID(id) {
		return "Task@_" + id
	}
	return "Task@" + id
}

func monitorNames(st *board.State) tui.Names {
	return tui.Names{
		TaskLabel: monitorTaskName,
		MemberLabel: func(role, id string) string {
			if member := st.Members[id]; member != nil {
				role = member.Role
			}
			return monitorMemberName(role, id)
		},
	}
}

// monitorGraphRows puts prerequisites before their dependents. Tasks with
// no incident edges are grouped below the dependency graph.
func monitorGraphRows(st *board.State, width int) []dashboardLine {
	tasks := sortedTasks(st)
	if len(tasks) == 0 {
		return []dashboardLine{{text: "Waiting for tasks", style: dashboardDim}}
	}

	deps := make(map[string][]string, len(tasks))
	dependents := make(map[string]int, len(tasks))
	for _, t := range tasks {
		ids := slices.Clone(t.Spec.Deps())
		slices.Sort(ids)
		deps[t.ID] = ids
		for _, id := range ids {
			dependents[id]++
		}
	}
	var ordered, independent []*board.Task
	seen := make(map[string]bool, len(tasks))
	var visit func(*board.Task)
	visit = func(t *board.Task) {
		if seen[t.ID] {
			return
		}
		seen[t.ID] = true
		for _, id := range deps[t.ID] {
			if prerequisite := st.Tasks[id]; prerequisite != nil {
				visit(prerequisite)
			}
		}
		ordered = append(ordered, t)
	}
	for _, t := range tasks {
		if len(deps[t.ID]) == 0 && dependents[t.ID] == 0 {
			independent = append(independent, t)
		} else {
			visit(t)
		}
	}

	rows := []dashboardLine{{text: "No task dependencies", style: dashboardDim}}
	if len(ordered) > 0 {
		// Preserve room for the task ID and state when using graphical lanes.
		lanes, laneWidth := graphLanes(ordered, deps, dependents, max(0, (width-22)/2))
		compact := lanes == nil
		legend := "Dependencies run down · ╪ crossing"
		if compact {
			legend = "Prerequisites below"
		}
		rows[0].text = legend
		for i, t := range ordered {
			var prefix, continuation string
			if !compact {
				prefix = pad(lanes[i].node, laneWidth)
				continuation = pad(lanes[i].below, laneWidth)
			}
			rows = append(rows, graphTaskRow(t, prefix, width))
			afterNode := len(rows)
			room := width - laneWidth
			var waiting, unknown, satisfied []string
			for _, id := range deps[t.ID] {
				name := monitorTaskName(id)
				switch prerequisite := st.Tasks[id]; {
				case prerequisite == nil:
					unknown = append(unknown, name)
				case prerequisite.State != board.Integrated:
					waiting = append(waiting, name)
				case compact:
					satisfied = append(satisfied, name)
				}
			}
			waitLabel := "Pending deps"
			if t.State == board.Pending {
				waitLabel = "Waits for"
			}
			rows = appendGraphDetail(rows, continuation, waitLabel, waiting, room)
			rows = appendGraphDetail(rows, continuation, "Unknown deps", unknown, room)
			rows = appendGraphDetail(rows, continuation, "Integrated", satisfied, room)
			rows = appendGraphBlockReason(rows, t, continuation, room)
			if !compact && len(rows) == afterNode && i+1 < len(lanes) &&
				!lanes[i].continues && lanes[i].column == lanes[i+1].column {
				// Break the reused lane while keeping other active lanes visible.
				rows = append(rows, dashboardLine{prefix: continuation})
			}
		}
		if len(independent) > 0 {
			rows = append(rows, dashboardLine{}, dashboardLine{text: "Independent tasks", style: dashboardDim})
		}
	}
	for _, t := range independent {
		rows = append(rows, graphTaskRow(t, "", width))
		rows = appendGraphBlockReason(rows, t, "", width)
	}
	return rows
}

func graphTaskRow(t *board.Task, prefix string, width int) dashboardLine {
	room := width - uniseg.StringWidth(prefix)
	status := " [" + dashboardTaskStatus(t) + "]"
	name := monitorTaskName(t.ID)
	head := name + status
	if nameWidth := room - uniseg.StringWidth(status); nameWidth > 0 {
		head = clip(name, nameWidth) + status
	}
	if descriptionRoom := room - uniseg.StringWidth(head+" · "); descriptionRoom >= 10 {
		if description := snippet(t.Spec.Scope, descriptionRoom); description != "" {
			head += " · " + description
		}
	}
	return dashboardLine{prefix: prefix, text: head, style: dashboardTaskStyle(t.State)}
}

func appendGraphBlockReason(rows []dashboardLine, t *board.Task, prefix string, width int) []dashboardLine {
	if t.State == board.Blocked && t.Resume != nil {
		if reason := strings.TrimSpace(blockedReason(t)); reason != "" {
			return appendGraphDetail(rows, prefix, "Reason", []string{reason}, width)
		}
	}
	return rows
}

func appendGraphDetail(rows []dashboardLine, prefix, label string, values []string, width int) []dashboardLine {
	if len(values) == 0 {
		return rows
	}
	text := label + " · " + tui.Plain(strings.Join(values, ", "))
	indent := "  "
	if width < 6 {
		indent = ""
	}
	room := width - len(indent)
	for text != "" {
		line := fit(text, room)
		if line == "" {
			break
		}
		if splitsWord(line, text[len(line):]) {
			if space := strings.LastIndexByte(line, ' '); space > 0 && uniseg.StringWidth(line[:space]) >= room/2 {
				line = line[:space]
			}
		}
		rows = append(rows, dashboardLine{prefix: prefix, text: indent + line, style: dashboardText})
		text = strings.TrimLeft(text[len(line):], " ")
	}
	return rows
}

type graphLaneRow struct {
	node      string
	below     string
	column    int
	continues bool
}

const (
	graphUp = 1 << iota
	graphDown
	graphLeft
	graphRight
)

// graphLanes keeps one vertical lane per prerequisite that still has a
// dependent below it. At a fork the parent keeps its lane, and at a join
// the task can take over a lane whose final edge reaches that task.
func graphLanes(tasks []*board.Task, deps map[string][]string, dependents map[string]int, limit int) ([]graphLaneRow, int) {
	remaining := maps.Clone(dependents)
	var lanes []string
	active := make(map[string]int)
	prefixes := make([]graphLaneRow, 0, len(tasks))
	joints := [...]rune{' ', '╵', '╷', '│', '╴', '┘', '┐', '┤', '╶', '└', '┌', '├', '─', '┴', '┬', '┼'}
	for _, t := range tasks {
		above := slices.Clone(lanes)
		incoming := make(map[int]bool)
		node := -1
		for _, id := range deps[t.ID] {
			lane, live := active[id]
			if !live {
				continue
			}
			incoming[lane] = true
			remaining[id]--
			if remaining[id] == 0 {
				lanes[lane] = ""
				delete(active, id)
				if node < 0 || lane < node {
					node = lane
				}
			}
		}
		if node < 0 {
			node = slices.Index(lanes, "")
		}
		if node < 0 {
			if len(lanes) == limit {
				return nil, 0
			}
			node = len(lanes)
			lanes = append(lanes, "")
			above = append(above, "")
		}
		continues := remaining[t.ID] > 0
		if continues {
			lanes[node] = t.ID
			active[t.ID] = node
		}

		first, last := node, node
		for lane := range incoming {
			first, last = min(first, lane), max(last, lane)
		}
		var line, below strings.Builder
		for i, owner := range lanes {
			bits := 0
			continues := owner != ""
			if above[i] != "" {
				bits |= graphUp
			}
			if continues {
				bits |= graphDown
			}
			if first < i && i <= last {
				bits |= graphLeft
			}
			if first <= i && i < last {
				bits |= graphRight
			}
			switch {
			case i == node:
				line.WriteRune('●')
			case bits == graphUp|graphDown|graphLeft|graphRight && !incoming[i]:
				line.WriteRune('╪')
			default:
				line.WriteRune(joints[bits])
			}
			if continues {
				below.WriteString("│ ")
			} else {
				below.WriteString("  ")
			}
			if bits&graphRight != 0 {
				line.WriteRune('─')
			} else {
				line.WriteByte(' ')
			}
		}
		prefixes = append(prefixes, graphLaneRow{
			node: line.String(), below: below.String(), column: node, continues: continues,
		})
	}
	return prefixes, 2 * len(lanes)
}
