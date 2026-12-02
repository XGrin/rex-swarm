package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime"
)

func mustState(t *testing.T, dir string) *board.State {
	t.Helper()
	store, err := board.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.State()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCoordinatorJoinAutoDetectsAgent(t *testing.T) {
	terms := useFakeTerminals(t)
	repo := newRepo(t)
	home := t.TempDir()
	dir := filepath.Join(repo, ".swarm", "autojoin1")
	coord := env{
		"HOME":           home,
		"SWARM_DIR":      dir,
		"SWARM_MEMBER":   "coordinator",
		"SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"),
		"REX_BLOCK":      "block:coord",
	}
	if code, _, eout := swarm(t, coord, "init", "--goal", "auto detect", "--repo", repo, "--base", "HEAD", "--target", "main", "--test", "true"); code != 0 {
		t.Fatalf("init: %s", eout)
	}

	// Without a foreground program name, --agent is still required.
	terms.Set("block:coord", runtime.Status{State: runtime.Idle, OwnerPID: 5001, ForegroundPID: 5001})
	if code, _, _ := swarm(t, coord, "coordinator", "join"); code != 2 {
		t.Fatalf("coordinator join without program exit %d, want 2", code)
	}

	// With a detected foreground program, --agent can be omitted.
	terms.SetProgram("block:coord", "codex")
	if code, _, eout := swarm(t, coord, "coordinator", "join"); code != 0 {
		t.Fatalf("coordinator join auto-detect: %s", eout)
	}
	s := mustState(t, dir)
	m := s.Members[board.ActorCoordinator]
	if m == nil || m.Agent != "codex" || m.BlockID != "block:coord" || m.PID != 5001 {
		t.Fatalf("registered coordinator = %+v", m)
	}
}

func TestMonitorStartAutoJoinsCoordinator(t *testing.T) {
	t.Run("auto-joins configured harness in Rex", func(t *testing.T) {
		terms := useFakeTerminals(t)
		repo := newRepo(t)
		home := t.TempDir()
		dir := filepath.Join(repo, ".swarm", "monjoin1")
		coord := env{
			"HOME":           home,
			"SWARM_DIR":      dir,
			"SWARM_MEMBER":   "coordinator",
			"SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"),
			"REX_BLOCK":      "block:codex-pane",
		}
		if code, _, eout := swarm(t, coord, "init", "--goal", "auto join on monitor start", "--repo", repo, "--base", "HEAD", "--target", "main", "--test", "true"); code != 0 {
			t.Fatalf("init: %s", eout)
		}
		terms.Set("block:codex-pane", runtime.Status{State: runtime.Idle, OwnerPID: 6001, ForegroundPID: 6001})
		terms.SetProgram("block:codex-pane", "codex")

		code, out, eout := swarm(t, coord, "--json", "monitor", "start")
		if code != 0 {
			t.Fatalf("monitor start: exit %d: %s", code, eout)
		}
		var resp struct {
			OK                 bool   `json:"ok"`
			CoordinatorJoined  bool   `json:"coordinator_joined"`
			CoordinatorAgent   string `json:"coordinator_agent"`
			CoordinatorBlockID string `json:"coordinator_block_id"`
			CoordinatorPID     int    `json:"coordinator_pid"`
		}
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatalf("monitor start --json not single valid JSON: %v\n%s", err, out)
		}
		if !resp.OK || !resp.CoordinatorJoined || resp.CoordinatorAgent != "codex" || resp.CoordinatorBlockID != "block:codex-pane" || resp.CoordinatorPID != 6001 {
			t.Fatalf("monitor start resp = %+v", resp)
		}
		s := mustState(t, dir)
		m := s.Members[board.ActorCoordinator]
		if m == nil || m.Agent != "codex" || m.BlockID != "block:codex-pane" || m.PID != 6001 {
			t.Fatalf("coordinator member = %+v", m)
		}

		// Calling monitor start again from another block does not replace the active coordinator.
		other := env{
			"HOME":           home,
			"SWARM_DIR":      dir,
			"SWARM_MEMBER":   "coordinator",
			"SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"),
			"REX_BLOCK":      "block:other-pane",
		}
		terms.Set("block:other-pane", runtime.Status{State: runtime.Idle, OwnerPID: 6002, ForegroundPID: 6002})
		terms.SetProgram("block:other-pane", "claude")
		code, out, eout = swarm(t, other, "--json", "monitor", "start")
		if code != 0 {
			t.Fatalf("second monitor start: %s", eout)
		}
		var resp2 struct {
			CoordinatorJoined bool `json:"coordinator_joined"`
		}
		if err := json.Unmarshal([]byte(out), &resp2); err != nil || resp2.CoordinatorJoined {
			t.Fatalf("second monitor start should not re-join: out=%s err=%v", out, err)
		}
	})

	t.Run("skips plain shell without failing monitor start", func(t *testing.T) {
		terms := useFakeTerminals(t)
		repo := newRepo(t)
		home := t.TempDir()
		dir := filepath.Join(repo, ".swarm", "monjoin2")
		coord := env{
			"HOME":           home,
			"SWARM_DIR":      dir,
			"SWARM_MEMBER":   "coordinator",
			"SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"),
			"REX_BLOCK":      "block:shell-pane",
		}
		if code, _, eout := swarm(t, coord, "init", "--goal", "shell pane", "--repo", repo, "--base", "HEAD", "--target", "main", "--test", "true"); code != 0 {
			t.Fatalf("init: %s", eout)
		}
		terms.Set("block:shell-pane", runtime.Status{State: runtime.Idle, OwnerPID: 7001, ForegroundPID: 7001})
		terms.SetProgram("block:shell-pane", "zsh")

		code, _, eout := swarm(t, coord, "monitor", "start")
		if code != 0 {
			t.Fatalf("monitor start in zsh failed: %s", eout)
		}
		if !strings.Contains(eout, `foreground "zsh" is not a configured harness`) {
			t.Fatalf("expected skip note in stderr, got %q", eout)
		}
		s := mustState(t, dir)
		if s.Members[board.ActorCoordinator] != nil {
			t.Fatalf("zsh must not be registered as coordinator: %+v", s.Members[board.ActorCoordinator])
		}
	})

	t.Run("no-join skips auto join", func(t *testing.T) {
		terms := useFakeTerminals(t)
		repo := newRepo(t)
		home := t.TempDir()
		dir := filepath.Join(repo, ".swarm", "monjoin3")
		coord := env{
			"HOME":           home,
			"SWARM_DIR":      dir,
			"SWARM_MEMBER":   "coordinator",
			"SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"),
			"REX_BLOCK":      "block:codex-pane",
		}
		if code, _, eout := swarm(t, coord, "init", "--goal", "no join", "--repo", repo, "--base", "HEAD", "--target", "main", "--test", "true"); code != 0 {
			t.Fatalf("init: %s", eout)
		}
		terms.Set("block:codex-pane", runtime.Status{State: runtime.Idle, OwnerPID: 8001, ForegroundPID: 8001})
		terms.SetProgram("block:codex-pane", "codex")

		if code, _, eout := swarm(t, coord, "monitor", "start", "--no-join"); code != 0 {
			t.Fatalf("monitor start --no-join: %s", eout)
		}
		s := mustState(t, dir)
		if s.Members[board.ActorCoordinator] != nil {
			t.Fatalf("--no-join should not register coordinator: %+v", s.Members[board.ActorCoordinator])
		}
	})
}

