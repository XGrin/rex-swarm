package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
)

// eventHasSpecChange reports whether a task_update event updated the task spec
// (rather than only tweaking limits such as max_rework).
func eventHasSpecChange(ev *board.Event) bool {
	if ev == nil || ev.Type != "task_update" {
		return false
	}
	var d struct {
		Spec json.RawMessage `json:"spec"`
	}
	decodeData(ev, &d)
	return len(d.Spec) > 0 && string(d.Spec) != "null"
}

// deliveryTask returns the single task ID referenced by d's source events, or
// "" when d is not scoped to one task.
func deliveryTask(events map[int64]*board.Event, d *board.Delivery) string {
	taskID := ""
	for _, id := range d.Sources {
		ev := events[id]
		if ev == nil || ev.Task == "" {
			continue
		}
		if taskID == "" {
			taskID = ev.Task
		} else if taskID != ev.Task {
			return ""
		}
	}
	return taskID
}

// deliveryShouldInterrupt reports whether d carries a superseding task change
// that makes a busy worker's or verifier's current turn obsolete.
func deliveryShouldInterrupt(events map[int64]*board.Event, d *board.Delivery) bool {
	for _, id := range d.Sources {
		ev := events[id]
		if ev == nil {
			continue
		}
		switch ev.Type {
		case "task_update":
			if eventHasSpecChange(ev) {
				return true
			}
		case "assign", "handoff", "restart", "integration":
			return true
		}
	}
	return false
}

// previousTaskOfMember returns the task ID of the most recent delivery already
// sent or acknowledged by mem in its current generation before deliveryID.
func previousTaskOfMember(st *board.State, events map[int64]*board.Event, mem *board.Member, deliveryID int64) string {
	dels := st.MemberDeliveries(mem.ID)
	sort.Slice(dels, func(i, j int) bool { return dels[i].ID > dels[j].ID })
	for _, prev := range dels {
		if prev.ID >= deliveryID || prev.Generation != mem.Generation {
			continue
		}
		if prev.State != board.DeliveryAcked && prev.State != board.DeliverySent {
			continue
		}
		if taskID := deliveryTask(events, prev); taskID != "" {
			return taskID
		}
	}
	return ""
}

func (m *Monitor) loadEventIndex() (map[int64]*board.Event, error) {
	events, err := m.store.Events(0)
	if err != nil {
		return nil, err
	}
	return indexEvents(events), nil
}

func indexEvents(events []board.Event) map[int64]*board.Event {
	idx := make(map[int64]*board.Event, len(events))
	for i := range events {
		idx[events[i].ID] = &events[i]
	}
	return idx
}

// maybeInterrupt sends the adapter's measured soft-interrupt keys once when a
// non-coordinator member is busy and has a pending superseding delivery (for
// example a spec change on task_update). It never interrupts WaitingPermission
// so interactive trust or approval prompts are left untouched.
func (m *Monitor) maybeInterrupt(ctx context.Context, st *board.State, mem *board.Member, d *board.Delivery,
	status runtime.Status, events map[int64]*board.Event) runtime.Status {
	if mem.Role == board.RoleCoordinator || status.State != runtime.Busy {
		return status
	}
	if mem.PID <= 0 || status.OwnerPID != mem.PID || status.ForegroundPID != mem.PID {
		return status
	}
	if !deliveryShouldInterrupt(events, d) {
		return status
	}
	key := fmt.Sprintf("del:%s:%d:%d", mem.ID, mem.Generation, d.ID)
	if m.interrupted[key] {
		return status
	}
	ctrl, ok := m.rt.(runtime.Controller)
	if !ok {
		return status
	}
	ad := m.adapterFor(mem)
	if ad == nil || len(ad.Control.InterruptKeys) == 0 {
		return status
	}
	m.interrupted[key] = true
	ictx, cancel := context.WithTimeout(ctx, m.cfg.SubmitTimeout)
	defer cancel()
	if err := ctrl.SendKeys(ictx, mem.SessionID, mem.BlockID, ad.Control.InterruptKeys...); err != nil {
		return status
	}
	nextStatus := m.queryStatus(ctx, mem.SessionID, mem.BlockID)
	m.recordRexQuery(mem.ID, m.cfg.Now(), nextStatus.State)
	_ = m.observe(st, mem, nextStatus)
	return nextStatus
}

