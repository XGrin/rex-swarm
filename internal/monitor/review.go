package monitor

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
)

// ReviewPreparationError identifies a failure that occurred while preparing
// the verifier's worktree. Lock contention and stale board state are separate.
type ReviewPreparationError struct{ Err error }

func (e *ReviewPreparationError) Error() string { return e.Err.Error() }
func (e *ReviewPreparationError) Unwrap() error { return e.Err }

type reviewPrepRetry struct {
	generation int
	after      time.Time
}

// scheduleReviews consumes the evidence queue in submission order. It uses
// only existing verifier slots, and leaves execution to the delivery path.
func (m *Monitor) scheduleReviews(ctx context.Context) error {
	if m.cfg.AssignReview == nil {
		return nil
	}
	st, err := m.store.State()
	if err != nil {
		return err
	}
	if st.Control.Stopped || board.TerminalPhase(st.Phase) {
		return nil
	}
	var queue []*board.Task
	for _, t := range st.Tasks {
		if t.State != board.ReviewPending || t.Evidence == nil {
			continue
		}
		if t.Review == nil || reviewNeedsMove(st, t) {
			queue = append(queue, t)
		}
	}
	if len(queue) == 0 {
		return nil
	}
	pool := m.reviewPool(st)
	if len(pool) == 0 {
		return nil
	}
	slices.SortFunc(queue, func(a, b *board.Task) int { return cmp.Compare(a.Evidence.ID, b.Evidence.ID) })

	events, err := m.store.Events(0)
	if err != nil {
		return err
	}
	lastChanges := board.LastReviewChanges(events)
	index := indexEvents(events)
	now := m.cfg.Now()
	wakeable := map[string]bool{}
	used := map[string]bool{}
	for _, t := range queue {
		if ctx.Err() != nil {
			return nil
		}
		candidates := pool
		var preferred string
		if last := lastChanges[t.ID]; last != nil && last.ID < t.Evidence.ID {
			// A reused member ID after a restart has a newer registration.
			// Check the last actual delivery as well as the member generation.
			i := slices.IndexFunc(pool, func(mem *board.Member) bool {
				return mem.ID == last.From && mem.RegisterEventID > 0 && mem.RegisterEventID < last.ID &&
					previousTaskOfMember(st, index, mem, st.LastEventID+1) == t.ID
			})
			if i >= 0 {
				preferred = pool[i].ID
				if i > 0 {
					candidates = slices.Clone(pool)
					copy(candidates[1:i+1], pool[:i])
					candidates[0] = pool[i]
				}
			}
		}
		for _, mem := range candidates {
			if used[mem.ID] {
				continue
			}
			retry := m.reviewPrepRetries[mem.ID]
			if retry.generation == mem.Generation && now.Before(retry.after) {
				continue
			}
			d := board.ReviewAssignment{EvidenceID: t.Evidence.ID, Verifier: mem.ID, VerifierGeneration: mem.Generation}
			if t.Review != nil {
				d.Replaces = t.Review.ID
			}
			if err := st.CheckReviewAssignment(t, d, true); err != nil {
				continue
			}
			ready, sampled := wakeable[mem.ID]
			if !sampled {
				if !m.rexDue(mem.ID, now) {
					if mem.ID == preferred {
						// An old sample does not tell us whether the previous
						// verifier is still busy. Keep this review in the queue.
						break
					}
					continue
				}
				status := m.queryStatus(ctx, mem.SessionID, mem.BlockID)
				ready = status.Wakeable(mem.PID)
				wakeable[mem.ID] = ready
				if !ready {
					m.recordRexQuery(mem.ID, now, status.State)
				}
			}
			if !ready {
				continue
			}
			if err := m.cfg.AssignReview(ctx, t.ID, d); err != nil {
				var prep *ReviewPreparationError
				if errors.As(err, &prep) {
					if noteErr := m.reportReviewPreparation(t, mem, prep); noteErr != nil && fatal(noteErr) {
						return noteErr
					}
					m.reviewPrepRetries[mem.ID] = reviewPrepRetry{mem.Generation, m.cfg.Now().Add(m.cfg.HealthInterval)}
				}
				if fatal(err) {
					return err
				}
				continue
			}
			used[mem.ID] = true
			break
		}
	}
	return nil
}

func (m *Monitor) reportReviewPreparation(t *board.Task, mem *board.Member, cause error) error {
	reason := cause.Error()
	_, err := m.store.Append(board.Request{
		RequestID: fmt.Sprintf("monitor:review-preparation:%d:%s:%d:%x", t.Evidence.ID, mem.ID, mem.Generation, sha256.Sum256([]byte(reason))),
		From:      board.ActorMonitor,
		To:        []string{board.ActorCoordinator},
		Type:      "note",
		Task:      t.ID,
		Body:      fmt.Sprintf("Could not prepare %s's review worktree: %s", mem.ID, reason),
	})
	return err
}

func reviewNeedsMove(st *board.State, t *board.Task) bool {
	if !st.CanMoveReview(t) {
		return false
	}
	member := t.Review.Verifier
	mem := st.Members[member]
	return mem == nil || mem.Stopped || mem.RuntimeState == string(runtime.Exited) ||
		mem.RuntimeState == string(runtime.RateLimited) || st.VerifierBusy(member, t.ID)
}

func (m *Monitor) reviewPool(st *board.State) []*board.Member {
	var pool []*board.Member
	slots := ActiveSlots(st, "")
	for _, mem := range sortedMembers(st) {
		if mem.Role != board.RoleVerifier || mem.Worktree == "" || mem.Paused || mem.Stopped ||
			mem.RuntimeState == string(runtime.RateLimited) || st.MemberLaunches[mem.ID] != nil || st.VerifierBusy(mem.ID, "") {
			continue
		}
		if cfg := m.cfg.Registry; cfg != nil &&
			(!cfg.InPool(board.RoleVerifier, mem.Agent) || Capacity(cfg, slots, board.RoleVerifier, mem.Agent) != nil) {
			continue
		}
		inFlight := false
		for _, d := range st.MemberDeliveries(mem.ID) {
			switch d.State {
			case board.DeliveryPending, board.DeliveryIntent, board.DeliverySent, board.DeliveryUncertain:
				inFlight = true
			}
		}
		if !inFlight {
			pool = append(pool, mem)
		}
	}
	return pool
}

// Older boards can contain several assignments for the same verifier. Keep
// their extra pointers queued until a safe transfer or the current review ends.
func reviewDeliveryWaits(st *board.State, events map[int64]*board.Event, d *board.Delivery) bool {
	for _, id := range d.Sources {
		ev := events[id]
		if ev == nil || ev.Type != "review_assign" {
			continue
		}
		t := st.Tasks[ev.Task]
		if t != nil && t.Review != nil && t.Review.ID == id && t.State == board.ReviewPending &&
			st.VerifierBusy(d.Member, t.ID) {
			return true
		}
	}
	return false
}
