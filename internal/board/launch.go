package board

import (
	"path/filepath"

	"rex-swarm/internal/task"
)

// MemberLaunch records the authority and location of a launch before it
// changes a worktree or opens a Rex pane.
type MemberLaunch struct {
	ID              int64  `json:"id,omitempty"`
	From            string `json:"from,omitempty"`
	Member          string `json:"member"`
	Role            string `json:"role"`
	Agent           string `json:"agent"`
	Generation      int    `json:"generation"`
	Worktree        string `json:"worktree"`
	Task            string `json:"task,omitempty"`
	Epoch           int    `json:"epoch,omitempty"`
	Marker          string `json:"marker"`
	RegisterRequest string `json:"register_request"`
	Reason          string `json:"reason,omitempty"`
	Replaces        int64  `json:"replaces,omitempty"`
}

func applyMemberLaunch(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCore, ActorCoordinator); err != nil {
		return err
	}
	var launch MemberLaunch
	if err := decode(ev, &launch); err != nil {
		return err
	}
	validMember := (launch.Role == RoleWorker || launch.Role == RoleVerifier) && isMember(launch.Member) ||
		launch.Role == RoleCoordinator && launch.Member == ActorCoordinator
	if !validMember || launch.Agent == "" || !filepath.IsAbs(launch.Worktree) ||
		!task.ValidID(launch.Marker) || launch.RegisterRequest == "" {
		return errf(InvalidArgument, "member_launch requires member, role, agent, worktree, marker and registration request")
	}
	if _, used := s.Requests[launch.RegisterRequest]; used || launch.RegisterRequest == ev.RequestID {
		return errf(InvalidArgument, "registration request is already in use")
	}
	var previous int64
	if pending := s.MemberLaunches[launch.Member]; pending != nil {
		previous = pending.ID
		// Keep an abandoned path in the resource inventory when the operator
		// retries with a different worktree root.
		if pending.Worktree != launch.Worktree {
			s.retainLaunchWorktree(pending)
		}
	}
	for id, pending := range s.MemberLaunches {
		if id != launch.Member && launch.RegisterRequest == pending.RegisterRequest {
			return errf(StateConflict, "registration request is reserved by the launch of %s", id)
		}
	}
	if launch.Replaces != previous {
		return errf(StateConflict, "member %s already has an unresolved launch", launch.Member)
	}
	if err := launch.Check(s); err != nil {
		return err
	}
	if s.MemberLaunches == nil {
		s.MemberLaunches = map[string]*MemberLaunch{}
	}
	launch.ID, launch.From = ev.ID, ev.From
	s.MemberLaunches[launch.Member] = &launch
	return nil
}

func applyMemberLaunchCancel(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCore, ActorCoordinator); err != nil {
		return err
	}
	var d struct {
		memberRef
		LaunchID int64 `json:"launch_id"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	launch := s.MemberLaunches[d.Member]
	if launch == nil || launch.ID != d.LaunchID {
		return errf(StateConflict, "launch %d of %s is no longer pending", d.LaunchID, d.Member)
	}
	s.retainLaunchWorktree(launch)
	s.resolveMemberLaunch(d.Member)
	return nil
}

func (s *State) retainLaunchWorktree(launch *MemberLaunch) {
	if launch.Role == RoleCoordinator {
		return
	}
	if s.CancelledLaunchWorktrees == nil {
		s.CancelledLaunchWorktrees = map[string]bool{}
	}
	s.CancelledLaunchWorktrees[launch.Worktree] = true
}

func (s *State) resolveMemberLaunch(member string) {
	delete(s.MemberLaunches, member)
	if len(s.MemberLaunches) == 0 {
		s.MemberLaunches = nil
	}
}

func checkMemberLaunches(s *State, members ...string) error {
	for _, member := range members {
		if s.MemberLaunches[member] != nil {
			return errf(StateConflict, "member %s has an unresolved launch", member)
		}
	}
	return nil
}

// Check confirms the launch still has the authority it recorded.
func (l *MemberLaunch) Check(s *State) error {
	generation := 1
	if current := s.Members[l.Member]; current != nil {
		generation = current.Generation + 1
		if current.Role != l.Role {
			return errf(StateConflict, "member %s is already a %s", l.Member, current.Role)
		}
	}
	if l.Generation != generation {
		return errf(StaleEpoch, "member %s launch is for an earlier generation", l.Member)
	}
	if l.Role == RoleWorker {
		t := s.Tasks[l.Task]
		if t == nil || t.Epoch != l.Epoch || t.current() == nil || t.current().Worker != l.Member {
			return errf(StaleEpoch, "member %s no longer holds task %s in launch epoch %d", l.Member, l.Task, l.Epoch)
		}
		switch t.State {
		case Assigned, Running, ChangesRequested, Blocked:
		default:
			return errf(StateConflict, "member %s cannot start work while task %s is %s", l.Member, l.Task, t.State)
		}
	}
	return nil
}