// maybeResetContext sends the adapter's measured slash reset command (such as
// /clear or /new) when a worker or verifier switches to a different task than
// its previous delivery in the same generation. Same-task rework keeps context
// to preserve prompt caching; the coordinator is never reset.
func (m *Monitor) maybeResetContext(ctx context.Context, st *board.State, mem *board.Member, d *board.Delivery,
	events map[int64]*board.Event) {
	if mem.Role != board.RoleWorker && mem.Role != board.RoleVerifier {
		return
	}
	if d.Retries > 0 || d.Failures > 0 {
		return
	}
	targetTask := deliveryTask(events, d)
	if targetTask == "" {
		return
	}
	prevTask := previousTaskOfMember(st, events, mem, d.ID)
	if prevTask == "" || prevTask == targetTask {
		return
	}
	key := fmt.Sprintf("%s:%d:%d", mem.ID, mem.Generation, d.ID)
	if m.resetDone[key] {
		return
	}
	ctrl, ok := m.rt.(runtime.Controller)
	if !ok {
		return
	}
	ad := m.adapterFor(mem)
	if ad == nil || ad.Control.ResetCommand == "" {
		return
	}
	m.resetDone[key] = true
	rctx, cancel := context.WithTimeout(ctx, m.cfg.SubmitTimeout)
	defer cancel()
	_ = ctrl.SendCommand(rctx, mem.SessionID, mem.BlockID, ad.Control.ResetCommand)
}

// queueSupersededInterrupts records members whose active work was cancelled or
// handed off by ev so dispatch can send a single soft interrupt if they are
// still burning tokens on the superseded turn.
func (m *Monitor) queueSupersededInterrupts(st *board.State, ev *board.Event) {
	if ev.ID <= m.initialEventID || ev.Task == "" {
		return
	}
	t := st.Tasks[ev.Task]
	if t == nil {
		return
	}
	switch ev.Type {
	case "cancel":
		if len(t.Attempts) > 0 {
			m.pendingInterrupts[t.Attempts[len(t.Attempts)-1].Worker] = ev.ID
		}
		if t.Review != nil && t.Review.Verifier != "" {
			m.pendingInterrupts[t.Review.Verifier] = ev.ID
		}
	case "handoff":
		if len(t.Attempts) >= 2 {
			prev := t.Attempts[len(t.Attempts)-2].Worker
			curr := t.Attempts[len(t.Attempts)-1].Worker
			if prev != "" && prev != curr {
				m.pendingInterrupts[prev] = ev.ID
			}
		}
	}
}

func memberHasActiveWork(st *board.State, member string) bool {
	if activeTaskOf(st, member) != nil {
		return true
	}
	for _, t := range st.Tasks {
		if t.State == board.Reviewing && t.Review != nil && t.Review.Verifier == member {
			return true
		}
	}
	return false
}

func (m *Monitor) flushPendingInterrupts(ctx context.Context, st *board.State) {
	if len(m.pendingInterrupts) == 0 {
		return
	}
	ctrl, ok := m.rt.(runtime.Controller)
	if !ok {
		clear(m.pendingInterrupts)
		return
	}
	for member, evID := range m.pendingInterrupts {
		delete(m.pendingInterrupts, member)
		mem := st.Members[member]
		if mem == nil || mem.Stopped || mem.Paused || mem.Role == board.RoleCoordinator || st.MemberLaunches[mem.ID] != nil {
			continue
		}
		if memberHasActiveWork(st, member) {
			continue
		}
		key := fmt.Sprintf("ev:%s:%d:%d", mem.ID, mem.Generation, evID)
		if m.interrupted[key] {
			continue
		}
		ad := m.adapterFor(mem)
		if ad == nil || len(ad.Control.InterruptKeys) == 0 {
			continue
		}
		status := m.queryStatus(ctx, mem.SessionID, mem.BlockID)
		m.recordRexQuery(mem.ID, m.cfg.Now(), status.State)
		_ = m.observe(st, mem, status)
		if status.State != runtime.Busy || mem.PID <= 0 || status.OwnerPID != mem.PID || status.ForegroundPID != mem.PID {
			continue
		}
		m.interrupted[key] = true
		ictx, cancel := context.WithTimeout(ctx, m.cfg.SubmitTimeout)
		_ = ctrl.SendKeys(ictx, mem.SessionID, mem.BlockID, ad.Control.InterruptKeys...)
		cancel()
		after := m.queryStatus(ctx, mem.SessionID, mem.BlockID)
		m.recordRexQuery(mem.ID, m.cfg.Now(), after.State)
		_ = m.observe(st, mem, after)
	}
}
