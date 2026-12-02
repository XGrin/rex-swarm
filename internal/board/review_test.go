package board

import "testing"

func TestVerifierBusyCountsOpenReviews(t *testing.T) {
	task := &Task{ID: "T1", State: Blocked, Review: &Review{Verifier: "v1", State: ReviewReviewing}}
	s := &State{Tasks: map[string]*Task{task.ID: task}}
	if !s.VerifierBusy("v1", "") || s.VerifierBusy("v1", task.ID) || s.VerifierBusy("v2", "") {
		t.Fatal("blocked review should occupy only its own verifier on other tasks")
	}
	task.State = Cancelled
	if s.VerifierBusy("v1", "") {
		t.Fatal("cancelled task should release the verifier")
	}
	task.State, task.Review.State = Verified, ReviewDone
	if s.VerifierBusy("v1", "") {
		t.Fatal("completed review should release the verifier")
	}
}

func TestCanMoveReviewRequiresUnsentDelivery(t *testing.T) {
	task := &Task{State: ReviewPending, Review: &Review{ID: 7, Verifier: "v1", State: ReviewAssigned}}
	delivery := &Delivery{Member: "v1", Sources: []int64{task.Review.ID}}
	s := &State{Deliveries: map[int64]*Delivery{8: delivery}}
	for _, tc := range []struct {
		name   string
		state  string
		sentAt string
		retry  int
		want   bool
	}{
		{"pending", DeliveryPending, "", 0, true},
		{"sending", DeliveryIntent, "", 0, false},
		{"sent", DeliverySent, "sent", 0, false},
		{"acknowledged", DeliveryAcked, "", 0, false},
		{"uncertain", DeliveryUncertain, "", 0, false},
		{"uncertain retry", DeliveryPending, "", 1, false},
		{"retained send history", DeliveryPending, "sent", 0, false},
		{"cancelled after re-register", DeliveryCancelled, "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delivery.State, delivery.SentAt, delivery.Retries = tc.state, tc.sentAt, tc.retry
			if got := s.CanMoveReview(task); got != tc.want {
				t.Fatalf("CanMoveReview = %t, want %t", got, tc.want)
			}
		})
	}
}
