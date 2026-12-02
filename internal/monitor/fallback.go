package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"time"

	"rex-swarm/internal/adapter"
	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
)

// handoffFallback carries out the transfer the coordinator pre-authorized for a
// rate-limited member (§13.2). It walks the task's fallback_agents in order and
// hands over to the first one the registry still allows. Candidates that are
// the current agent, outside the worker pool, over a concurrency cap, in a
// cooling quota group, or not launchable are skipped. When none is left the
// task is blocked once with reason fallback_exhausted, which also wakes the
// coordinator.
func (m *Monitor) handoffFallback(ctx context.Context, st *board.State, mem *board.Member, match adapter.RateLimitMatch) error {
	if m.cfg.Fallback == nil || mem.Stopped || st.Control.Stopped || board.TerminalPhase(st.Phase) {
		return nil
	}
	t := activeTaskOf(st, mem.ID)
	if t == nil || len(t.Attempts) == 0 {
		return nil
	}
	cur := t.Attempts[len(t.Attempts)-1]
	if cur.Worker != mem.ID || cur.Agent != mem.Agent {
		// The task already moved on, or the member is not yet registered under
		// the agent the attempt names; transferring would race that change.
		return nil
	}
	if t.State != board.Assigned && t.State != board.Running {
		return nil
	}
	key := fmt.Sprintf("%s:%d", t.ID, t.Epoch)
	if at, ok := m.fallbackFailures[key]; ok && m.cfg.Now().Sub(at) < reprieve {
		return nil
	}
	if t.HandoffCount >= t.Limits.MaxHandoffs {
		return m.exhaustFallback(t, mem, match, "the handoff limit is reached")
	}
	cooling, err := m.coolingGroups(m.cfg.Now())
	if err != nil {
		return err
	}
	slots := ActiveSlots(st, "")
	delete(slots, mem.ID)
	// Fallbacks are a one-way list: start after the current agent and never
	// revisit an agent this task has already run, so a rate-limit cascade
	// cannot ping-pong between two agents.
	start := 0
	if i := slices.Index(t.FallbackAgents, cur.Agent); i >= 0 {
		start = i + 1
	}
	tried := make(map[string]bool, len(t.Attempts))
	for _, a := range t.Attempts {
		tried[a.Agent] = true
	}
	for _, agent := range t.FallbackAgents[start:] {
		if tried[agent] || !m.candidateAllowed(agent, cooling) {
			continue
		}
		if m.cfg.Registry != nil {
			trial := maps.Clone(slots)
			trial[mem.ID] = Slot{Role: board.RoleWorker, Agent: agent}
			if err := Capacity(m.cfg.Registry, trial, board.RoleWorker, agent); err != nil {
				continue
			}
		}
		if err := m.cfg.Fallback(ctx, t, mem.ID, agent); err != nil {
			retry, rerr := m.transferRetryable(t.ID, mem.ID, cur.Epoch, cur.Agent)
			if rerr != nil {
				return rerr
			}
			if retry {
				m.fallbackFailures[key] = m.cfg.Now()
			} else {
				delete(m.fallbackFailures, key)
			}
			if nerr := m.notifyFallbackFailure(t, mem.ID, agent, err, retry); nerr != nil {
				return nerr
			}
			return nil
		}
		delete(m.fallbackFailures, key)
		return nil
	}
	return m.exhaustFallback(t, mem, match, "no fallback agent is available")
}

// activeTaskOf is the one task member currently holds as an assigned or
// running worker. Anything else (no task, several tasks, a review) is not a
// handoff candidate.
func activeTaskOf(st *board.State, member string) *board.Task {
	var held []*board.Task
	for _, t := range sortedTasks(st) {
		if len(t.Attempts) == 0 {
			continue
		}
		cur := t.Attempts[len(t.Attempts)-1]
		if cur.Worker == member && (t.State == board.Assigned || t.State == board.Running) {
			held = append(held, t)
		}
	}
	if len(held) != 1 {
		return nil
	}
	return held[0]
}

