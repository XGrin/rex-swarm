package board

// applyStall records a monitor stall nudge without altering any task state.
func applyStall(s *State, ev *Event) error {
	if err := requireActor(ev, ActorMonitor); err != nil {
		return err
	}
	var d struct {
		Target string `json:"target"`
		Reason string `json:"reason"`
		Key    string `json:"key,omitempty"`
		BizID  int64  `json:"biz_id,omitempty"`
		RSID   int64  `json:"rs_id,omitempty"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	if d.Target == "" {
		return errf(InvalidArgument, "stall requires target")
	}
	if d.Target != ActorCoordinator {
		if _, err := getMember(s, d.Target); err != nil {
			return err
		}
	}
	if d.Reason == "" {
		return errf(InvalidArgument, "stall requires reason")
	}
	return nil
}
