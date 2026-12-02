package board

// Delivery to the target branch (§12.4, §6): a gate fixes the commit to
// deliver after the full integration test passed, the user approves exactly
// that commit and target head, and Core records the fast-forward.

// Gate is the commit the swarm proposes to deliver.
type Gate struct {
	EventID    int64  `json:"event_id"`
	Commit     string `json:"commit"`
	TargetHead string `json:"target_head"`
}

// Approval is the user's authorization to deliver Gate.Commit onto the
// target branch while it is still at TargetHead.
type Approval struct {
	EventID    int64  `json:"event_id"`
	Commit     string `json:"commit"`
	TargetHead string `json:"target_head"`
}

type gateData struct {
	Commit     string `json:"commit"`
	TargetHead string `json:"target_head"`
	TestExit   *int   `json:"test_exit_code"`
	TestLog    string `json:"test_log"`
}

func applyGate(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCore, ActorCoordinator); err != nil {
		return err
	}
	var d gateData
	if err := decode(ev, &d); err != nil {
		return err
	}
	if s.Phase != PhaseActive && s.Phase != PhaseAwaitingApproval {
		return errf(StateConflict, "gate is not allowed while the swarm is %s", s.Phase)
	}
	if d.Commit == "" || d.TargetHead == "" || d.TestExit == nil {
		return errf(InvalidArgument, "gate requires commit, target_head and test_exit_code")
	}
	if *d.TestExit != 0 {
		return errf(StateConflict, "integration tests failed with exit code %d", *d.TestExit)
	}
	if d.Commit != s.Swarm.IntegrationHead {
		return errf(StaleEvidence, "integration branch is at %s, not %s", s.Swarm.IntegrationHead, d.Commit)
	}
	if !readyToDeliver(s) {
		return errf(StateConflict, "every task that is not cancelled must be integrated")
	}
	s.Swarm.Gate = &Gate{EventID: ev.ID, Commit: d.Commit, TargetHead: d.TargetHead}
	s.Swarm.Approval = nil
	s.Phase = PhaseAwaitingApproval
	return nil
}

// readyToDeliver reports whether at least one task is integrated and every
// other task is integrated or cancelled.
func readyToDeliver(s *State) bool {
	integrated := 0
	for _, t := range s.Tasks {
		switch t.State {
		case Integrated:
			integrated++
		case Cancelled:
		default:
			return false
		}
	}
	return integrated > 0
}

func applyApprove(s *State, ev *Event) error {
	// Only the user may authorize changing the target branch.
	if err := requireActor(ev, ActorUser); err != nil {
		return err
	}
	var d struct {
		Commit string `json:"commit"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	if s.Phase != PhaseAwaitingApproval || s.Swarm.Gate == nil {
		return errf(StateConflict, "nothing is awaiting approval")
	}
	if d.Commit != s.Swarm.Gate.Commit {
		return errf(StaleEvidence, "the commit awaiting approval is %s", s.Swarm.Gate.Commit)
	}
	s.Swarm.Approval = &Approval{EventID: ev.ID, Commit: d.Commit, TargetHead: s.Swarm.Gate.TargetHead}
	return nil
}

func applyMerged(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCore, ActorCoordinator); err != nil {
		return err
	}
	var d struct {
		Commit     string `json:"commit"`
		TargetHead string `json:"previous_target_head"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	a := s.Swarm.Approval
	if s.Phase != PhaseAwaitingApproval || a == nil {
		return errf(StateConflict, "delivery has not been approved")
	}
	if d.Commit != a.Commit || d.TargetHead != a.TargetHead {
		return errf(StaleEvidence, "approval covers %s on top of %s", a.Commit, a.TargetHead)
	}
	s.Phase = PhaseCompleted
	return nil
}

// reopenIfChanged returns an awaiting swarm to active when the state the gate
// checked no longer holds: a task left integrated, a task was added, or the
// integration branch moved.
func reopenIfChanged(s *State) {
	if s.Phase != PhaseAwaitingApproval {
		return
	}
	if readyToDeliver(s) && s.Swarm.Gate != nil && s.Swarm.Gate.Commit == s.Swarm.IntegrationHead {
		return
	}
	s.Phase = PhaseActive
	s.Swarm.Gate, s.Swarm.Approval = nil, nil
}