// candidateAllowed applies the checks that do not need the task: the worker
// pool, the quota-group cooldown, and whether the harness can be launched at
// all. Concurrency caps need the acting member's place and are checked by the
// caller.
func (m *Monitor) candidateAllowed(agent string, cooling map[string]bool) bool {
	harness, group := agent, ""
	if m.cfg.Registry != nil {
		ag, ok := m.cfg.Registry.AgentByID(agent)
		if !ok {
			return false
		}
		if !m.cfg.Registry.InPool(board.RoleWorker, agent) {
			return false
		}
		harness, group = ag.Harness, ag.QuotaGroup
	}
	if group != "" && cooling[group] {
		return false
	}
	ad := m.cfg.Adapters[harness]
	return ad != nil && ad.LaunchConfigured()
}

// coolingGroups reports quota groups that were seen rate limited within the
// cooldown window. It reads the board, so the cooldown survives a Monitor
// restart instead of depending on process memory.
func (m *Monitor) coolingGroups(now time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	events, err := m.store.Events(0)
	if err != nil {
		return nil, err
	}
	for i := range events {
		ev := &events[i]
		if ev.Type != "runtime_state" {
			continue
		}
		ts, err := time.Parse(time.RFC3339, ev.TS)
		if err != nil || now.Sub(ts) > rateLimitCooldown {
			continue
		}
		var d struct {
			State      string `json:"state"`
			QuotaGroup string `json:"quota_group"`
		}
		decodeData(ev, &d)
		if d.State == string(runtime.RateLimited) && d.QuotaGroup != "" {
			out[d.QuotaGroup] = true
		}
	}
	return out, nil
}

// exhaustFallback blocks the task once so the coordinator decides how to
// continue. A stable request id makes a retried tick a no-op, and the block
// event is what wakes the coordinator.
func (m *Monitor) exhaustFallback(t *board.Task, mem *board.Member, match adapter.RateLimitMatch, why string) error {
	detail := fmt.Sprintf("Member %s (agent %s) matched rate-limit pattern %q: %s. Monitor paused automatic handoffs for the Coordinator to review.",
		mem.ID, mem.Agent, match.Pattern, why)
	raw, err := json.Marshal(map[string]any{"reason": "fallback_exhausted"})
	if err != nil {
		return err
	}
	_, err = m.store.Append(board.Request{
		RequestID: fmt.Sprintf("monitor:fallback_exhausted:%s:%d", t.ID, t.Epoch),
		From:      board.ActorMonitor,
		Type:      "block",
		Task:      t.ID,
		Body:      detail,
		Data:      raw,
	})
	if err != nil && board.CodeOf(err) == board.StateConflict {
		return nil
	}
	return err
}

// transferRetryable reports whether a failed transfer can be attempted again.
// It cannot once the member was stopped: health skips stopped members, so the
// half-completed transfer needs a person. It also cannot once the attempt
// moved on, because the handoff itself was recorded.
func (m *Monitor) transferRetryable(task, member string, epoch int, agent string) (bool, error) {
	st, err := m.store.State()
	if err != nil {
		return false, err
	}
	t := st.Tasks[task]
	mem := st.Members[member]
	if t == nil || len(t.Attempts) == 0 || mem == nil || mem.Stopped {
		return false, nil
	}
	cur := t.Attempts[len(t.Attempts)-1]
	return cur.Epoch == epoch && cur.Worker == member && cur.Agent == agent, nil
}

// notifyFallbackFailure tells the coordinator that the authorized transfer
// could not be carried out. The same failure on the same epoch is written once.
func (m *Monitor) notifyFallbackFailure(t *board.Task, member, agent string, cause error, retry bool) error {
	sum := fnv.New64a()
	_, _ = sum.Write([]byte(cause.Error()))
	next := "The health check will retry after the cooldown. Inspect the terminal if it keeps failing."
	if !retry {
		next = "The member stopped or the task changed. Inspect the terminal before resuming."
	}
	body := fmt.Sprintf("Task %s (worker %s) was rate limited. Automatic handoff to %s failed: %v. %s",
		t.ID, member, agent, cause, next)
	_, err := m.store.Append(board.Request{
		RequestID: fmt.Sprintf("monitor:fallback_failed:%s:%d:%s:%x", t.ID, t.Epoch, agent, sum.Sum64()),
		From:      board.ActorMonitor,
		To:        []string{board.ActorCoordinator},
		Type:      "note",
		Task:      t.ID,
		Body:      body,
	})
	return err
}
