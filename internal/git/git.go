// Package git runs the few Git operations Core needs. Every call passes its
// arguments as a list, never through a shell.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Repo is a working tree: the main checkout or one of its worktrees.
type Repo struct{ Dir string }

const timeout = 60 * time.Second

func (r Repo) run(args ...string) (string, error) {
	out, err := r.runRaw(args...)
	return strings.TrimRight(string(out), "\n"), err
}

// runRaw is run without trimming, for content where a trailing newline is
// part of the data, such as a binary-safe diff.
func (r Repo) runRaw(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", r.Dir}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// TopLevel returns the root of the working tree containing dir.
func TopLevel(dir string) (string, error) {
	return Repo{dir}.run("rev-parse", "--show-toplevel")
}

// Commit resolves rev to a full commit id.
func (r Repo) Commit(rev string) (string, error) {
	return r.run("rev-parse", "--verify", "--end-of-options", rev+"^{commit}")
}

// Head returns the commit checked out in this working tree.
func (r Repo) Head() (string, error) { return r.Commit("HEAD") }

// Branch returns the commit at the tip of a local branch, or "" if the
// branch does not exist.
func (r Repo) Branch(name string) (string, error) {
	out, err := r.run("rev-parse", "--verify", "--quiet", "refs/heads/"+name)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	return out, err
}

// IsAncestor reports whether a is an ancestor of (or equal to) b.
func (r Repo) IsAncestor(a, b string) (bool, error) {
	_, err := r.run("merge-base", "--is-ancestor", a, b)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// Dirty lists uncommitted changes. With untracked, files not ignored by Git
// count too; otherwise only changes to tracked files do.
func (r Repo) Dirty(untracked bool) ([]string, error) {
	mode := "--untracked-files=no"
	if untracked {
		mode = "--untracked-files=all"
	}
	out, err := r.run("status", "--porcelain", mode)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

// ChangedFiles lists the paths that differ between base and head.
func (r Repo) ChangedFiles(base, head string) ([]string, error) {
	out, err := r.run("diff", "--name-only", "--no-renames", base, head, "--")
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

// Status returns `git status --porcelain` as Git printed it.
func (r Repo) Status() (string, error) {
	out, err := r.runRaw("status", "--porcelain")
	return strings.TrimRight(string(out), "\n"), err
}

// TrackedChanges lists the tracked files that differ from HEAD, staged or not.
func (r Repo) TrackedChanges() ([]string, error) {
	out, err := r.run("diff", "--name-only", "HEAD", "--")
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

// Patch returns the tracked modifications against HEAD as one binary-safe
// patch that `git apply` can restore in another worktree.
func (r Repo) Patch() ([]byte, error) {
	return r.runRaw("diff", "--binary", "HEAD", "--")
}

// Untracked lists the files Git does not track and is not told to ignore.
func (r Repo) Untracked() ([]string, error) {
	out, err := r.runRaw("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range strings.Split(string(out), "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// AddWorktree checks out branch at path, creating the branch at base when it
// does not exist yet.
func (r Repo) AddWorktree(path, branch, base string) error {
	tip, err := r.Branch(branch)
	if err != nil {
		return err
	}
	if tip == "" {
		_, err = r.run("worktree", "add", "-b", branch, "--", path, base)
	} else {
		_, err = r.run("worktree", "add", "--", path, branch)
	}
	return err
}

// AddDetachedWorktree checks out commit at path without a branch.
func (r Repo) AddDetachedWorktree(path, commit string) error {
	_, err := r.run("worktree", "add", "--detach", "--", path, commit)
	return err
}

// CurrentBranch returns the branch checked out here, or "" when detached.
func (r Repo) CurrentBranch() (string, error) {
	out, err := r.run("symbolic-ref", "--quiet", "--short", "HEAD")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	return out, err
}

// Detach checks out commit without a branch.
func (r Repo) Detach(commit string) error {
	_, err := r.run("checkout", "--quiet", "--detach", commit)
	return err
}

// SwitchBranch checks out branch in this worktree, creating it at base when
// it does not exist yet. Callers must ensure the worktree is clean first.
func (r Repo) SwitchBranch(branch, base string) error {
	tip, err := r.Branch(branch)
	if err != nil {
		return err
	}
	if tip == "" {
		_, err = r.run("checkout", "--quiet", "-b", branch, base)
	} else {
		_, err = r.run("checkout", "--quiet", branch)
	}
	return err
}

// CommonDir returns the shared Git directory, where info/exclude lives.
func (r Repo) CommonDir() (string, error) {
	return r.run("rev-parse", "--path-format=absolute", "--git-common-dir")
}

// Merge merges commit into the checked-out branch, fast-forwarding when it
// can. On a conflict it aborts and returns the conflicting paths.
func (r Repo) Merge(commit, message string) (conflicts []string, err error) {
	if _, err = r.run("merge", "--no-edit", "-m", message, commit); err == nil {
		return nil, nil
	}
	out, uerr := r.run("diff", "--name-only", "--diff-filter=U")
	if uerr != nil || out == "" {
		return nil, err
	}
	if _, aerr := r.run("merge", "--abort"); aerr != nil {
		return nil, aerr
	}
	return strings.Split(out, "\n"), nil
}

// ResetHard moves the checked-out branch and working tree to commit. Only
// call it on worktrees Core manages.
func (r Repo) ResetHard(commit string) error {
	_, err := r.run("reset", "--quiet", "--hard", commit)
	return err
}

// FirstParent returns the first parent of commit, or "" for a root commit.
func (r Repo) FirstParent(commit string) (string, error) {
	out, err := r.run("rev-list", "--parents", "-n", "1", commit)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) < 2 {
		return "", nil
	}
	return fields[1], nil
}

// CheckedOut returns the worktree that has branch checked out, or "".
func (r Repo) CheckedOut(branch string) (string, error) {
	out, err := r.run("worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	var path string
	for _, line := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			path = p
		}
		if line == "branch refs/heads/"+branch {
			return path, nil
		}
	}
	return "", nil
}

// FastForward moves the checked-out branch to commit, refusing anything but
// a fast-forward.
func (r Repo) FastForward(commit string) error {
	_, err := r.run("merge", "--quiet", "--ff-only", commit)
	return err
}

// UpdateBranch moves a branch that is not checked out from old to commit,
// failing if it no longer points at old.
func (r Repo) UpdateBranch(branch, commit, old string) error {
	_, err := r.run("update-ref", "refs/heads/"+branch, commit, old)
	return err
}

// RemoveWorktree removes a worktree without --force. Git refuses when the
// worktree has modified or untracked files, so a dirty tree is never
// discarded by accident.
func (r Repo) RemoveWorktree(path string) error {
	_, err := r.run("worktree", "remove", "--", path)
	return err
}

// DeleteBranch deletes a branch that is not checked out, but only while its
// tip is still old. The caller must have verified the tip is reachable from
// another branch; this never bypasses that check.
func (r Repo) DeleteBranch(name, old string) error {
	_, err := r.run("update-ref", "-d", "refs/heads/"+name, old)
	return err
}
