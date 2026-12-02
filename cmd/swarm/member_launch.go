package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/gofrs/flock"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
)

// The launch lock spans Rex and Git operations, without holding the board's
// write lock. The OS releases it if the process doing the launch exits.
func tryMemberLaunchLock(store *board.Store) (func(), error) {
	lock := flock.New(filepath.Join(store.Dir(), ".member-launch.lock"), flock.SetPermissions(0o600))
	ok, err := lock.TryLock()
	if ok {
		return func() { _ = lock.Close() }, nil
	}
	_ = lock.Close()
	if err != nil {
		return nil, &board.Error{Code: board.IOError, Msg: fmt.Sprintf("member launch lock: %v", err)}
	}
	return nil, nil
}

func lockMemberLaunch(store *board.Store) (func(), error) {
	lock := flock.New(filepath.Join(store.Dir(), ".member-launch.lock"), flock.SetPermissions(0o600))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ok, err := lock.TryLockContext(ctx, 10*time.Millisecond)
	if ok {
		return func() { _ = lock.Close() }, nil
	}
	_ = lock.Close()
	if ctx.Err() != nil {
		return nil, conflict("timed out waiting for member start, recovery or teardown")
	}
	return nil, launchIO(err)
}

func launchIO(err error) error { return &board.Error{Code: board.IOError, Msg: err.Error()} }

func matchesRegistration(ev *board.Event, member, role, agent string) bool {
	var d struct {
		Member string `json:"member"`
		Role   string `json:"role"`
		Agent  string `json:"agent"`
	}
	return json.Unmarshal(ev.Data, &d) == nil && d.Member == member && d.Role == role && d.Agent == agent
}

func (c *cli) launchMember(store *board.Store, s *board.State, launch board.MemberLaunch, args []string,
	keepOpen, retry bool, beforeLaunch func() error) error {
	ctx := context.Background()
	rt := newTerminals(c.getenv("SWARM_REX_BIN"))
	member := launch.Member
	if pending := s.MemberLaunches[member]; pending != nil {
		spec := pendingLaunchSpec(s, pending)
		spec.CheckMoved = retry
		term, found, err := rt.Find(ctx, spec)
		if err != nil {
			return conflict("launch of %s needs inspection in Rex: %v", member, err)
		}
		if found {
			if pending.Role != launch.Role || pending.Agent != launch.Agent {
				return conflict("existing launch of %s uses %s and must be resolved first", member, pending.Agent)
			}
			if c.requestID != "" && c.requestID != pending.RegisterRequest {
				return conflict("--request-id does not match the pending launch of %s", member)
			}
			if err := pending.Check(s); err != nil {
				return conflict("launch %d of %s lost its assignment; close its Rex window and run swarm member launch-cancel --member %s", pending.ID, member, member)
			}
			return c.finishMemberLaunch(store, pending, term)
		}
		if !retry {
			return conflict("launch of %s is unresolved; inspect Rex before running the original command with --retry-launch", member)
		}
		launch.Replaces = pending.ID
	} else if retry {
		return conflict("member %s has no unresolved launch", member)
	}

	path := c.worktreePath(s.Swarm, member)
	if launch.Role == board.RoleCoordinator {
		path = s.Swarm.Repo
	}
	var err error
	launch.Worktree, err = filepath.Abs(path)
	if err != nil {
		return launchIO(err)
	}
	spec, err := c.launchSpec(s, member, launch.Role, launch.Worktree, args, keepOpen)
	if err != nil {
		return err
	}
	term, found, err := rt.Find(ctx, spec)
	if err != nil {
		return conflict("looking up member %s: %v", member, err)
	}
	if found {
		current := s.Members[member]
		if current != nil && current.Stopped {
			return conflict("member %s is stopped; close its previous Rex window before starting it again", member)
		}
		if current != nil && launch.Role == board.RoleCoordinator && current.BlockID != term.Block {
			return c.restoreCoordinatorWindow(store, launch, term)
		}
		if launch.Replaces != 0 || current == nil || current.BlockID != term.Block || current.PID != term.PID ||
			current.SessionID != "" && current.SessionID != term.Session || current.Agent != launch.Agent || current.Role != launch.Role {
			return conflict("window %s is occupied by an unconfirmed or different process; inspect it in Rex", spec.Name)
		}
		if _, err := c.prepareWorktree(s, member, launch.Role); err != nil {
			return err
		}
		return c.repeatMemberRegistration(current)
	}

	launch.Marker = "swarm-launch-" + randomID()
	launch.RegisterRequest = c.requestID
	if launch.RegisterRequest == "" {
		launch.RegisterRequest = launch.Marker + "-register"
	}
	recorder := *c
	recorder.requestID = launch.Marker
	res, err := recorder.appendReq(store, board.Request{Type: "member_launch"}, launch, "")
	if err != nil {
		return err
	}
	launch.ID = res.EventID
	launch.From, _ = c.member()
	spec.Marker = launch.Marker
	spec.Command[0] = "/usr/bin/env"
	failPreparation := func(cause error) error {
		_, err := c.actingAs(launch.From).appendReq(store, board.Request{Type: "member_launch_cancel"},
			launchCancelData(&launch), fmt.Sprintf("launch-preparation-failed:%d", launch.ID))
		if err != nil {
			return errors.Join(fmt.Errorf("launch %d of %s is pending verification: %w", launch.ID, member, cause), err)
		}
		return fmt.Errorf("launch %d of %s cancelled before Rex start: %w", launch.ID, member, cause)
	}
	if _, err := c.prepareWorktree(s, member, launch.Role); err != nil {
		return failPreparation(err)
	}
	if err := os.MkdirAll(logsDir(store.Dir(), member), 0o700); err != nil {
		return failPreparation(launchIO(err))
	}
	if beforeLaunch != nil {
		if err := beforeLaunch(); err != nil {
			return failPreparation(err)
		}
	}
	term, err = rt.Launch(ctx, spec)
	if err != nil {
		return launchIO(fmt.Errorf("starting %s; launch %d is pending verification: %w", member, launch.ID, err))
	}
	return c.finishMemberLaunch(store, &launch, term)
}

