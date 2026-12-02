package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"rex-swarm/internal/adapter"
	"rex-swarm/internal/board"
)

// actingAs returns a view of c that writes the board as actor, so an internal
// process can reuse a command path under the identity that action is authorized
// for. Its output is discarded: the Monitor window keeps showing the feed.
func (c *cli) actingAs(actor string) *cli {
	cp := *c
	cp.requestID = ""
	cp.out, cp.eout = io.Discard, io.Discard
	cp.getenv = func(key string) string {
		if key == "SWARM_MEMBER" {
			return actor
		}
		return c.getenv(key)
	}
	return &cp
}

// rateLimitAdapters reads every harness declaration under the adapters
// directory for rate-limit classification (§13.2). A harness without measured
// patterns costs nothing; a malformed adapter is skipped here and reported by
// `swarm doctor`.
func (c *cli) rateLimitAdapters() (map[string]*adapter.Adapter, error) {
	dir, err := adaptersDir(c)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// No adapters installed: classification stays off, which is the
			// same as every adapter declaring no patterns.
			return map[string]*adapter.Adapter{}, nil
		}
		return nil, &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	out := make(map[string]*adapter.Adapter, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		ad, err := adapter.Inspect(dir, entry.Name())
		if err != nil {
			continue
		}
		out[entry.Name()] = ad
	}
	return out, nil
}

// fallbackHandoff is the Monitor's injected transfer path (§13.2, §8.3). It
// stops the rate-limited member's window, saves a T3 checkpoint through the
// handoff command path, and starts the authorized agent in the same worktree
// and Rex window under a new generation.
func (c *cli) fallbackHandoff(ctx context.Context, t *board.Task, member, agent string) error {
	mon := c.actingAs(board.ActorMonitor)
	store, s, err := mon.state()
	if err != nil {
		return err
	}
	if s.Swarm == nil {
		return conflict("swarm is not initialized")
	}
	task := s.Tasks[t.ID]
	if task == nil {
		return conflict("task %s is gone", t.ID)
	}
	mem := s.Members[member]
	if mem == nil {
		return conflict("member %s is not registered", member)
	}
	if s.MemberLaunches[member] != nil {
		return conflict("member %s has an unresolved launch", member)
	}
	if mem.BlockID != "" {
		// The old harness may still be burning quota, and its window must be
		// free before the replacement can start in the same worktree. This also
		// closes a window left open after its program exited.
		rt := newTerminals(c.getenv("SWARM_REX_BIN"))
		if _, err := rt.Stop(ctx, memberWindow(s, mem.Role, member), mem.BlockID); err != nil {
			return &board.Error{Code: board.StateConflict, Msg: "stop the rate-limited window: " + err.Error()}
		}
	}
	if !mem.Stopped {
		mon.requestID = fmt.Sprintf("monitor:fallback:stop:%s:%d", task.ID, task.Epoch)
		if _, err := mon.appendReq(store, board.Request{Type: "member_stop"},
			map[string]any{"member": member, "reason": "rate limited: automatic fallback"}, ""); err != nil {
			return err
		}
		if store, s, err = mon.state(); err != nil {
			return err
		}
		task, mem = s.Tasks[t.ID], s.Members[member]
	}
	if task == nil || len(task.Attempts) == 0 {
		return conflict("task %s has no attempt", t.ID)
	}
	if mem == nil || !mem.Stopped {
		return conflict("member %s is still running", member)
	}
	cur := task.Attempts[len(task.Attempts)-1]
	if cur.Worker != member {
		return conflict("task %s is no longer held by %s", task.ID, member)
	}
	base := cur.BaseCommit
	if task.RequiredBase != "" {
		base = task.RequiredBase
	}
	mon.requestID = fmt.Sprintf("monitor:fallback:handoff:%s:%d:%s", task.ID, task.Epoch, agent)
	if err := mon.handoff(store, s, task.ID, member, agent, base, "rate limited: automatic fallback to "+agent); err != nil {
		return err
	}
	core := c.actingAs(board.ActorCore)
	if store, s, err = core.state(); err != nil {
		return err
	}
	cfg, err := core.snapshot()
	if err != nil {
		return err
	}
	return core.startMember(store, member, board.RoleWorker, agent, false, false, "", nil, cfg)
}
