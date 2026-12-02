package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"rex-swarm/internal/runtime"
)

// teardownEnv initializes a swarm in repo, returns the member environments
// and the managed worktree path of member.
func teardownEnv(t *testing.T, repo, id string) (dir string, as func(string) env, wt func(string) string) {
	t.Helper()
	dir = filepath.Join(repo, ".swarm", id)
	base := env{"SWARM_DIR": dir, "SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"), "PATH": "/usr/bin"}
	as = func(member string) env {
		e := env{"SWARM_MEMBER": member}
		for k, v := range base {
			e[k] = v
		}
		return e
	}
	wt = func(member string) string {
		return filepath.Join(filepath.Dir(repo), "app.swarm", id, member)
	}
	return dir, as, wt
}

func TestStopAndTeardown(t *testing.T) {
	terms := useFakeTerminals(t)
	repo := newRepo(t)
	_, as, wtPath := teardownEnv(t, repo, "s3")
	tmp := t.TempDir()
	coord, user, w1 := as("coordinator"), as("user"), as("w1")
	mustOK := func(e env, args ...string) string {
		t.Helper()
		code, out, eout := swarm(t, e, args...)
		if code != 0 {
			t.Fatalf("swarm %v: exit %d: %s", args, code, eout)
		}
		return out
	}
	wantExit := func(want int, e env, args ...string) string {
		t.Helper()
		code, _, eout := swarm(t, e, args...)
		if code != want {
			t.Fatalf("swarm %v: exit %d, want %d: %s", args, code, want, eout)
		}
		return eout
	}
	taskState := func(id string) string {
		var s map[string]any
		if err := json.Unmarshal([]byte(mustOK(coord, "--json", "status")), &s); err != nil {
			t.Fatal(err)
		}
		return s["tasks"].(map[string]any)[id].(map[string]any)["state"].(string)
	}

	mustOK(coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "true")
	spec := func(name string) string {
		return write(t, tmp, name+".json", `{"scope":"src","forbidden":"none","depends_on":[],"done_definition":"d","delivery":"evidence","paths":["src/**"]}`)
	}
	mustOK(coord, "task", "create", "--task", "T1", "--spec", spec("T1"))
	mustOK(coord, "task", "create", "--task", "T2", "--spec", spec("T2"))
	mustOK(coord, "task", "create", "--task", "T3", "--spec", spec("T3"))
	ev := write(t, tmp, "ev.json", `{"tests":[{"command":"true","exit_code":0,"log":"l"}]}`)
	note := write(t, tmp, "ok.md", "ok")

	// T1 is fully delivered, so its branch is merged into the integration
	// branch and may be reclaimed.
	mustOK(coord, "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	mustOK(coord, "member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	mustOK(coord, "member", "start", "--member", "v1", "--role", "verifier", "--agent", "codex")
	mustOK(w1, "task", "start", "--task", "T1")
	write(t, wtPath("w1"), "src/a.go", "package src\n\nfunc A() {}\n")
	gitIn(t, wtPath("w1"), "add", ".")
	gitIn(t, wtPath("w1"), "commit", "-q", "-m", "T1")
	out := mustOK(w1, "--json", "evidence", "--task", "T1", "--commit", "HEAD", "--file", ev)
	var res struct {
		EventID int64 `json:"event_id"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	mustOK(coord, "review", "assign", "--task", "T1", "--verifier", "v1")
	mustOK(as("v1"), "review", "start", "--task", "T1")
	mustOK(as("v1"), "verdict", "--evidence", itoa(res.EventID), "--result", "pass", "--file", note)
	mustOK(coord, "integrate", "--task", "T1")

	// T2 is committed but never delivered, and its worktree has an untracked
	// file: both must survive teardown.
	mustOK(coord, "assign", "--task", "T2", "--worker", "w3", "--agent", "droid", "--base", "HEAD")
	mustOK(coord, "member", "start", "--member", "w3", "--role", "worker", "--agent", "droid")
	mustOK(as("w3"), "task", "start", "--task", "T2")
	write(t, wtPath("w3"), "src/b.go", "package src\n\nfunc B() {}\n")
	gitIn(t, wtPath("w3"), "add", ".")
	gitIn(t, wtPath("w3"), "commit", "-q", "-m", "T2")
	write(t, wtPath("w3"), "scratch.log", "untracked")

	// T3 has a modified tracked file, and v2 is a detached review worktree
	// with a commit no branch references: all three must survive.
	mustOK(coord, "assign", "--task", "T3", "--worker", "w4", "--agent", "droid", "--base", "HEAD")
	mustOK(coord, "member", "start", "--member", "w4", "--role", "worker", "--agent", "droid")
	mustOK(as("w4"), "task", "start", "--task", "T3")
	write(t, wtPath("w4"), "src/a.go", "package src\n\n// work in progress\n")
	mustOK(coord, "member", "start", "--member", "v2", "--role", "verifier", "--agent", "codex")
	gitIn(t, wtPath("v2"), "commit", "-q", "--allow-empty", "-m", "loose verification note")

	mustOK(coord, "monitor", "start")

	// Only the coordinator or the user may stop or tear down, and teardown
	// needs stopped scheduling or a finished swarm.
	wantExit(3, w1, "stop")
	wantExit(3, w1, "teardown")
	wantExit(5, coord, "teardown")
	mustOK(coord, "stop")
	if state := mustOK(coord, "--json", "status"); !strings.Contains(state, `"scheduling_stopped": true`) {
		t.Fatalf("stop did not persist the control bit:\n%s", state)
	}
	wantExit(5, coord, "stop")

	first := mustOK(user, "teardown")
	for _, want := range []string{
		"closed window v1",
		"closed window v2",
		"closed window w1",
		"closed window w3",
		"closed window w4",
		"removed worktree " + wtPath("w1"),
		"removed worktree " + wtPath("v1"),
		"kept worktree " + wtPath("w3") + ": uncommitted changes",
		"kept worktree " + wtPath("w4") + ": uncommitted changes",
		"kept worktree " + wtPath("v2"),
		"is not referenced by any branch",
		"removed worktree " + filepath.Join(filepath.Dir(repo), "app.swarm", "s3", "_integration"),
		"removed branch swarm/s3/T1",
		"kept branch swarm/s3/T2: its commits are not merged into swarm/s3/integration or main",
		"kept branch swarm/s3/T3: still checked out in " + wtPath("w4"),
		"closed window monitor",
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("teardown output has no %q:\n%s", want, first)
		}
	}
	if !slices.ContainsFunc(terms.Stopped, func(spec runtime.LaunchSpec) bool {
		return spec.Session == "swarm-s3" && spec.Name == "monitor"
	}) {
		t.Fatalf("the Monitor window was not stopped: %+v", terms.Stopped)
	}

	if _, err := os.Stat(wtPath("w1")); !os.IsNotExist(err) {
		t.Fatalf("clean worktree of w1 still exists: %v", err)
	}
	if _, err := os.Stat(wtPath("w3")); err != nil {
		t.Fatalf("dirty worktree of w3 was removed: %v", err)
	}
	if _, err := os.Stat(wtPath("w4")); err != nil {
		t.Fatalf("worktree with a tracked change was removed: %v", err)
	}
	if _, err := os.Stat(wtPath("v2")); err != nil {
		t.Fatalf("worktree with an unreferenced commit was removed: %v", err)
	}
	if branches := gitIn(t, repo, "branch", "--list", "swarm/s3/T1"); branches != "" {
		t.Fatalf("merged branch T1 still exists: %s", branches)
	}
	if branches := gitIn(t, repo, "branch", "--list", "swarm/s3/T2"); branches == "" {
		t.Fatal("unmerged branch T2 was deleted")
	}
	if got := taskState("T1"); got != "integrated" {
		t.Fatalf("teardown changed T1 to %s", got)
	}

	// A second run must not fail; it only reports what is still kept.
	second := mustOK(coord, "teardown")
	for _, want := range []string{
		"kept worktree " + wtPath("w3") + ": uncommitted changes",
		"kept worktree " + wtPath("w4") + ": uncommitted changes",
		"kept worktree " + wtPath("v2"),
		"kept branch swarm/s3/T2: its commits are not merged",
		"kept branch swarm/s3/T3: still checked out in " + wtPath("w4"),
	} {
		if !strings.Contains(second, want) {
			t.Fatalf("second teardown output has no %q:\n%s", want, second)
		}
	}
	for _, gone := range []string{"closed window", "removed worktree", "removed branch"} {
		if strings.Contains(second, gone) {
			t.Fatalf("second teardown claimed %q again:\n%s", gone, second)
		}
	}
	if board := mustOK(coord, "board"); strings.Count(board, `"type":"teardown"`) != 2 {
		t.Fatalf("teardown events:\n%s", board)
	}
}

func TestTeardownKeepsForeignProcess(t *testing.T) {
	terms := useFakeTerminals(t)
	repo := newRepo(t)
	_, as, wtPath := teardownEnv(t, repo, "s4")
	tmp := t.TempDir()
	coord := as("coordinator")
	mustOK := func(e env, args ...string) {
		t.Helper()
		if code, _, eout := swarm(t, e, args...); code != 0 {
			t.Fatalf("swarm %v: exit %d: %s", args, code, eout)
		}
	}
	mustOK(coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "true")
	mustOK(coord, "task", "create", "--task", "T1", "--spec", write(t, tmp, "T1.json",
		`{"scope":"src","forbidden":"none","depends_on":[],"done_definition":"d","delivery":"evidence"}`))
	mustOK(coord, "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	mustOK(coord, "member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	mustOK(coord, "stop")

	// The registered process is gone and something else now owns its block.
	terms.Idle("block:worker@1", 4242)
	code, out, eout := swarm(t, coord, "teardown")
	if code != 0 {
		t.Fatalf("teardown: exit %d: %s", code, eout)
	}
	if !strings.Contains(out, "kept window w1: the window now runs pid 4242, not the registered pid 1000") {
		t.Fatalf("foreign process was not reported:\n%s", out)
	}
	if !strings.Contains(out, "kept worktree "+wtPath("w1")+": its window was not closed") {
		t.Fatalf("worktree of a foreign process was reclaimed:\n%s", out)
	}
	if _, err := os.Stat(wtPath("w1")); err != nil {
		t.Fatalf("worktree was removed: %v", err)
	}
	for _, spec := range terms.Stopped {
		if spec.Name == "worker@1" {
			t.Fatal("teardown closed the window of another process")
		}
	}
}

// A window recreated under a member's name after the original one was closed
// holds another block, so teardown must leave it and the worktree alone.
func TestTeardownKeepsRecreatedWindow(t *testing.T) {
	terms := useFakeTerminals(t)
	repo := newRepo(t)
	_, as, wtPath := teardownEnv(t, repo, "s5")
	tmp := t.TempDir()
	coord := as("coordinator")
	mustOK := func(e env, args ...string) {
		t.Helper()
		if code, _, eout := swarm(t, e, args...); code != 0 {
			t.Fatalf("swarm %v: exit %d: %s", args, code, eout)
		}
	}
	mustOK(coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "true")
	mustOK(coord, "task", "create", "--task", "T1", "--spec", write(t, tmp, "T1.json",
		`{"scope":"src","forbidden":"none","depends_on":[],"done_definition":"d","delivery":"evidence"}`))
	mustOK(coord, "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	mustOK(coord, "member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	mustOK(coord, "stop")

	terms.RebindWindow("swarm-s5", "worker@1", runtime.Terminal{Session: "swarm-s5", Block: "block:new", PID: 5000})
	code, out, eout := swarm(t, coord, "teardown")
	if code != 0 {
		t.Fatalf("teardown: exit %d: %s", code, eout)
	}
	if !strings.Contains(out, "kept window w1: closing the window failed: window worker@1 now holds block:new, not block:worker@1") {
		t.Fatalf("recreated window was not reported:\n%s", out)
	}
	if !strings.Contains(out, "kept worktree "+wtPath("w1")+": its window was not closed") {
		t.Fatalf("worktree behind a recreated window was reclaimed:\n%s", out)
	}
	if _, err := os.Stat(wtPath("w1")); err != nil {
		t.Fatalf("worktree was removed: %v", err)
	}
}

func TestHomeWorktreesAndEmptyDirCleanup(t *testing.T) {
	useFakeTerminals(t)
	repo := newRepo(t)
	home := t.TempDir()
	dir := filepath.Join(repo, ".swarm", "s6")
	tmp := t.TempDir()
	coord := env{"HOME": home, "SWARM_DIR": dir, "SWARM_MEMBER": "coordinator", "SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"), "PATH": "/usr/bin"}
	mustOK := func(args ...string) {
		t.Helper()
		if code, _, eout := swarm(t, coord, args...); code != 0 {
			t.Fatalf("swarm %v: exit %d: %s", args, code, eout)
		}
	}
	mustOK("init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "true")
	mustOK("task", "create", "--task", "T1", "--spec", write(t, tmp, "T1.json",
		`{"scope":"src","forbidden":"none","depends_on":[],"done_definition":"d","delivery":"evidence"}`))
	mustOK("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	mustOK("member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")

	// Worktree must live under ~/.swarm/worktrees/<repo>-<hash>/s6/w1, never next to repo.
	repoKey := repoWorktreeKey(repo)
	swarmRoot := filepath.Join(resolveDir(home), ".swarm", "worktrees", repoKey, "s6")
	wt := filepath.Join(swarmRoot, "w1")
	if !exists(wt) {
		t.Fatalf("expected worktree at %s", wt)
	}
	if exists(filepath.Join(filepath.Dir(repo), filepath.Base(repo)+".swarm")) {
		t.Fatal("worktree should not be created in the repository's parent directory when HOME is set")
	}

	mustOK("stop")
	mustOK("teardown")
	// Clean worktree and its now-empty swarm/repo parent dirs are removed.
	if exists(wt) || exists(swarmRoot) || exists(filepath.Dir(swarmRoot)) {
		t.Fatalf("teardown left empty worktree directories behind under %s", filepath.Dir(swarmRoot))
	}
}
