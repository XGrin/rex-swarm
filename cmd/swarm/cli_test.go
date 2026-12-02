package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"rex-swarm/internal/runtime"
	"rex-swarm/internal/runtime/fake"
)

type env map[string]string

func (e env) get(k string) string { return e[k] }

func swarm(t *testing.T, e env, args ...string) (int, string, string) {
	t.Helper()
	var out, eout bytes.Buffer
	code := run(args, e.get, &out, &eout)
	return code, out.String(), eout.String()
}

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	args = append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo creates a repository with src/a.go committed on main.
func newRepo(t *testing.T) string {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "app")
	write(t, dir, "src/a.go", "package src\n")
	gitIn(t, dir, "init", "-q", "-b", "main")
	gitIn(t, dir, "config", "user.name", "t")
	gitIn(t, dir, "config", "user.email", "t@t")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	return dir
}

// useFakeTerminals replaces Rex for the test and returns the fake.
func useFakeTerminals(t *testing.T) *fake.Runtime {
	f := fake.New()
	old := newTerminals
	newTerminals = func(string) terminals { return f }
	t.Cleanup(func() { newTerminals = old })
	return f
}

func TestCLIEndToEnd(t *testing.T) {
	terms := useFakeTerminals(t)
	repo := newRepo(t)
	dir := filepath.Join(repo, ".swarm", "s1")
	tmp := t.TempDir()
	base := env{"SWARM_DIR": dir, "SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"), "PATH": "/usr/bin"}
	as := func(member string) env {
		e := env{"SWARM_MEMBER": member}
		for k, v := range base {
			e[k] = v
		}
		return e
	}
	coord, w1, v1 := as("coordinator"), as("w1"), as("v1")
	mustOK := func(e env, args ...string) string {
		t.Helper()
		code, out, eout := swarm(t, e, args...)
		if code != 0 {
			t.Fatalf("swarm %v: exit %d: %s", args, code, eout)
		}
		return out
	}
	wantExit := func(want int, e env, args ...string) {
		t.Helper()
		if code, _, eout := swarm(t, e, args...); code != want {
			t.Fatalf("swarm %v: exit %d, want %d: %s", args, code, want, eout)
		}
	}

	wantExit(3, base, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "true")
	mustOK(coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "true")
	if ex := gitIn(t, repo, "check-ignore", "-v", ".swarm/s1/board.jsonl"); !strings.Contains(ex, "info/exclude") {
		t.Fatalf("swarm directory is not excluded from Git: %q", ex)
	}
	specPath := write(t, tmp, "spec.json", `{"scope":"src","forbidden":"none","depends_on":[],"done_definition":"tests pass","delivery":"evidence","paths":["src/**"]}`)
	mustOK(coord, "task", "create", "--task", "T1", "--spec", specPath)
	mustOK(coord, "assign", "--task", "T1", "--worker", "w1", "--agent", "droid-a", "--base", "HEAD")

	// Starting a worker creates its worktree on the task branch and launches
	// the adapter command with the member's identity.
	mustOK(coord, "member", "start", "--member", "w1", "--role", "worker", "--agent", "droid", "--", "--model", "cheap")
	mustOK(coord, "member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	if len(terms.Launched) != 1 {
		t.Fatalf("launched %d terminals, want 1", len(terms.Launched))
	}
	spec := terms.Launched[0]
	wt := filepath.Join(filepath.Dir(repo), "app.swarm", "s1", "w1")
	absDir, _ := filepath.Abs(dir)
	if spec.Dir != wt || spec.Session != "swarm-s1" || !spec.KeepOpen ||
		!slices.Equal(spec.Command[:3], []string{"/usr/bin/env", "SWARM_DIR=" + absDir, "SWARM_MEMBER=w1"}) ||
		!slices.Equal(spec.Command[4:], []string{"droid", "--auto", "low", "--model", "cheap"}) {
		t.Fatalf("launch %+v", spec)
	}
	if b := gitIn(t, wt, "branch", "--show-current"); b != "swarm/s1/T1" {
		t.Fatalf("worktree branch %q", b)
	}

	// The coordinator runs in the main checkout; the Monitor gets its own window.
	wantExit(2, coord, "member", "start", "--member", "c1", "--role", "coordinator", "--agent", "droid")
	mustOK(coord, "member", "start", "--member", "coordinator", "--role", "coordinator", "--agent", "droid")
	mustOK(coord, "monitor", "start")
	mustOK(coord, "monitor", "start")
	if len(terms.Launched) != 3 || terms.Launched[1].Dir != repo || terms.Launched[2].Name != "monitor" ||
		!slices.Contains(terms.Launched[2].Command, "SWARM_MEMBER=monitor") || terms.Launched[2].Command[len(terms.Launched[2].Command)-5] != "monitor" {
		t.Fatalf("launched %+v", terms.Launched[1:])
	}
	// A coordinator already running in Rex can register its own terminal.
	terms.Set("block:mine", runtime.Status{State: runtime.Busy, OwnerPID: 4242, ForegroundPID: 4242})
	wantExit(2, coord, "coordinator", "join", "--agent", "droid")
	joined := as("coordinator")
	joined["REX_BLOCK"] = "block:mine"
	mustOK(joined, "coordinator", "join", "--agent", "droid")
	if m := mustOK(coord, "--json", "status"); !strings.Contains(m, `"pid": 4242`) {
		t.Fatalf("coordinator not registered from its terminal:\n%s", m)
	}
	mustOK(coord, "member", "start", "--member", "coordinator", "--role", "coordinator", "--agent", "droid")
	// Keep the coordinator's terminal busy so this test drives the board itself.
	terms.Set("block:coordinator", runtime.Status{State: runtime.Busy, OwnerPID: 1001, ForegroundPID: 1001})

	// The Monitor wakes the new worker; inbox hands it the role prompt.
	mustOK(as("monitor"), "monitor", "--once")
	if len(terms.Submitted) != 1 {
		t.Fatalf("submitted %+v", terms.Submitted)
	}
	delivery := regexp.MustCompile(`--delivery (\d+)`).FindStringSubmatch(terms.Submitted[0].Text)[1]
	inbox := mustOK(w1, "inbox", "--delivery", delivery)
	if !strings.Contains(inbox, "swarm/s1/<task>") || !strings.Contains(inbox, wt) {
		t.Fatalf("inbox has no worker prompt:\n%s", inbox)
	}
	mustOK(w1, "ack", "--delivery", delivery)

	wantExit(3, v1, "task", "start", "--task", "T1")
	mustOK(w1, "task", "start", "--task", "T1")
	ev := write(t, tmp, "ev.json", `{"diff_summary":"add check","tests":[{"command":"go test ./...","exit_code":0,"log":"logs/t.log"}]}`)

	write(t, wt, "docs/x.md", "out of scope")
	gitIn(t, wt, "add", ".")
	gitIn(t, wt, "commit", "-q", "-m", "docs")
	wantExit(2, w1, "evidence", "--task", "T1", "--commit", "HEAD", "--file", ev)
	gitIn(t, wt, "reset", "-q", "--hard", "HEAD~1")

	write(t, wt, "src/a.go", "package src\n\nfunc A() {}\n")
	wantExit(5, w1, "evidence", "--task", "T1", "--commit", "HEAD", "--file", ev)
	gitIn(t, wt, "commit", "-q", "-am", "add A")
	write(t, wt, "scratch.log", "x")
	wantExit(5, w1, "evidence", "--task", "T1", "--commit", "HEAD", "--file", ev)
	os.Remove(filepath.Join(wt, "scratch.log"))
	head := gitIn(t, wt, "rev-parse", "HEAD")

	out := mustOK(w1, "--json", "evidence", "--task", "T1", "--commit", "HEAD", "--file", ev)
	var res struct {
		OK      bool  `json:"ok"`
		EventID int64 `json:"event_id"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || !res.OK {
		t.Fatalf("evidence output %q", out)
	}
	again := mustOK(w1, "--json", "evidence", "--task", "T1", "--commit", head[:10], "--file", ev)
	if !strings.Contains(again, `"duplicate": true`) {
		t.Fatalf("repeated evidence should be a duplicate: %s", again)
	}

	// The verifier's worktree is moved to the evidence commit for review.
	wantExit(5, coord, "review", "assign", "--task", "T1", "--verifier", "v1")
	mustOK(coord, "member", "start", "--member", "v1", "--role", "verifier", "--agent", "codex")
	mustOK(coord, "review", "assign", "--task", "T1", "--verifier", "v1")
	rt := filepath.Join(filepath.Dir(repo), "app.swarm", "s1", "v1")
	if got := gitIn(t, rt, "rev-parse", "HEAD"); got != head {
		t.Fatalf("review worktree at %s, want %s", got, head)
	}
	mustOK(v1, "review", "start", "--task", "T1")
	note := write(t, tmp, "verdict.md", "looks good")
	write(t, rt, "src/a.go", "package src\n// edited by the verifier\n")
	wantExit(5, v1, "verdict", "--evidence", itoa(res.EventID), "--result", "pass", "--file", note)
	gitIn(t, rt, "checkout", "--", ".")
	write(t, rt, "build.out", "untracked test output is fine")
	wantExit(3, w1, "verdict", "--evidence", itoa(res.EventID), "--result", "pass", "--file", note)
	mustOK(v1, "verdict", "--evidence", itoa(res.EventID), "--result", "pass", "--file", note)

	mustOK(coord, "integrate", "--task", "T1")
	status := mustOK(coord, "status")
	if !strings.Contains(status, "T1") || !strings.Contains(status, "integrated") {
		t.Fatalf("status:\n%s", status)
	}
	board := mustOK(coord, "board", "--after", "0", "--task", "T1")
	if n := strings.Count(board, "\n"); n != 8 {
		t.Fatalf("board has %d T1 events:\n%s", n, board)
	}
}

func TestCLIExitCodes(t *testing.T) {
	repo := newRepo(t)
	dir := filepath.Join(t.TempDir(), "swarm")
	coord := env{"SWARM_DIR": dir, "SWARM_MEMBER": "coordinator"}
	if code, _, _ := swarm(t, coord, "status"); code != 2 {
		t.Fatalf("status without a swarm: exit %d, want 2", code)
	}
	if code, _, _ := swarm(t, coord, "init", "--goal", "g", "--base", "nope", "--target", "main", "--repo", repo, "--test", "true"); code != 2 {
		t.Fatalf("init with an unknown base: exit %d, want 2", code)
	}
	if code, _, _ := swarm(t, coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", t.TempDir(), "--test", "true"); code != 2 {
		t.Fatalf("init outside a repository: exit %d, want 2", code)
	}
	swarm(t, coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "true")
	if code, _, _ := swarm(t, coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "true"); code != 5 {
		t.Fatalf("second init: exit %d, want 5", code)
	}
	for _, flag := range []string{"--interval=0s", "--ack-timeout=-1s"} {
		if code, _, _ := swarm(t, coord, "monitor", "--once", flag); code != 2 {
			t.Fatalf("monitor %s: exit %d, want 2", flag, code)
		}
	}
	if code, out, _ := swarm(t, coord, "--help"); code != 0 || !strings.Contains(out, "swarm member start") {
		t.Fatalf("--help: exit %d:\n%s", code, out)
	}
	if code, _, _ := swarm(t, coord, "frobnicate"); code != 2 {
		t.Fatalf("unknown command: exit %d, want 2", code)
	}
}

func itoa(n int64) string { return strings.TrimSpace(string(must(json.Marshal(n)))) }

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// TestIntegrationAndDelivery drives a small DAG through the integration
// branch to delivery: T2 depends on T1, T3 conflicts with T1.
func TestIntegrationAndDelivery(t *testing.T) {
	useFakeTerminals(t)
	repo := newRepo(t)
	dir := filepath.Join(repo, ".swarm", "s2")
	tmp := t.TempDir()
	as := func(member string) env {
		return env{"SWARM_DIR": dir, "SWARM_MEMBER": member, "SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"), "PATH": "/usr/bin"}
	}
	coord, user := as("coordinator"), as("user")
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
	state := func() map[string]any {
		t.Helper()
		var s map[string]any
		if err := json.Unmarshal([]byte(mustOK(coord, "--json", "status")), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	swarmField := func(k string) string { return fmt.Sprint(state()["swarm"].(map[string]any)[k]) }
	taskState := func(id string) string {
		return fmt.Sprint(state()["tasks"].(map[string]any)[id].(map[string]any)["state"])
	}

	// The integration test fails when any file under src contains BROKEN.
	mustOK(coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "! grep -rq BROKEN src")
	spec := func(name string, deps string) string {
		return write(t, tmp, name+".json", `{"scope":"src","forbidden":"none","depends_on":[`+deps+`],"done_definition":"d","delivery":"evidence","paths":["src/**"]}`)
	}
	mustOK(coord, "task", "create", "--task", "T1", "--spec", spec("T1", ""))
	mustOK(coord, "task", "create", "--task", "T2", "--spec", spec("T2", `"T1"`))
	mustOK(coord, "task", "create", "--task", "T3", "--spec", spec("T3", ""))
	mustOK(coord, "member", "start", "--member", "v1", "--role", "verifier", "--agent", "codex")
	ev := write(t, tmp, "ev.json", `{"tests":[{"command":"true","exit_code":0,"log":"l"}]}`)
	note := write(t, tmp, "ok.md", "ok")

	// work commits file=content as worker and gets it verified by v1.
	work := func(task, worker, file, content string) {
		t.Helper()
		w := as(worker)
		wt := filepath.Join(filepath.Dir(repo), "app.swarm", "s2", worker)
		if !exists(wt) {
			mustOK(coord, "member", "start", "--member", worker, "--role", "worker", "--agent", "droid")
		}
		mustOK(w, "task", "start", "--task", task)
		write(t, wt, file, content)
		gitIn(t, wt, "add", ".")
		gitIn(t, wt, "commit", "-q", "-m", task)
		out := mustOK(w, "--json", "evidence", "--task", task, "--commit", "HEAD", "--file", ev)
		var res struct {
			EventID int64 `json:"event_id"`
		}
		json.Unmarshal([]byte(out), &res)
		mustOK(coord, "review", "assign", "--task", task, "--verifier", "v1")
		mustOK(as("v1"), "review", "start", "--task", task)
		mustOK(as("v1"), "verdict", "--evidence", itoa(res.EventID), "--result", "pass", "--file", note)
	}

	mustOK(coord, "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	mustOK(coord, "assign", "--task", "T3", "--worker", "w3", "--agent", "droid", "--base", "HEAD")
	work("T1", "w1", "src/a.go", "package src\n\nfunc A() {}\n")
	work("T3", "w3", "src/a.go", "package src\n\nfunc Other() {}\n")

	wantExit(5, coord, "integrate", "--task", "T2")
	mustOK(coord, "integrate", "--task", "T1")
	t1 := gitIn(t, repo, "rev-parse", "swarm/s2/T1")
	if got := swarmField("integration_head"); got != t1 || gitIn(t, repo, "rev-parse", "swarm/s2/integration") != t1 {
		t.Fatalf("integration head %s, want fast-forward to %s", got, t1)
	}
	if taskState("T2") != "ready" {
		t.Fatalf("T2 is %s after its dependency was integrated", taskState("T2"))
	}

	// A conflicting task leaves the integration branch and the board alone.
	if eout := wantExit(5, coord, "integrate", "--task", "T3"); !strings.Contains(eout, "src/a.go") {
		t.Fatalf("conflict report: %s", eout)
	}
	if swarmField("integration_head") != t1 || taskState("T3") != "verified" {
		t.Fatal("a conflict must not move the integration branch")
	}
	mustOK(coord, "cancel", "--task", "T3", "--reason", "conflicts with T1")

	// Downstream work must build on the integrated dependency.
	wantExit(4, coord, "assign", "--task", "T2", "--worker", "w2", "--agent", "droid", "--base", "HEAD")
	mustOK(coord, "assign", "--task", "T2", "--worker", "w2", "--agent", "droid", "--base", "integration")
	work("T2", "w2", "src/b.go", "package src\n\n// BROKEN\n")

	// Failing integration tests roll the branch back.
	wantExit(5, coord, "integrate", "--task", "T2")
	if swarmField("integration_head") != t1 || gitIn(t, repo, "rev-parse", "swarm/s2/integration") != t1 {
		t.Fatal("failed tests must leave the integration branch at its previous head")
	}
	mustOK(coord, "invalidate", "--task", "T2", "--mode", "rework", "--reason", "integration tests fail")
	mustOK(coord, "assign", "--task", "T2", "--worker", "w2", "--agent", "droid", "--base", "integration")
	gitIn(t, filepath.Join(filepath.Dir(repo), "app.swarm", "s2", "w2"), "rm", "-q", "src/b.go")
	work("T2", "w2", "src/b.go", "package src\n\nfunc B() {}\n")

	// An integrate that stopped after merging only records the result.
	it := filepath.Join(filepath.Dir(repo), "app.swarm", "s2", "_integration")
	gitIn(t, it, "merge", "-q", "--no-edit", "swarm/s2/T2")
	mustOK(coord, "integrate", "--task", "T2")
	head := gitIn(t, repo, "rev-parse", "swarm/s2/integration")
	if swarmField("integration_head") != head || taskState("T2") != "integrated" {
		t.Fatalf("resumed integration: head %s, board %s, T2 %s", head, swarmField("integration_head"), taskState("T2"))
	}

	// Delivery: gate, the user's approval, then a fast-forward of main.
	wantExit(5, coord, "merge", "--commit", head)
	mustOK(coord, "gate")
	if state()["phase"] != "awaiting_approval" {
		t.Fatalf("phase %v", state()["phase"])
	}
	wantExit(3, coord, "approve", "--commit", head)
	mustOK(user, "approve", "--commit", head)

	write(t, repo, "NOTES", "someone else committed")
	gitIn(t, repo, "add", "NOTES")
	gitIn(t, repo, "commit", "-q", "-m", "moved")
	wantExit(5, coord, "merge", "--commit", head)
	wantExit(5, coord, "gate")
	gitIn(t, repo, "reset", "-q", "--hard", "HEAD~1")
	if gitIn(t, repo, "rev-parse", "main") == head {
		t.Fatal("main was changed before the merge")
	}
	mustOK(coord, "gate")
	wantExit(5, coord, "merge", "--commit", head)
	mustOK(user, "approve", "--commit", head)
	mustOK(coord, "merge", "--commit", head)
	if got := gitIn(t, repo, "rev-parse", "main"); got != head {
		t.Fatalf("main at %s, want %s", got, head)
	}
	if state()["phase"] != "completed" {
		t.Fatalf("phase %v", state()["phase"])
	}
	if out := gitIn(t, repo, "status", "--porcelain"); out != "" {
		t.Fatalf("main checkout is dirty after the merge: %s", out)
	}
}
