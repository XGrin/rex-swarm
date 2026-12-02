package board

// TeardownResource is one resource teardown looked at, as recorded on the
// board. Action is "closed", "removed" or "kept"; a kept resource always
// carries the reason why it was left alone.
type TeardownResource struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
}

const (
	// TeardownClosed and TeardownRemoved mark reclaimed resources.
	TeardownClosed  = "closed"
	TeardownRemoved = "removed"
	// TeardownKept marks a resource deliberately left behind.
	TeardownKept = "kept"
)

// applyStop persists the stop-scheduling control bit. It is not a phase:
// task states and the swarm phase stay untouched until teardown or resume.
func applyStop(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator, ActorUser); err != nil {
		return err
	}
	if len(ev.Data) != 0 {
		return errf(InvalidArgument, "stop carries no structured data")
	}
	if s.Control.Stopped {
		return errf(StateConflict, "swarm scheduling is already stopped")
	}
	s.Control.Stopped = true
	return nil
}

// applyResumeScheduling clears the stop bit. It only re-enables scheduling;
// tasks stay in whatever state they reached.
func applyResumeScheduling(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator, ActorUser); err != nil {
		return err
	}
	if len(ev.Data) != 0 {
		return errf(InvalidArgument, "resume_scheduling carries no structured data")
	}
	if !s.Control.Stopped {
		return errf(StateConflict, "swarm scheduling is not stopped")
	}
	s.Control.Stopped = false
	return nil
}

// applyTeardown records the resources teardown closed, removed or kept. The
// command itself performs the side effects; the event is the audit record and
// makes a repeated run safe to append again.
func applyTeardown(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator, ActorUser); err != nil {
		return err
	}
	if !s.Control.Stopped && !terminalPhase(s.Phase) {
		return errf(StateConflict, "teardown requires stopped scheduling or a completed, failed or cancelled swarm")
	}
	var d struct {
		Resources []TeardownResource `json:"resources"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	for _, r := range d.Resources {
		switch r.Action {
		case TeardownClosed, TeardownRemoved:
			if r.Reason != "" {
				return errf(InvalidArgument, "teardown %s %s carries no reason", r.Kind, r.Name)
			}
		case TeardownKept:
			if r.Reason == "" {
				return errf(InvalidArgument, "teardown kept %s %s must state a reason", r.Kind, r.Name)
			}
		default:
			return errf(InvalidArgument, "teardown action %q must be closed, removed or kept", r.Action)
		}
		if r.Kind == "" || r.Name == "" {
			return errf(InvalidArgument, "teardown resources require a kind and a name")
		}
		if r.Kind == "worktree" && r.Action == TeardownRemoved {
			delete(s.CancelledLaunchWorktrees, r.Name)
		}
	}
	if len(s.CancelledLaunchWorktrees) == 0 {
		s.CancelledLaunchWorktrees = nil
	}
	return nil
}
