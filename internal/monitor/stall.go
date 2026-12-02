package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
)

func isNonBusinessEvent(typ string) bool {
	return typ == "runtime_state" || typ == "stall" || typ == "ack" || strings.HasPrefix(typ, "delivery_")
}

type stallSummary struct {
	lastBizID    int64
	lastBizTS    time.Time
	lastRSID     int64
	lastBusyTS   time.Time
	lastProgress map[string]int64
	hasLastStall bool
	lastStallBiz int64
	lastStallRS  int64
}

func summarizeEvents(events []board.Event) stallSummary {
	sum := stallSummary{lastProgress: map[string]int64{}}
	memberBusy := map[string]bool{}
	for i := range events {
		ev := &events[i]
		ts, tsErr := time.Parse(time.RFC3339, ev.TS)
		if !isNonBusinessEvent(ev.Type) {
			sum.lastBizID = ev.ID
			if tsErr == nil {
				sum.lastBizTS = ts
			}
			if ev.From != "" {
				sum.lastProgress[ev.From] = ev.ID
			}
			switch ev.Type {
			case "member_register":
				var d struct {
					Member string `json:"member"`
				}
				decodeData(ev, &d)
				if d.Member != "" {
					sum.lastProgress[d.Member] = ev.ID
				}
			case "assign", "handoff", "restart":
				var d struct {
					Worker string `json:"worker"`
				}
				decodeData(ev, &d)
				if d.Worker != "" {
					sum.lastProgress[d.Worker] = ev.ID
				}
			case "review_assign":
				var d struct {
					Verifier string `json:"verifier"`
				}
				decodeData(ev, &d)
				if d.Verifier != "" {
					sum.lastProgress[d.Verifier] = ev.ID
				}
			}
		}
		switch ev.Type {
		case "runtime_state":
			var d struct {
				Member string `json:"member"`
				State  string `json:"state"`
			}
			decodeData(ev, &d)
			// Only participant runtime_state transitions affect stall state;
			// coordinator busy/idle turns must not re-trigger coordinator stalls.
			if d.Member != board.ActorCoordinator {
				sum.lastRSID = ev.ID
				if d.State == string(runtime.Busy) {
					memberBusy[d.Member] = true
					if tsErr == nil {
						sum.lastBusyTS = ts
					}
				} else if memberBusy[d.Member] {
					memberBusy[d.Member] = false
					if tsErr == nil {
						sum.lastBusyTS = ts
					}
				}
			}
		case "stall":
			var d struct {
				BizID int64 `json:"biz_id"`
				RSID  int64 `json:"rs_id"`
			}
			decodeData(ev, &d)
			sum.hasLastStall = true
			sum.lastStallBiz = d.BizID
			sum.lastStallRS = d.RSID
		}
	}
	return sum
}

func hasActiveDelivery(st *board.State, member string) bool {
	for _, d := range st.MemberDeliveries(member) {
		switch d.State {
		case board.DeliveryPending, board.DeliveryIntent, board.DeliverySent, board.DeliveryUncertain:
			return true
		}
	}
	return false
}

// actionableMembers returns the set of member IDs currently responsible for an
// actionable task (assigned/running worker, or assigned/reviewing verifier).
func actionableMembers(st *board.State) map[string]bool {
	out := map[string]bool{}
	for _, t := range st.Tasks {
		switch t.State {
		case board.Assigned, board.Running:
			if len(t.Attempts) > 0 {
				if w := t.Attempts[len(t.Attempts)-1].Worker; w != "" {
					out[w] = true
				}
			}
		case board.ReviewPending, board.Reviewing:
			if t.Review != nil && t.Review.Verifier != "" {
				out[t.Review.Verifier] = true
			}
		}
	}
	return out
}

func classifyUnfinishedTasks(st *board.State) (hasUnfinished, allPending, hasCoordWaiting bool) {
	for _, t := range st.Tasks {
		switch t.State {
		case board.Integrated, board.Cancelled, board.Failed:
			continue
		}
		hasUnfinished = true
		switch t.State {
		case board.Ready, board.Blocked, board.Verified:
			hasCoordWaiting = true
		case board.ReviewPending:
			if t.Review == nil {
				hasCoordWaiting = true
			}
		case board.ChangesRequested:
			if !t.AutoRework || t.ReworkCount >= t.Limits.MaxRework {
				hasCoordWaiting = true
			}
		}
	}
	if hasUnfinished {
		allPending = true
		for _, t := range st.Tasks {
			switch t.State {
			case board.Integrated, board.Cancelled, board.Failed:
				continue
			case board.Pending:
				continue
			default:
				allPending = false
			}
		}
	}
	return hasUnfinished, allPending, hasCoordWaiting
}

