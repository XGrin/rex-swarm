package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// newRepo creates a repository with one commit and returns it and the commit.
func newRepo(t *testing.T) (Repo, string) {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "base"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	r := Repo{dir}
	head, err := r.Head()
	if err != nil {
		t.Fatal(err)
	}
	return r, head
}

func commitFile(t *testing.T, r Repo, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.Dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", name}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", name}} {
		if _, err := r.run(args...); err != nil {
			t.Fatal(err)
		}
	}
	head, err := r.Head()
	if err != nil {
		t.Fatal(err)
	}
	return head
}

func TestWorktreesAndChecks(t *testing.T) {
	main, base := newRepo(t)
	wt := Repo{filepath.Join(t.TempDir(), "w1")}
	if err := main.AddWorktree(wt.Dir, "swarm/s1/T1", base); err != nil {
		t.Fatal(err)
	}
	if b, _ := wt.CurrentBranch(); b != "swarm/s1/T1" {
		t.Fatalf("branch %q", b)
	}
	head := commitFile(t, wt, "a.go", "package a\n")
	if tip, _ := main.Branch("swarm/s1/T1"); tip != head {
		t.Fatalf("branch tip %s, want %s", tip, head)
	}
	if tip, err := main.Branch("swarm/s1/none"); tip != "" || err != nil {
		t.Fatalf("missing branch: %q %v", tip, err)
	}
	if ok, _ := main.IsAncestor(base, head); !ok {
		t.Fatal("base should be an ancestor of head")
	}
	if ok, _ := main.IsAncestor(head, base); ok {
		t.Fatal("head is not an ancestor of base")
	}
	if files, _ := main.ChangedFiles(base, head); !slices.Equal(files, []string{"a.go"}) {
		t.Fatalf("changed %v", files)
	}
	short := head[:8]
	if full, err := main.Commit(short); err != nil || full != head {
		t.Fatalf("resolve %s: %s %v", short, full, err)
	}
	if _, err := main.Commit("-h"); err == nil {
		t.Fatal("a flag-like revision must not resolve")
	}

	if d, _ := wt.Dirty(true); len(d) != 0 {
		t.Fatalf("clean worktree reported %v", d)
	}
	os.WriteFile(filepath.Join(wt.Dir, "tmp.log"), []byte("x"), 0o644)
	if d, _ := wt.Dirty(true); len(d) != 1 {
		t.Fatalf("untracked file not reported: %v", d)
	}
	if d, _ := wt.Dirty(false); len(d) != 0 {
		t.Fatalf("untracked file counted as a tracked change: %v", d)
	}

	review := Repo{filepath.Join(t.TempDir(), "v1")}
	if err := main.AddDetachedWorktree(review.Dir, base); err != nil {
		t.Fatal(err)
	}
	if err := review.Detach(head); err != nil {
		t.Fatal(err)
	}
	if h, _ := review.Head(); h != head {
		t.Fatalf("review head %s", h)
	}
	if b, _ := review.CurrentBranch(); b != "" {
		t.Fatalf("review tree is on branch %q", b)
	}
	if err := main.AddWorktree(filepath.Join(t.TempDir(), "again"), "swarm/s1/T1", base); err == nil {
		t.Fatal("a branch cannot be checked out twice")
	}
	if p, _ := main.CheckedOut("swarm/s1/T1"); p == "" || filepath.Base(p) != "w1" {
		t.Fatalf("checked out at %q", p)
	}
	if p, _ := main.CheckedOut("nope"); p != "" {
		t.Fatalf("missing branch checked out at %q", p)
	}
}

func TestMergeAndFastForward(t *testing.T) {
	main, base := newRepo(t)
	main.run("config", "user.name", "t")
	main.run("config", "user.email", "t@t")
	branch := func(name, file, content string) string {
		t.Helper()
		wt := Repo{filepath.Join(t.TempDir(), name)}
		if err := main.AddWorktree(wt.Dir, name, base); err != nil {
			t.Fatal(err)
		}
		return commitFile(t, wt, file, content)
	}
	a := branch("a", "a.txt", "a\n")
	b := branch("b", "b.txt", "b\n")
	c := branch("c", "a.txt", "conflict\n")

	in := Repo{filepath.Join(t.TempDir(), "integration")}
	if err := main.AddWorktree(in.Dir, "integration", base); err != nil {
		t.Fatal(err)
	}
	if conflicts, err := in.Merge(a, "integrate a"); err != nil || conflicts != nil {
		t.Fatal(conflicts, err)
	}
	if h, _ := in.Head(); h != a {
		t.Fatalf("first merge should fast-forward to %s, got %s", a, h)
	}
	if conflicts, err := in.Merge(b, "integrate b"); err != nil || conflicts != nil {
		t.Fatal(conflicts, err)
	}
	merged, _ := in.Head()
	if p, _ := in.FirstParent(merged); p != a {
		t.Fatalf("merge commit parent %s, want %s", p, a)
	}
	conflicts, err := in.Merge(c, "integrate c")
	if err != nil || !slices.Equal(conflicts, []string{"a.txt"}) {
		t.Fatalf("conflicts %v %v", conflicts, err)
	}
	if h, _ := in.Head(); h != merged {
		t.Fatal("a conflicting merge must leave the branch where it was")
	}
	if d, _ := in.Dirty(true); len(d) != 0 {
		t.Fatalf("aborted merge left %v", d)
	}
	if err := in.ResetHard(a); err != nil {
		t.Fatal(err)
	}
	if p, _ := in.FirstParent(base); p != "" {
		t.Fatalf("root commit parent %q", p)
	}

	if err := main.UpdateBranch("b", a, "0000000000000000000000000000000000000000"); err == nil {
		t.Fatal("update with a wrong old value must fail")
	}
	if err := main.FastForward(a); err != nil {
		t.Fatal(err)
	}
	if h, _ := main.Head(); h != a {
		t.Fatalf("main at %s", h)
	}
	if err := main.FastForward(c); err == nil {
		t.Fatal("a non fast-forward must be refused")
	}
}
