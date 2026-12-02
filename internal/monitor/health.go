package monitor

import (
	"context"
	"time"

	"rex-swarm/internal/adapter"
	"rex-swarm/internal/runtime"
)

func (m *Monitor) queryStatus(ctx context.Context, session, block string) runtime.Status {
	qctx, cancel := context.WithTimeout(ctx, m.cfg.StatusTimeout)
	defer cancel()
	return m.rt.Status(qctx, session, block)
}

func (m *Monitor) submitWithTimeout(ctx context.Context, session, block, text string) (runtime.SubmitResult, string) {
	sctx, cancel := context.WithTimeout(ctx, m.cfg.SubmitTimeout)
	defer cancel()
	return m.rt.Submit(sctx, session, block, text)
}

// rexDue reports whether member is eligible for a Rex status query in dispatch,
// enforcing RexInterval and exponential backoff after Unknown/Failed results.
func (m *Monitor) rexDue(member string, now time.Time) bool {
	last, ok := m.lastRex[member]
	if !ok || now.Equal(last) {
		return true
	}
	wait := m.cfg.RexInterval
	if fails := m.rexFailures[member]; fails > 0 {
		shift := fails
		if shift > 4 {
			shift = 4
		}
		wait = m.cfg.RexInterval << shift
		capWait := m.cfg.HealthInterval
		if minCap := m.cfg.RexInterval * 8; minCap > capWait {
			capWait = minCap
		}
		if wait > capWait {
			wait = capWait
		}
	}
	return now.Sub(last) >= wait
}

func (m *Monitor) recordRexQuery(member string, now time.Time, state runtime.State) {
	m.lastRex[member] = now
	if state == runtime.Unknown {
		m.rexFailures[member]++
		return
	}
	m.rexFailures[member] = 0
}

func (m *Monitor) recordSubmitResult(member string, res runtime.SubmitResult) {
	if res == runtime.Failed {
		m.rexFailures[member]++
		return
	}
	if res == runtime.Sent {
		m.rexFailures[member] = 0
	}
}

// health polls all active (non-stopped, non-paused) members on HealthInterval,
// recording runtime_state transitions (including exited and unknown).
func (m *Monitor) health(ctx context.Context) error {
	now := m.cfg.Now()
	if !m.lastHealth.IsZero() && now.Sub(m.lastHealth) < m.cfg.HealthInterval {
		return nil
	}
	m.lastHealth = now

	st, err := m.store.State()
	if err != nil {
		return err
	}
	for _, mem := range sortedMembers(st) {
		if mem.Stopped || mem.Paused || st.MemberLaunches[mem.ID] != nil {
			continue
		}
		status := m.queryStatus(ctx, mem.SessionID, mem.BlockID)
		m.lastStatus[mem.ID] = status
		if status.State == runtime.Busy {
			m.lastBusyAt = now
		}
		// A measured quota pattern outranks the structured state: a harness
		// that refuses a turn usually reports idle again right after the
		// error, so the capture is the only explicit signal.
		match := m.classify(ctx, mem, status)
		if match.Kind == adapter.RateLimitExceeded {
			if err := m.observeRateLimited(st, mem, match); err != nil {
				if fatal(err) {
					return err
				}
				continue
			}
			if st, err = m.store.State(); err != nil {
				return err
			}
			if err := m.handoffFallback(ctx, st, mem, match); err != nil && fatal(err) {
				return err
			}
			continue
		}
		if err := m.observe(st, mem, status); err != nil {
			if fatal(err) {
				return err
			}
			continue
		}
		if string(status.State) != mem.RuntimeState {
			if st, err = m.store.State(); err != nil {
				return err
			}
		}
		if match.Kind == adapter.RateLimitAuth {
			if err := m.notifyAuth(st, mem, match); err != nil && fatal(err) {
				return err
			}
		}
	}
	return nil
}
