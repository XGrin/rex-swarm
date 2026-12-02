package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rex-swarm/internal/board"
)

func TestWindowLabel(t *testing.T) {
	cases := []struct {
		role, member, want string
	}{
		{board.RoleWorker, "w1", "worker@1"},
		{board.RoleWorker, "w12", "worker@12"},
		{board.RoleWorker, "alpha", "worker@alpha"},
		{board.RoleVerifier, "v1", "verifier@1"},
		{board.RoleVerifier, "v2", "verifier@2"},
		{board.RoleVerifier, "rev", "verifier@rev"},
		{board.RoleCoordinator, "coordinator", "coordinator"},
		{"monitor", "monitor", "monitor"},
	}
	for _, tc := range cases {
		if got := windowLabel(tc.role, tc.member); got != tc.want {
			t.Errorf("windowLabel(%q, %q) = %q, want %q", tc.role, tc.member, got, tc.want)
		}
	}
}

// Covers idle worker reuse across tasks (§8.2): switching branches safely on
// task start, rejecting dirty worktrees, blocking overlapping assignments,
// detaching a stopped worker on cross-member handoff without modifying its
// dirty files, and reclaiming merged integration branches on teardown.
func TestWorkerReuseCrossMemberHandoffAndIntegrationCleanup(t *testing.T) {
	terms := useFakeTerminals(t)
	repo := newRepo(t)
	home := t.TempDir()
	dir := filepath.Join(repo, ".swarm", "reuse1")
	tmp := t.TempDir()
	as := func(member string) env {
		return env{
			"HOME":           home,
			"SWARM_DIR":      dir,
			"SWARM_MEMBER":   member,
			"SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"),
			"PATH":           "/usr/bin",
		}
	}
	coord, user, w1, v1 := as("coordinator"), as("user"), as("w1"), as("v1")
	mustOK := func(e env, args ...string) string {
		t.Helper()
		code, out, eout := swarm(t, e, args...)
		if code != 0 {
			t.Fatalf("swarm %v: exit %d: %s", args, code, eout)
		}
		return out
	}

	mustOK(coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "true")
	spec := func(name, deps string) string {
		return write(t, tmp, name+".json", `{"scope":"src","forbidden":"none","depends_on":[`+deps+`],"done_definition":"d","delivery":"evidence","paths":["src/**"]}`)
	}
	mustOK(coord, "task", "create", "--task", "T1", "--spec", spec("T1", ""))
	mustOK(coord, "task", "create", "--task", "T2", "--spec", spec("T2", `"T1"`))
	mustOK(coord, "task", "create", "--task", "T3", "--spec", spec("T3", ""))

	mustOK(coord, "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	// Cannot assign a second unfinished task to w1 while T1 is still active/unverified.
	if code, _, _ := swarm(t, coord, "assign", "--task", "T3", "--worker", "w1", "--agent", "droid", "--base", "HEAD"); code != 5 {
		t.Fatalf("overlapping assign to busy worker exit %d, want 5", code)
	}
	mustOK(coord, "member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	mustOK(coord, "member", "start", "--member", "v1", "--role", "verifier", "--agent", "agy")
	if terms.Launched[0].Name != "worker@1" || terms.Launched[1].Name != "verifier@1" {
		t.Fatalf("window labels = %q, %q; want worker@1, verifier@1", terms.Launched[0].Name, terms.Launched[1].Name)
	}

	w1wt := filepath.Join(resolveDir(home), ".swarm", "worktrees", repoWorktreeKey(repo), "reuse1", "w1")
	ev := write(t, tmp, "ev.json", `{"tests":[{"command":"true","exit_code":0,"log":"l"}]}`)
	note := write(t, tmp, "ok.md", "ok")

	// Finish T1 on w1, verify and integrate.
	mustOK(w1, "task", "start", "--task", "T1")
	write(t, w1wt, "src/a.go", "package src\n\nfunc A() {}\n")
	gitIn(t, w1wt, "add", ".")
	gitIn(t, w1wt, "commit", "-q", "-m", "T1")
	out := mustOK(w1, "--json", "evidence", "--task", "T1", "--commit", "HEAD", "--file", ev)
	var evRes struct {
		EventID int64 `json:"event_id"`
	}
	if err := json.Unmarshal([]byte(out), &evRes); err != nil {
		t.Fatal(err)
	}
	// Still cannot reuse w1 while T1 is review_pending (might bounce back for rework).
	if code, _, _ := swarm(t, coord, "assign", "--task", "T3", "--worker", "w1", "--agent", "droid", "--base", "HEAD"); code != 5 {
		t.Fatalf("assign while previous task review_pending exit %d, want 5", code)
	}
	mustOK(coord, "review", "assign", "--task", "T1", "--verifier", "v1")
	mustOK(v1, "review", "start", "--task", "T1")
	mustOK(v1, "verdict", "--evidence", itoa(evRes.EventID), "--result", "pass", "--file", note)
	if code, _, _ := swarm(t, coord, "assign", "--task", "T3", "--worker", "w1", "--agent", "droid", "--base", "HEAD"); code != 5 {
		t.Fatalf("assign while previous task waits for integration exit %d, want 5", code)
	}
	mustOK(coord, "integrate", "--task", "T1")

	// Reuse idle w1 for T2 without restarting its window.
	mustOK(coord, "assign", "--task", "T2", "--worker", "w1", "--agent", "droid", "--base", "integration")
	// A dirty worktree must block switching branches on task start.
	write(t, w1wt, "scratch.tmp", "dirty")
	if code, _, _ := swarm(t, w1, "task", "start", "--task", "T2"); code != 5 {
		t.Fatalf("dirty worktree task start exit %d, want 5", code)
	}
	os.Remove(filepath.Join(w1wt, "scratch.tmp"))

	// Once clean, task start switches w1's worktree onto swarm/reuse1/T2 automatically.
	mustOK(w1, "task", "start", "--task", "T2")
	if got := gitIn(t, w1wt, "branch", "--show-current"); got != "swarm/reuse1/T2" {
		t.Fatalf("reused worker branch = %q, want swarm/reuse1/T2", got)
	}
	write(t, w1wt, "src/b.go", "package src\n\nfunc B() {}\n")
	gitIn(t, w1wt, "add", ".")
	gitIn(t, w1wt, "commit", "-q", "-m", "T2")
	out = mustOK(w1, "--json", "evidence", "--task", "T2", "--commit", "HEAD", "--file", ev)
	json.Unmarshal([]byte(out), &evRes)
	mustOK(coord, "review", "assign", "--task", "T2", "--verifier", "v1")
	mustOK(v1, "review", "start", "--task", "T2")
	mustOK(v1, "verdict", "--evidence", itoa(evRes.EventID), "--result", "pass", "--file", note)
	mustOK(coord, "integrate", "--task", "T2")

	// Cross-member handoff: w3 works on T3, leaves dirty tracked + untracked files,
	// stops, and hands off to w4. Starting w4 detaches w3's worktree without altering
	// w3's files and checks out swarm/reuse1/T3 cleanly in w4.
	mustOK(coord, "assign", "--task", "T3", "--worker", "w3", "--agent", "droid", "--base", "integration")
	mustOK(coord, "member", "start", "--member", "w3", "--role", "worker", "--agent", "droid")
	w3wt := filepath.Join(resolveDir(home), ".swarm", "worktrees", repoWorktreeKey(repo), "reuse1", "w3")
	mustOK(as("w3"), "task", "start", "--task", "T3")
	write(t, w3wt, "src/a.go", "package src\n// dirty tracked change\n")
	write(t, w3wt, "notes.txt", "dirty untracked file")
	mustOK(coord, "member", "stop", "--member", "w3", "--reason", "handoff")
	mustOK(coord, "handoff", "--task", "T3", "--worker", "w4", "--agent", "droid", "--base", "integration", "--reason", "take over")
	mustOK(coord, "member", "start", "--member", "w4", "--role", "worker", "--agent", "droid")

	// Verify w3's dirty files are byte-for-byte untouched and w3 is now detached.
	if b, err := os.ReadFile(filepath.Join(w3wt, "src/a.go")); err != nil || string(b) != "package src\n// dirty tracked change\n" {
		t.Fatalf("w3 tracked file modified: %q err=%v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(w3wt, "notes.txt")); err != nil || string(b) != "dirty untracked file" {
		t.Fatalf("w3 untracked file modified: %q err=%v", b, err)
	}
	if b := gitIn(t, w3wt, "branch", "--show-current"); b != "" {
		t.Fatalf("w3 should be detached after handoff, still on %q", b)
	}

	// Finish T3 on w4, integrate, gate, approve, merge into main.
	w4wt := filepath.Join(resolveDir(home), ".swarm", "worktrees", repoWorktreeKey(repo), "reuse1", "w4")
	if b := gitIn(t, w4wt, "branch", "--show-current"); b != "swarm/reuse1/T3" {
		t.Fatalf("w4 branch = %q, want swarm/reuse1/T3", b)
	}
	mustOK(as("w4"), "task", "start", "--task", "T3")
	write(t, w4wt, "src/c.go", "package src\n\nfunc C() {}\n")
	gitIn(t, w4wt, "add", ".")
	gitIn(t, w4wt, "commit", "-q", "-m", "T3")
	out = mustOK(as("w4"), "--json", "evidence", "--task", "T3", "--commit", "HEAD", "--file", ev)
	json.Unmarshal([]byte(out), &evRes)
	mustOK(coord, "review", "assign", "--task", "T3", "--verifier", "v1")
	mustOK(v1, "review", "start", "--task", "T3")
	mustOK(v1, "verdict", "--evidence", itoa(evRes.EventID), "--result", "pass", "--file", note)
	mustOK(coord, "integrate", "--task", "T3")

	mustOK(coord, "gate")
	head := gitIn(t, repo, "rev-parse", "swarm/reuse1/integration")
	mustOK(user, "approve", "--commit", head)
	mustOK(coord, "merge", "--commit", head)

	// Teardown on a completed swarm removes swarm/reuse1/integration along with merged task branches,
	// while still preserving dirty w3 worktree.
	td := mustOK(user, "teardown")
	for _, want := range []string{
		"removed branch swarm/reuse1/T1",
		"removed branch swarm/reuse1/T2",
		"removed branch swarm/reuse1/T3",
		"removed branch swarm/reuse1/integration",
		"kept worktree " + w3wt + ": uncommitted changes",
	} {
		if !strings.Contains(td, want) {
			t.Fatalf("teardown output missing %q:\n%s", want, td)
		}
	}
	if got := gitIn(t, repo, "branch", "--list", "swarm/reuse1/*"); got != "" {
		t.Fatalf("temporary branches left after completed teardown:\n%s", got)
	}
}