// checkStall detects swarm-wide quietness (TDD §7.4) and emits at most one
// stall event per state until a business event or participant runtime_state
// change occurs. It reuses cached health status observations so it never polls
// Rex on the 2s board interval.
func (m *Monitor) checkStall(_ context.Context) error {
	st, err := m.store.State()
	if err != nil {
		return err
	}
	if st.Swarm == nil {
		return nil
	}
	switch st.Phase {
	case board.PhaseCompleted, board.PhaseFailed, board.PhaseCancelled, board.PhaseAwaitingApproval:
		return nil
	}
	hasUnfinished, depDeadlock, hasCoordWaiting := classifyUnfinishedTasks(st)
	if !hasUnfinished {
		return nil
	}

	events, err := m.store.Events(0)
	if err != nil {
		return err
	}
	sum := summarizeEvents(events)

	now := m.cfg.Now()
	quietSince := sum.lastBizTS
	if sum.lastBusyTS.After(quietSince) {
		quietSince = sum.lastBusyTS
	}
	if m.lastBusyAt.After(quietSince) {
		quietSince = m.lastBusyAt
	}
	if quietSince.IsZero() || now.Sub(quietSince) < m.cfg.StallAfter {
		return nil
	}

	if sum.hasLastStall && sum.lastStallBiz == sum.lastBizID && sum.lastStallRS == sum.lastRSID {
		return nil
	}

	actionable := actionableMembers(st)
	var wakeable []*board.Member
	var anyWaitingUser, anyExitedOrLimited bool

	for _, mem := range sortedMembers(st) {
		if mem.Role == board.RoleCoordinator || mem.Stopped || mem.Paused || st.MemberLaunches[mem.ID] != nil {
			continue
		}
		if mem.RuntimeState == string(runtime.Busy) {
			m.lastBusyAt = now
			return nil
		}
		if mem.RuntimeState == string(runtime.Unknown) {
			return nil
		}
		if !actionable[mem.ID] {
			continue
		}
		switch mem.RuntimeState {
		case string(runtime.WaitingPermission):
			anyWaitingUser = true
		case string(runtime.Exited), "rate_limited":
			anyExitedOrLimited = true
		case string(runtime.Idle):
			if hasActiveDelivery(st, mem.ID) {
				continue
			}
			// Require a health-observed Wakeable status (OwnerPID/ForegroundPID match).
			if cached, ok := m.lastStatus[mem.ID]; ok {
				if cached.Wakeable(mem.PID) {
					wakeable = append(wakeable, mem)
				}
			}
		}
	}

	var targetID, reason string
	switch {
	case depDeadlock:
		targetID = board.ActorCoordinator
		reason = "dependency_deadlock"
	case len(wakeable) > 0:
		sort.Slice(wakeable, func(i, j int) bool {
			pi, pj := sum.lastProgress[wakeable[i].ID], sum.lastProgress[wakeable[j].ID]
			if pi != pj {
				return pi < pj
			}
			return wakeable[i].ID < wakeable[j].ID
		})
		targetID = wakeable[0].ID
		reason = "quiet"
	case anyWaitingUser || anyExitedOrLimited:
		targetID = board.ActorCoordinator
		reason = "all_waiting_user"
	case hasCoordWaiting || len(actionable) == 0:
		targetID = board.ActorCoordinator
		reason = "waiting_coordinator"
	default:
		return nil
	}

	key := fmt.Sprintf("biz:%d:rs:%d:%s:%s", sum.lastBizID, sum.lastRSID, targetID, reason)
	raw, err := json.Marshal(map[string]any{
		"target": targetID,
		"reason": reason,
		"key":    key,
		"biz_id": sum.lastBizID,
		"rs_id":  sum.lastRSID,
	})
	if err != nil {
		return err
	}
	_, err = m.store.Append(board.Request{
		RequestID: "monitor:stall:" + key,
		From:      board.ActorMonitor,
		Type:      "stall",
		Data:      raw,
	})
	if err != nil && fatal(err) {
		return err
	}
	return nil
}
