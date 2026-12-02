package board

import (
	"encoding/json"
	"slices"
)

// ReviewAssignment identifies the evidence and the member generation whose
// worktree was prepared. Replaces names an older, unsent assignment.
type ReviewAssignment struct {
	EvidenceID         int64  `json:"evidence_id"`
	Verifier           string `json:"verifier"`
	VerifierGeneration int    `json:"verifier_generation,omitempty"`
	Replaces           int64  `json:"replaces_review_id,omitempty"`
}

func (s *State) VerifierBusy(member, exceptTask string) bool {
	for _, t := range s.Tasks {
		if t.ID != exceptTask && !terminalTask(t.State) && t.Review != nil &&
			t.Review.Verifier == member && t.Review.State != ReviewDone {
			return true
		}
	}
	return false
}

// CanMoveReview reports whether an assignment can be replaced without
// withdrawing work that may already have reached the previous verifier.
func (s *State) CanMoveReview(t *Task) bool {
	if t.State != ReviewPending || t.Review == nil || t.Review.State != ReviewAssigned {
		return false
	}
	for _, d := range s.Deliveries {
		if d.Member == t.Review.Verifier && slices.Contains(d.Sources, t.Review.ID) &&
			(d.State != DeliveryPending || d.Retries > 0 || d.SentAt != "") {
			return false
		}
	}
	return true
}

// CheckReviewAssignment is also run before the CLI changes the worktree.
func (s *State) CheckReviewAssignment(t *Task, d ReviewAssignment, automatic bool) error {
	if t.State != ReviewPending {
		return errf(StateConflict, "review_assign is not allowed while task %s is %s", t.ID, t.State)
	}
	if err := checkEvidence(t, d.EvidenceID); err != nil {
		return err
	}
	if !isMember(d.Verifier) {
		return errf(InvalidArgument, "invalid verifier %q", d.Verifier)
	}
	if err := checkMemberLaunches(s, d.Verifier); err != nil {
		return err
	}
	if t.hadWorker(d.Verifier) {
		return errf(Unauthorized, "%s worked on %s and cannot verify it", d.Verifier, t.ID)
	}
	if d.Replaces == 0 {
		if t.Review != nil {
			return errf(StateConflict, "task %s already has verifier %s", t.ID, t.Review.Verifier)
		}
	} else if !s.CanMoveReview(t) || t.Review.ID != d.Replaces || t.Review.Verifier == d.Verifier {
		return errf(StateConflict, "review %d of %s cannot be replaced", d.Replaces, t.ID)
	}
	// Historical events predate generation checks and may include more than
	// one assignment for a verifier. They must still replay from the log.
	if d.VerifierGeneration != 0 || d.Replaces != 0 {
		m := s.Members[d.Verifier]
		if m == nil || m.Role != RoleVerifier || m.Generation != d.VerifierGeneration {
			return errf(StateConflict, "verifier %s is no longer registered in generation %d", d.Verifier, d.VerifierGeneration)
		}
		if m.Stopped {
			return errf(StateConflict, "verifier %s is stopped", d.Verifier)
		}
		if automatic && m.Paused {
			return errf(StateConflict, "verifier %s is paused", d.Verifier)
		}
		if s.VerifierBusy(d.Verifier, t.ID) {
			return errf(StateConflict, "verifier %s already holds an open review", d.Verifier)
		}
	}
	return nil
}

func (s *State) withdrawReviewDelivery(review *Review) {
	for _, d := range s.Deliveries {
		if d.Member != review.Verifier || !slices.Contains(d.Sources, review.ID) {
			continue
		}
		if len(d.Sources) == 1 {
			d.State, d.Reason = DeliveryCancelled, "review reassigned before delivery"
		} else {
			d.Sources = slices.DeleteFunc(d.Sources, func(id int64) bool { return id == review.ID })
		}
	}
}

// LastReviewChanges retains the previous rejection even after the next
// evidence supersedes the review in the state snapshot.
func LastReviewChanges(events []Event) map[string]*Event {
	last := map[string]*Event{}
	for i := range events {
		ev := &events[i]
		if ev.Type != "verdict" {
			continue
		}
		var d struct {
			Result string `json:"result"`
		}
		if json.Unmarshal(ev.Data, &d) != nil {
			continue
		}
		switch d.Result {
		case "changes":
			last[ev.Task] = ev
		case "pass":
			delete(last, ev.Task)
		}
	}
	return last
}