// A coordinator can join the board from another Rex terminal. Starting its
// dedicated window again may reuse the exact process it registered earlier.
func (c *cli) restoreCoordinatorWindow(store *board.Store, launch board.MemberLaunch, term runtime.Terminal) error {
	events, err := store.Events(0)
	if err != nil {
		return err
	}
	for _, ev := range slices.Backward(events) {
		if ev.Type != "member_register" || !matchesRegistration(&ev, launch.Member, launch.Role, launch.Agent) {
			continue
		}
		var d struct {
			BlockID   string `json:"block_id"`
			SessionID string `json:"session_id"`
			PID       int    `json:"pid"`
			Worktree  string `json:"worktree"`
		}
		if json.Unmarshal(ev.Data, &d) == nil && d.BlockID == term.Block && d.SessionID == term.Session &&
			d.PID == term.PID && d.Worktree == launch.Worktree {
			return c.submit(store, board.Request{Type: "member_register"}, map[string]any{
				"member": launch.Member, "role": launch.Role, "agent": launch.Agent, "worktree": launch.Worktree,
				"block_id": term.Block, "session_id": term.Session, "pid": term.PID, "reason": launch.Reason,
			}, "")
		}
	}
	return conflict("coordinator window is occupied by an unconfirmed process; inspect it in Rex")
}

func (c *cli) repeatMemberRegistration(member *board.Member) error {
	if member.RegisterEventID == 0 {
		return conflict("member %s has no registration event", member.ID)
	}
	c.printSubmit(board.Result{EventID: member.RegisterEventID, Duplicate: true}, nil, nil)
	return nil
}

func (c *cli) finishMemberLaunch(store *board.Store, launch *board.MemberLaunch, term runtime.Terminal) error {
	// The launch already carries the initiator's authorization. Completing
	// that same request during recovery preserves its actor and idempotency key.
	registrar := *c
	registrar.getenv = c.actingAs(launch.From).getenv
	registrar.requestID = launch.RegisterRequest
	return registrar.submit(store, board.Request{Type: "member_register"}, map[string]any{
		"member": launch.Member, "role": launch.Role, "agent": launch.Agent,
		"worktree": launch.Worktree, "reason": launch.Reason, "launch_id": launch.ID,
		"block_id": term.Block, "session_id": term.Session, "pid": term.PID,
	}, "")
}

func pendingLaunchSpec(s *board.State, launch *board.MemberLaunch) runtime.LaunchSpec {
	spec := memberWindow(s, launch.Role, launch.Member)
	spec.Dir, spec.Marker = launch.Worktree, launch.Marker
	return spec
}

func launchCancelData(launch *board.MemberLaunch) map[string]any {
	return map[string]any{"member": launch.Member, "launch_id": launch.ID}
}

func cmdMemberLaunchCancel(c *cli, fs *flag.FlagSet, args []string) error {
	member := fs.String("member", "", "")
	if err := parse(fs, args, "member"); err != nil {
		return err
	}
	actor, err := c.member()
	if err != nil {
		return err
	}
	if actor != board.ActorCoordinator && actor != board.ActorCore {
		return &board.Error{Code: board.Unauthorized, Msg: "member launch-cancel requires coordinator or core"}
	}
	store, err := c.open()
	if err != nil {
		return err
	}
	unlock, err := lockMemberLaunch(store)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := store.State()
	if err != nil {
		return err
	}
	launch := s.MemberLaunches[*member]
	if launch == nil {
		return conflict("member %s has no unresolved launch", *member)
	}
	rt := newTerminals(c.getenv("SWARM_REX_BIN"))
	spec := pendingLaunchSpec(s, launch)
	spec.CheckMoved = true
	if _, found, err := rt.Find(context.Background(), spec); err != nil {
		return conflict("cannot confirm that the window for launch %d is gone: %v", launch.ID, err)
	} else if found {
		return conflict("close the Rex window for launch %d before cancelling it", launch.ID)
	}
	return c.submit(store, board.Request{Type: "member_launch_cancel"}, launchCancelData(launch),
		fmt.Sprintf("launch-cancel:%d", launch.ID))
}

func (c *cli) recoverMemberLaunches(ctx context.Context, store *board.Store, rt terminals) (bool, error) {
	unlock, err := tryMemberLaunchLock(store)
	if err != nil || unlock == nil {
		return false, err
	}
	defer unlock()
	s, err := store.State()
	if err != nil {
		return false, err
	}
	if s.Control.Stopped || board.TerminalPhase(s.Phase) {
		return false, nil
	}
	recovery := c.actingAs(board.ActorCore)
	for _, member := range slices.Sorted(maps.Keys(s.MemberLaunches)) {
		launch := s.MemberLaunches[member]
		if err := launch.Check(s); err != nil {
			continue
		}
		term, found, err := rt.Find(ctx, pendingLaunchSpec(s, launch))
		if err != nil || !found {
			continue // The intent stays visible in Monitor until it is confirmed.
		}
		if err := recovery.finishMemberLaunch(store, launch, term); err != nil {
			switch board.CodeOf(err) {
			case board.IOError, board.LockTimeout, board.BoardCorrupt:
				return true, err
			}
		}
	}
	return true, nil
}
