package monitor

import (
	"fmt"

	"rex-swarm/internal/board"
	"rex-swarm/internal/registry"
)

// Slot is one worker or verifier place counted against the registry's
// concurrency limits.
type Slot struct {
	Role  string
	Agent string
}

// ActiveSlots collects the places the registry counts: registered worker and
// verifier members, plus assigned or running tasks whose worker has not been
// registered yet, so an intended start is counted before it happens. A stopped
// member holds no place. excludeTask names a task being handed off, so its
// outgoing worker does not block the replacement.
func ActiveSlots(st *board.State, excludeTask string) map[string]Slot {
	active := map[string]Slot{}
	for _, m := range st.Members {
		if m.Stopped {
			continue
		}
		if m.Role == board.RoleWorker || m.Role == board.RoleVerifier {
			active[m.ID] = Slot{Role: m.Role, Agent: m.Agent}
		}
	}
	for _, t := range st.Tasks {
		if t.ID == excludeTask || len(t.Attempts) == 0 {
			continue
		}
		counts := t.State == board.Assigned || t.State == board.Running ||
			(t.State == board.Blocked && t.Resume != nil && (t.Resume.State == board.Assigned || t.Resume.State == board.Running))
		if !counts {
			continue
		}
		cur := t.Attempts[len(t.Attempts)-1]
		if _, registered := st.Members[cur.Worker]; registered {
			continue
		}
		if _, exists := active[cur.Worker]; !exists {
			active[cur.Worker] = Slot{Role: board.RoleWorker, Agent: cur.Agent}
		}
	}
	return active
}

// Capacity checks the worker/verifier pool, agent and quota-group caps against
// slots, which already include the acting member's own place. A zero cap means
// unlimited. This is the single implementation of the registry's concurrency
// semantics for the CLI and the Monitor alike.
func Capacity(reg *registry.Config, slots map[string]Slot, role, agent string) error {
	ag, ok := reg.AgentByID(agent)
	if !ok {
		return fmt.Errorf("unknown agent %q", agent)
	}
	if cap := reg.PoolMaxConcurrent(role); cap > 0 {
		n := 0
		for _, sl := range slots {
			if sl.Role == role {
				n++
			}
		}
		if n > cap {
			return fmt.Errorf("%s concurrency limit reached (%d/%d)", role, n-1, cap)
		}
	}
	if ag.MaxConcurrent > 0 {
		n := 0
		for _, sl := range slots {
			if sl.Agent == agent {
				n++
			}
		}
		if n > ag.MaxConcurrent {
			return fmt.Errorf("agent %s concurrency limit reached (%d/%d)", agent, n-1, ag.MaxConcurrent)
		}
	}
	if ag.QuotaGroup != "" {
		if cap := reg.QuotaGroupMaxConcurrent(ag.QuotaGroup); cap > 0 {
			n := 0
			for _, sl := range slots {
				if other, ok := reg.AgentByID(sl.Agent); ok && other.QuotaGroup == ag.QuotaGroup {
					n++
				}
			}
			if n > cap {
				return fmt.Errorf("quota group %s concurrency limit reached (%d/%d)", ag.QuotaGroup, n-1, cap)
			}
		}
	}
	return nil
}
