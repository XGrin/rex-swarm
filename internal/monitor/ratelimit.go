package monitor

import (
	"context"
	"fmt"
	"time"

	"rex-swarm/internal/adapter"
	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
)

const (
	defaultCaptureLines = 200
	// rateLimitCooldown keeps a quota group out of fallback selection for ten
	// minutes after it proved rate limited, so the Monitor never ping-pongs
	// between two agents that share the same exhausted quota (§13.2).
	rateLimitCooldown = 10 * time.Minute
)

// reprieve is how long a failed transfer is not retried. The board events use
// stable request ids, so retrying after this window cannot duplicate a step.
const reprieve = time.Minute

func rateLimitKey(mem *board.Member) string {
	return fmt.Sprintf("%s:%d", mem.ID, mem.Generation)
}

// adapterFor returns the adapter that declares mem's harness. Without a
// registry the agent name is the harness name, the pre-registry convention.
func (m *Monitor) adapterFor(mem *board.Member) *adapter.Adapter {
	if m.cfg.Adapters == nil {
		return nil
	}
	harness := mem.Agent
	if m.cfg.Registry != nil {
		if ag, ok := m.cfg.Registry.AgentByID(mem.Agent); ok {
			harness = ag.Harness
		}
	}
	return m.cfg.Adapters[harness]
}

// classify captures a non-busy member's terminal when its adapter declares
// measured patterns. Busy terminals are working, and an exited one has nothing
// left to act on, so neither is read.
func (m *Monitor) classify(ctx context.Context, mem *board.Member, status runtime.Status) adapter.RateLimitMatch {
	ad := m.adapterFor(mem)
	if ad == nil || ad.RateLimit.Empty() {
		return adapter.RateLimitMatch{}
	}
	switch status.State {
	case runtime.Busy, runtime.Exited:
		return adapter.RateLimitMatch{}
	}
	limit := m.cfg.CaptureLines
	if limit <= 0 {
		limit = defaultCaptureLines
	}
	cctx, cancel := context.WithTimeout(ctx, m.cfg.StatusTimeout)
	defer cancel()
	text, err := m.rt.Capture(cctx, mem.SessionID, mem.BlockID, limit)
	if err != nil {
		return adapter.RateLimitMatch{}
	}
	return ad.ClassifyRateLimit(text)
}

// observeRateLimited records runtime_state=rate_limited with the matched
// reason and the agent's quota group. The board is the record: when it already
// carries the same state and reason, nothing is written, so a Monitor restart
// neither duplicates the event nor refreshes the quota-group cooldown.
func (m *Monitor) observeRateLimited(st *board.State, mem *board.Member, match adapter.RateLimitMatch) error {
	if mem.RuntimeState == string(runtime.RateLimited) && mem.RuntimeReason == match.Pattern {
		return nil
	}
	group := ""
	if m.cfg.Registry != nil {
		if ag, ok := m.cfg.Registry.AgentByID(mem.Agent); ok {
			group = ag.QuotaGroup
		}
	}
	_, err := m.append(board.ActorMonitor, "runtime_state", "",
		fmt.Sprintf("monitor:rate:%s:%s:%d", rateLimitKey(mem), match.Pattern, st.LastEventID),
		map[string]any{"member": mem.ID, "generation": mem.Generation, "state": string(runtime.RateLimited),
			"reason": match.Pattern, "quota_group": group})
	return err
}

// notifyAuth tells the coordinator that a member's terminal shows an
// authentication or permission error. The Monitor never switches models for
// it: only a person can fix credentials. One note per pattern per generation.
func (m *Monitor) notifyAuth(st *board.State, mem *board.Member, match adapter.RateLimitMatch) error {
	body := fmt.Sprintf("Member %s (agent %s) matched the authentication or permission pattern %q. Check credentials before restarting or handing off.",
		mem.ID, mem.Agent, match.Pattern)
	task := ""
	if t := activeTaskOf(st, mem.ID); t != nil {
		task = t.ID
	}
	_, err := m.store.Append(board.Request{
		RequestID: fmt.Sprintf("monitor:auth:%s:%s", rateLimitKey(mem), match.Pattern),
		From:      board.ActorMonitor,
		To:        []string{board.ActorCoordinator},
		Type:      "note",
		Task:      task,
		Body:      body,
	})
	return err
}
