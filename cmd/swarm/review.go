package main

import (
	"context"
	"encoding/json"
	"fmt"

	"rex-swarm/internal/board"
	"rex-swarm/internal/monitor"
)

// assignReview serializes worktree preparation for manual and automatic
// assignments with member startup and teardown.
func (c *cli) assignReview(ctx context.Context, store *board.Store, id string, d board.ReviewAssignment) error {
	actor, err := c.member()
	if err != nil {
		return err
	}
	if actor != board.ActorCoordinator && actor != board.ActorMonitor {
		return &board.Error{Code: board.Unauthorized, Msg: "review assign requires coordinator or monitor"}
	}
	automatic := d.VerifierGeneration != 0
	lock := lockMemberLaunch
	if automatic {
		lock = tryMemberLaunchLock
	}
	unlock, err := lock(store)
	if err != nil {
		return err
	}
	if unlock == nil || ctx.Err() != nil {
		if unlock != nil {
			unlock()
		}
		return conflict("review assignment deferred")
	}
	defer unlock()
	s, err := store.State()
	if err != nil {
		return err
	}
	if automatic && (s.Control.Stopped || board.TerminalPhase(s.Phase)) {
		return conflict("review scheduling is stopped")
	}
	t, err := currentEvidence(s, id)
	if err != nil {
		return err
	}
	if !automatic {
		if t.State != board.ReviewPending {
			return conflict("task %s is %s, not review_pending", id, t.State)
		}
		mem := s.Members[d.Verifier]
		if mem == nil || mem.Role != board.RoleVerifier || mem.Worktree == "" {
			return conflict("%s is not a verifier with a managed worktree; start it with swarm member start", d.Verifier)
		}
		d.EvidenceID, d.VerifierGeneration = t.Evidence.ID, mem.Generation
		if ev, err := c.replayedRequest(s, store, "review_assign", id, func(ev *board.Event) bool {
			var old board.ReviewAssignment
			return json.Unmarshal(ev.Data, &old) == nil && old.Verifier == d.Verifier && old.EvidenceID == d.EvidenceID
		}); err != nil || ev != nil {
			if err == nil {
				c.printSubmit(board.Result{EventID: ev.ID, Duplicate: true}, nil, nil)
			}
			return err
		}
	}
	if err := s.CheckReviewAssignment(t, d, actor == board.ActorMonitor); err != nil {
		return err
	}
	if err := prepareReview(s, d.Verifier, t.Evidence.HeadCommit); err != nil {
		if automatic {
			return &monitor.ReviewPreparationError{Err: err}
		}
		return err
	}
	var requestID string
	if automatic {
		// A handoff or invalidation can requeue the same evidence. The board
		// revision identifies the state in which this assignment was prepared.
		requestID = fmt.Sprintf("review-assign:%d:%d:%s:%d:%d", s.LastEventID, d.EvidenceID, d.Verifier, d.VerifierGeneration, d.Replaces)
	}
	return c.submit(store, board.Request{Type: "review_assign", Task: id}, d, requestID)
}

// Scope start and verdict retries to a review, since the same evidence can
// be reopened. Preserve the old key for retries within an existing review.
func (c *cli) reviewCommandID(s *board.State, t *board.Task, member, command string) (string, int64) {
	if c.requestID != "" {
		// Keep the payload compatible with caller-provided keys in old logs.
		return "", 0
	}
	id := fmt.Sprintf("%s:%d", command, t.Evidence.ID)
	if s.Requests[member+":"+id].EventID > t.Review.ID {
		return id, 0
	}
	return fmt.Sprintf("%s:review:%d", command, t.Review.ID), t.Review.ID
}

type inboxReview struct {
	Task            string       `json:"task"`
	Evidence        *board.Event `json:"evidence"`
	PreviousVerdict *board.Event `json:"previous_verdict,omitempty"`
}

func verifierInboxReviews(s *board.State, member string, events []board.Event) []inboxReview {
	changes := board.LastReviewChanges(events)
	current := map[int64]*board.Task{}
	for _, t := range s.Tasks {
		if t.Evidence != nil && inReview(t) && t.Review.Verifier == member {
			current[t.Evidence.ID] = t
		}
	}
	var reviews []inboxReview
	for i := range events {
		ev := &events[i]
		if t := current[ev.ID]; t != nil {
			last := changes[t.ID]
			if last != nil && last.ID >= ev.ID {
				last = nil
			}
			reviews = append(reviews, inboxReview{Task: t.ID, Evidence: ev, PreviousVerdict: last})
		}
	}
	return reviews
}
