package acceptance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestA12_TeardownReclaimsSafelyAndRepeatedly covers A12. One command closes
// this swarm's windows and reclaims its clean worktrees and merged branches,
// keeps dirty worktrees, unmerged branches and the coordinator's terminal, and
// can be repeated without doing anything twice.
func TestA12_TeardownReclaimsSafelyAndRepeatedly(t *testing.T) {
	e := newSwarm(t)
	coord := e.cli("coordinator")
	user := e.cli("user")
	for _, id := range []string{"T1", "T2", "T3"} {
		e.createTask(id)
	}
	coord.must("member", "start", "--member", "v1", "--role", "verifier", "--agent", "agy")
	coord.must("member", "register", "--member", "coordinator", "--role", "coordinator", "--agent", "droid",
		"--block", "block:coord", "--pid", "7000")

	// T1 goes all the way through integration and stays clean.
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	coord.must("member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	e.verify("T1", "w1", "v1", "src/one.go", "package src\n\nfunc One() {}\n")
	coord.must("integrate", "--task", "T1")

	// T2 is committed but never delivered, and has an untracked file.
	coord.must("assign", "--task", "T2", "--worker", "w3", "--agent", "droid", "--base", "HEAD")
	coord.must("member", "start", "--member", "w3", "--role", "worker", "--agent", "droid")
	e.cli("w3").must("task", "start", "--task", "T2")
	e.commitWork("w3", "src/two.go", "package src\n\nfunc Two() {}\n", "T2")
	writeFile(t, e.worktree("w3"), "scratch.log", "untracked work\n")

	// T3 has a modified tracked file.
	coord.must("assign", "--task", "T3", "--worker", "w4", "--agent", "droid", "--base", "HEAD")
	coord.must("member", "start", "--member", "w4", "--role", "worker", "--agent", "droid")
	e.cli("w4").must("task", "start", "--task", "T3")
	writeFile(t, e.worktree("w4"), "src/a.go", "package src\n\n// uncommitted edit\n")

	// A live Monitor window belongs to this swarm and is reclaimed last.
	coord.must("monitor", "start")
	coord.must("stop")

	first := user.must("teardown")
	for _, want := range []string{
		"kept window coordinator",
		"closed window w1",
		"closed window v1",
		"closed window w3",
		"closed window w4",
		"closed window monitor",
		"removed worktree " + e.worktree("w1"),
		"removed worktree " + e.worktree("v1"),
		"kept worktree " + e.worktree("w3") + ": uncommitted changes",
		"kept worktree " + e.worktree("w4") + ": uncommitted changes",
		"removed worktree " + e.worktree("_integration"),
		"removed branch swarm/s1/T1",
		"kept branch swarm/s1/T2: its commits are not merged into swarm/s1/integration or main",
		"kept branch swarm/s1/T3: still checked out in " + e.worktree("w4"),
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("teardown output has no %q:\n%s", want, first)
		}
	}
	if _, err := os.Stat(e.worktree("w1")); !os.IsNotExist(err) {
		t.Fatalf("clean worktree of w1 still exists: %v", err)
	}
	if _, err := os.Stat(e.worktree("w3")); err != nil {
		t.Fatalf("dirty worktree of w3 was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.worktree("w4"), "src", "a.go")); err != nil {
		t.Fatalf("dirty worktree of w4 was removed: %v", err)
	}
	if got := gitIn(t, e.repo, "branch", "--list", "swarm/s1/T1"); got != "" {
		t.Fatalf("merged branch T1 still exists: %s", got)
	}
	for _, branch := range []string{"swarm/s1/T2", "swarm/s1/T3"} {
		if got := gitIn(t, e.repo, "branch", "--list", branch); got == "" {
			t.Fatalf("unfinished branch %s was deleted", branch)
		}
	}
	if got := e.taskState("T1"); got != "integrated" {
		t.Fatalf("teardown changed T1 to %s", got)
	}

	// Running it again is safe and reports only what is still kept.
	second := user.must("teardown")
	for _, gone := range []string{"closed window", "removed worktree", "removed branch"} {
		if strings.Contains(second, gone) {
			t.Fatalf("the second teardown claimed %q again:\n%s", gone, second)
		}
	}
	for _, want := range []string{
		"kept worktree " + e.worktree("w3") + ": uncommitted changes",
		"kept worktree " + e.worktree("w4") + ": uncommitted changes",
		"kept branch swarm/s1/T2: its commits are not merged",
	} {
		if !strings.Contains(second, want) {
			t.Fatalf("the second teardown lost %q:\n%s", want, second)
		}
	}
	if got := countEvents(t, e.dir, "teardown"); got != 2 {
		t.Fatalf("teardown events %d, want 2", got)
	}
	// The report is a short resource inventory, not forwarded test logs.
	if lines := len(strings.Split(strings.TrimSpace(first), "\n")); lines > 40 {
		t.Fatalf("teardown report is %d lines", lines)
	}
	if strings.Contains(first, "package src") {
		t.Fatal("teardown report embedded worktree contents")
	}
}