func TestRolePromptsIncludeAntiGoalpostAndTeardownGuidance(t *testing.T) {
	s := &board.State{Swarm: &board.Swarm{ID: "s1", Goal: "g", Repo: "/repo", TargetBranch: "main"}}
	vPrompt := rolePrompt(s, &board.Member{ID: "v1", Role: board.RoleVerifier, Worktree: "/wt"}, 1, "/logs", "/bin/swarm")
	if !strings.Contains(vPrompt, "Separate blockers from non-blocking suggestions") || !strings.Contains(vPrompt, "instead of calling the Rex CLI") {
		t.Fatalf("verifier prompt missing anti-goalpost or rex CLI wording:\n%s", vPrompt)
	}
	cPrompt := rolePrompt(s, &board.Member{ID: "coordinator", Role: board.RoleCoordinator, Worktree: "/repo"}, 2, "/logs", "/bin/swarm")
	if !strings.Contains(cPrompt, "swarm teardown") || !strings.Contains(cPrompt, "instead of calling the Rex CLI") || !strings.Contains(cPrompt, "tags") {
		t.Fatalf("coordinator prompt missing teardown, rex CLI, or tags wording:\n%s", cPrompt)
	}
	compact := compactCoordinatorPrompt(3, "/logs", "/bin/swarm")
	if !strings.Contains(compact, "swarm teardown") || !strings.Contains(compact, "instead of calling the Rex CLI") {
		t.Fatalf("compact coordinator prompt missing teardown or rex CLI wording:\n%s", compact)
	}
}

func TestRolePromptsLoadOnlyTheMatchingReference(t *testing.T) {
	s := &board.State{Swarm: &board.Swarm{ID: "s1", Repo: "/repo"}}
	roleCommands := map[string]string{
		board.RoleCoordinator: "swarm review assign",
		board.RoleWorker:      "swarm evidence --task",
		board.RoleVerifier:    "swarm verdict --evidence",
	}
	for role, want := range roleCommands {
		t.Run(role, func(t *testing.T) {
			got := rolePrompt(s, &board.Member{ID: role, Role: role, Worktree: "/wt"}, 17, "/logs", "/bin/swarm")
			if !strings.Contains(got, want) || !strings.Contains(got, "swarm ack --delivery 17") {
				t.Fatalf("prompt for %s is missing its role instructions or delivery", role)
			}
			for other, command := range roleCommands {
				if other != role && strings.Contains(got, command) {
					t.Fatalf("prompt for %s contains instructions for %s", role, other)
				}
			}
		})
	}
	compact := compactCoordinatorPrompt(17, "/logs", "/bin/swarm")
	for _, pool := range []string{"worker.candidates", "verifier.candidates"} {
		if !strings.Contains(compact, pool) {
			t.Fatalf("compact coordinator prompt is missing %s", pool)
		}
	}
}
