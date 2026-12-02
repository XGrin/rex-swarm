package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"rex-swarm/internal/runtime/fake"
)

type ckFixture struct {
	t     *testing.T
	repo  string
	dir   string
	tmp   string
	wt    string
	coord env
	terms *fake.Runtime
}

func newCheckpointFixture(t *testing.T) *ckFixture {
	t.Helper()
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
	f := &ckFixture{t: t, repo: repo, dir: dir, tmp: tmp, coord: as("coordinator"), terms: terms}
	f.ok(f.coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "true")
	spec := write(t, tmp, "spec.json",
		`{"scope":"src","forbidden":"none","depends_on":[],"done_definition":"d","delivery":"evidence"}`)
	f.ok(f.coord, "task", "create", "--task", "T1", "--spec", spec)
	f.ok(f.coord, "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	f.ok(f.coord, "member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	f.wt = filepath.Join(filepath.Dir(repo), "app.swarm", "s1", "w1")
	if !exists(f.wt) {
		t.Fatalf("worker worktree missing at %s", f.wt)
	}
	return f
}

func (f *ckFixture) as(member string) env {
	e := env{"SWARM_MEMBER": member}
	for k, v := range f.coord {
		if k == "SWARM_MEMBER" {
			continue
		}
		e[k] = v
	}
	return e
}

func (f *ckFixture) ok(e env, args ...string) string {
	f.t.Helper()
	code, out, eout := swarm(f.t, e, args...)
	if code != 0 {
		f.t.Fatalf("swarm %v: exit %d: %s", args, code, eout)
	}
	return out
}

func (f *ckFixture) stopWorker() {
	f.t.Helper()
	f.ok(f.coord, "member", "stop", "--member", "w1", "--reason", "handoff")
}

// handoff runs the command with the global options first; extra holds
// additional global flags such as --request-id.
func (f *ckFixture) handoff(extra ...string) string {
	f.t.Helper()
	args := append([]string{}, extra...)
	args = append(args, "--json", "handoff", "--task", "T1", "--worker", "w2", "--agent", "droid", "--base", "HEAD")
	return f.ok(f.coord, args...)
}

func (f *ckFixture) absDir() string {
	f.t.Helper()
	dir, err := filepath.Abs(f.dir)
	if err != nil {
		f.t.Fatal(err)
	}
	return dir
}

func (f *ckFixture) checkpointDir(attempt, epoch int) string {
	return filepath.Join(f.absDir(), "artifacts", checkpointPathName("T1", attempt, epoch))
}

func (f *ckFixture) events(typ string) []map[string]any {
	f.t.Helper()
	out := f.ok(f.coord, "board", "--task", "T1")
	var found []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			f.t.Fatalf("event %q: %v", line, err)
		}
		if ev["type"] == typ {
			found = append(found, ev)
		}
	}
	return found
}

func (f *ckFixture) lastEvent(typ string) map[string]any {
	f.t.Helper()
	evs := f.events(typ)
	if len(evs) == 0 {
		f.t.Fatalf("no %s event", typ)
	}
	return evs[len(evs)-1]
}

// checkpointPathName mirrors the artifact directory naming of the CLI.
func checkpointPathName(task string, attempt, epoch int) string {
	return fmt.Sprintf("checkpoint-%s-a%d-e%d", task, attempt, epoch)
}

func checkpointOf(t *testing.T, ev map[string]any) map[string]any {
	t.Helper()
	data, ok := ev["data"].(map[string]any)
	if !ok {
		t.Fatalf("event has no data: %v", ev)
	}
	cp, ok := data["checkpoint"].(map[string]any)
	if !ok {
		t.Fatalf("event has no checkpoint: %v", data)
	}
	return cp
}

func readString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = string(raw)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return out
}

func TestHandoffCheckpointTrackedChanges(t *testing.T) {
	f := newCheckpointFixture(t)
	src := filepath.Join(f.wt, "src", "a.go")
	modified := "package src\n\nfunc A() {}\n"
	if err := os.WriteFile(src, []byte(modified), 0o600); err != nil {
		t.Fatal(err)
	}
	f.stopWorker()
	out := f.handoff()
	if !strings.Contains(out, `"ok": true`) {
		t.Fatalf("handoff output: %s", out)
	}

	cp := checkpointOf(t, f.lastEvent("handoff"))
	dir := f.checkpointDir(1, 1)
	if cp["path"] != dir {
		t.Fatalf("checkpoint path %v, want %s", cp["path"], dir)
	}
	if cp["attempt"].(float64) != 1 || cp["epoch"].(float64) != 1 || cp["worker"] != "w1" {
		t.Fatalf("checkpoint identity %v", cp)
	}
	head := gitIn(t, f.wt, "rev-parse", "HEAD")
	if got := readString(t, filepath.Join(dir, "head")); got != head+"\n" {
		t.Fatalf("head file %q, want %s", got, head)
	}
	if status := readString(t, filepath.Join(dir, "status")); !strings.Contains(status, "src/a.go") {
		t.Fatalf("status misses the change: %q", status)
	}
	patch := readString(t, filepath.Join(dir, "tracked.patch"))
	if !strings.Contains(patch, "func A()") {
		t.Fatalf("patch misses the change:\n%s", patch)
	}
	if cp["status_entries"].(float64) != 1 {
		t.Fatalf("status entries %v", cp["status_entries"])
	}
	if got := cp["tracked_files"].([]any); !reflect.DeepEqual(got, []any{"src/a.go"}) {
		t.Fatalf("tracked files %v", got)
	}
	restore := cp["restore"].(string)
	if !strings.Contains(restore, "git apply --binary "+dir+"/tracked.patch") {
		t.Fatalf("restore instructions %q", restore)
	}

	// The old worktree is left exactly as the worker had it.
	if got := readString(t, src); got != modified {
		t.Fatalf("old worktree changed to %q", got)
	}

	// The patch restores the change in a fresh worktree at the same commit.
	dest := filepath.Join(t.TempDir(), "restore")
	gitIn(t, f.repo, "worktree", "add", "--detach", dest, head)
	gitIn(t, dest, "apply", "--binary", filepath.Join(dir, "tracked.patch"))
	if got := readString(t, filepath.Join(dest, "src", "a.go")); got != modified {
		t.Fatalf("restored file %q", got)
	}
}

func TestHandoffCheckpointUntrackedFiles(t *testing.T) {
	f := newCheckpointFixture(t)
	notes := filepath.Join(f.wt, "notes.txt")
	if err := os.WriteFile(notes, []byte("draft\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f.wt, "scratch"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.wt, "scratch", "todo.md"), []byte("todo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.stopWorker()
	f.handoff()

	cp := checkpointOf(t, f.lastEvent("handoff"))
	dir := f.checkpointDir(1, 1)
	entries := cp["untracked"].([]any)
	if len(entries) != 2 {
		t.Fatalf("untracked entries %v", entries)
	}
	got := map[string]map[string]any{}
	for _, raw := range entries {
		e := raw.(map[string]any)
		got[e["path"].(string)] = e
	}
	for _, name := range []string{"notes.txt", "scratch/todo.md"} {
		e, ok := got[name]
		if !ok || e["copied"] != true {
			t.Fatalf("%s not copied: %v", name, got)
		}
	}
	if content := readString(t, filepath.Join(dir, "untracked", "notes.txt")); content != "draft\n" {
		t.Fatalf("copied notes %q", content)
	}
	if content := readString(t, filepath.Join(dir, "untracked", "scratch", "todo.md")); content != "todo\n" {
		t.Fatalf("copied todo %q", content)
	}
	manifest := readString(t, filepath.Join(dir, "untracked.txt"))
	for _, want := range []string{"copied notes.txt", "copied scratch/todo.md"} {
		if !strings.Contains(manifest, want) {
			t.Fatalf("manifest misses %q:\n%s", want, manifest)
		}
	}
	if content := readString(t, notes); content != "draft\n" {
		t.Fatalf("old worktree untracked file changed to %q", content)
	}
}

func TestHandoffCheckpointCleanWorktree(t *testing.T) {
	f := newCheckpointFixture(t)
	f.stopWorker()
	f.handoff()

	cp := checkpointOf(t, f.lastEvent("handoff"))
	dir := f.checkpointDir(1, 1)
	if cp["status_entries"].(float64) != 0 {
		t.Fatalf("status entries %v", cp["status_entries"])
	}
	if _, ok := cp["tracked_files"]; ok {
		t.Fatalf("clean worktree has tracked files: %v", cp)
	}
	if _, ok := cp["untracked"]; ok {
		t.Fatalf("clean worktree has untracked entries: %v", cp)
	}
	if _, err := os.Stat(filepath.Join(dir, "tracked.patch")); !os.IsNotExist(err) {
		t.Fatalf("clean worktree wrote a patch: %v", err)
	}
	if status := readString(t, filepath.Join(dir, "status")); status != "" {
		t.Fatalf("status file %q", status)
	}
	if manifest := readString(t, filepath.Join(dir, "untracked.txt")); manifest != "" {
		t.Fatalf("untracked manifest %q", manifest)
	}
	if !strings.Contains(cp["restore"].(string), "had no uncommitted changes") {
		t.Fatalf("restore instructions %q", cp["restore"])
	}
}

func TestHandoffCheckpointSkipsOversizedUntracked(t *testing.T) {
	f := newCheckpointFixture(t)
	big := filepath.Join(f.wt, "big.bin")
	if err := os.WriteFile(big, bytes.Repeat([]byte("x"), maxCheckpointFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	f.stopWorker()
	f.handoff()

	cp := checkpointOf(t, f.lastEvent("handoff"))
	dir := f.checkpointDir(1, 1)
	entries := cp["untracked"].([]any)
	if len(entries) != 1 {
		t.Fatalf("untracked entries %v", entries)
	}
	e := entries[0].(map[string]any)
	if e["copied"] != false {
		t.Fatalf("oversized file copied: %v", e)
	}
	if reason, _ := e["reason"].(string); !strings.Contains(reason, "per-file limit") {
		t.Fatalf("skip reason %q", reason)
	}
	if _, err := os.Stat(filepath.Join(dir, "untracked", "big.bin")); !os.IsNotExist(err) {
		t.Fatalf("oversized file was copied: %v", err)
	}
	manifest := readString(t, filepath.Join(dir, "untracked.txt"))
	if !strings.Contains(manifest, "skipped big.bin") {
		t.Fatalf("manifest %q", manifest)
	}
	if status := readString(t, filepath.Join(dir, "status")); !strings.Contains(status, "big.bin") {
		t.Fatalf("status misses the untracked file: %q", status)
	}
}

func TestHandoffRefusedWhileOldProcessRuns(t *testing.T) {
	f := newCheckpointFixture(t)
	if err := os.WriteFile(filepath.Join(f.wt, "src", "a.go"), []byte("package src\n\nfunc A() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, eout := swarm(t, f.coord, "handoff", "--task", "T1", "--worker", "w2", "--agent", "droid", "--base", "HEAD")
	if code != 5 || !strings.Contains(eout, "still running") {
		t.Fatalf("handoff exit %d: %s", code, eout)
	}
	if _, err := os.Stat(f.checkpointDir(1, 1)); !os.IsNotExist(err) {
		t.Fatalf("rejected handoff left a checkpoint: %v", err)
	}

	code, _, eout = swarm(t, f.as("core"), "restart", "--task", "T1", "--reason", "stuck")
	if code != 5 || !strings.Contains(eout, "still running") {
		t.Fatalf("restart exit %d: %s", code, eout)
	}
	if _, err := os.Stat(f.checkpointDir(1, 1)); !os.IsNotExist(err) {
		t.Fatalf("rejected restart left a checkpoint: %v", err)
	}
}

func TestRestartCheckpoint(t *testing.T) {
	f := newCheckpointFixture(t)
	src := filepath.Join(f.wt, "src", "a.go")
	modified := "package src\n\nfunc A() {}\n"
	if err := os.WriteFile(src, []byte(modified), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.wt, "notes.txt"), []byte("draft\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.stopWorker()
	f.ok(f.as("core"), "--json", "restart", "--task", "T1", "--reason", "stuck")

	cp := checkpointOf(t, f.lastEvent("restart"))
	dir := f.checkpointDir(1, 1)
	if cp["path"] != dir || cp["epoch"].(float64) != 1 {
		t.Fatalf("checkpoint %v", cp)
	}
	if !strings.Contains(readString(t, filepath.Join(dir, "tracked.patch")), "func A()") {
		t.Fatalf("restart checkpoint has no patch")
	}
	if !strings.Contains(readString(t, filepath.Join(dir, "untracked.txt")), "copied notes.txt") {
		t.Fatalf("restart checkpoint has no untracked copy")
	}
	state := f.ok(f.coord, "--json", "status")
	if !strings.Contains(state, `"assignment_epoch": 2`) || !strings.Contains(state, `"restart_count": 1`) {
		t.Fatalf("restart did not advance the epoch:\n%s", state)
	}
	if got := readString(t, src); got != modified {
		t.Fatalf("restart changed the old worktree to %q", got)
	}
}

func TestHandoffRequestIDDoesNotDuplicateCheckpoint(t *testing.T) {
	f := newCheckpointFixture(t)
	if err := os.WriteFile(filepath.Join(f.wt, "src", "a.go"), []byte("package src\n\nfunc A() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.stopWorker()
	out := f.handoff("--request-id", "req-dup")
	if !strings.Contains(out, `"ok": true`) {
		t.Fatalf("first handoff: %s", out)
	}
	dir := f.checkpointDir(1, 1)
	before := snapshotTree(t, dir)

	out = f.handoff("--request-id", "req-dup")
	if !strings.Contains(out, `"duplicate": true`) {
		t.Fatalf("second handoff: %s", out)
	}
	if after := snapshotTree(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatalf("checkpoint rewritten by the duplicate request")
	}
	if evs := f.events("handoff"); len(evs) != 1 {
		t.Fatalf("handoff events %d, want 1", len(evs))
	}
	artifacts, err := os.ReadDir(filepath.Join(f.absDir(), "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range artifacts {
		if strings.HasPrefix(e.Name(), "checkpoint-T1-") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, []string{"checkpoint-T1-a1-e1"}) {
		t.Fatalf("checkpoint directories %v", names)
	}

	// The same id with different arguments is a different request.
	code, _, eout := swarm(t, f.coord, "--request-id", "req-dup", "handoff", "--task", "T1",
		"--worker", "w3", "--agent", "droid", "--base", "HEAD")
	if code != 2 || !strings.Contains(eout, "different content") {
		t.Fatalf("reused request id exit %d: %s", code, eout)
	}
}

func TestHandoffCheckpointTotalLimit(t *testing.T) {
	f := newCheckpointFixture(t)
	for i := 0; i < 11; i++ {
		name := filepath.Join(f.wt, fmt.Sprintf("blob%02d.bin", i))
		if err := os.WriteFile(name, bytes.Repeat([]byte("y"), maxCheckpointFile), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.stopWorker()
	f.handoff()

	cp := checkpointOf(t, f.lastEvent("handoff"))
	dir := f.checkpointDir(1, 1)
	entries := cp["untracked"].([]any)
	if len(entries) != 11 {
		t.Fatalf("untracked entries %d", len(entries))
	}
	copied := 0
	for _, raw := range entries {
		e := raw.(map[string]any)
		if e["copied"] == true {
			copied++
			continue
		}
		if reason, _ := e["reason"].(string); !strings.Contains(reason, "total limit") {
			t.Fatalf("unexpected skip reason %q", reason)
		}
		if _, err := os.Stat(filepath.Join(dir, "untracked", e["path"].(string))); !os.IsNotExist(err) {
			t.Fatalf("%s was copied past the total limit", e["path"])
		}
	}
	if copied != 10 {
		t.Fatalf("copied %d files, want 10", copied)
	}
}

func TestRestartRejectionDiscardsCheckpoint(t *testing.T) {
	f := newCheckpointFixture(t)
	if err := os.WriteFile(filepath.Join(f.wt, "src", "a.go"), []byte("package src\n\nfunc A() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.stopWorker()
	// A coordinator may not restart a task (T17), so the checkpoint written
	// before the reducer rejected the event must be removed again.
	code, _, _ := swarm(t, f.coord, "restart", "--task", "T1", "--reason", "stuck")
	if code != 3 {
		t.Fatalf("coordinator restart exit %d, want 3", code)
	}
	if _, err := os.Stat(f.checkpointDir(1, 1)); !os.IsNotExist(err) {
		t.Fatalf("rejected restart left a checkpoint: %v", err)
	}
}

func TestHandoffCheckpointReachesNewWorkerInbox(t *testing.T) {
	f := newCheckpointFixture(t)
	if err := os.WriteFile(filepath.Join(f.wt, "src", "a.go"), []byte("package src\n\nfunc A() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.stopWorker()
	f.handoff()
	dir := f.checkpointDir(1, 1)

	f.ok(f.coord, "member", "register", "--member", "w2", "--role", "worker", "--agent", "droid",
		"--block", "block:w2", "--pid", "2002")
	f.terms.Idle("block:w2", 2002)
	f.ok(f.as("monitor"), "monitor", "--once")
	if len(f.terms.Submitted) != 1 {
		t.Fatalf("monitor submitted %+v", f.terms.Submitted)
	}
	m := regexp.MustCompile(`--delivery (\d+)`).FindStringSubmatch(f.terms.Submitted[0].Text)
	if m == nil {
		t.Fatalf("no delivery in %q", f.terms.Submitted[0].Text)
	}
	inbox := f.ok(f.as("w2"), "inbox", "--delivery", m[1])
	if !strings.Contains(inbox, dir) {
		t.Fatalf("inbox misses the checkpoint path %s:\n%s", dir, inbox)
	}
	if !strings.Contains(inbox, "git apply --binary") {
		t.Fatalf("inbox misses restore instructions:\n%s", inbox)
	}
}

func TestReplayedHandoffChecksSender(t *testing.T) {
	f := newCheckpointFixture(t)
	f.stopWorker()
	f.ok(f.coord, "--request-id", "h-once", "handoff", "--task", "T1", "--worker", "w2", "--agent", "droid", "--base", "HEAD", "--reason", "take over")
	// Same sender repeating the request id succeeds as a duplicate.
	out := f.ok(f.coord, "--json", "--request-id", "h-once", "handoff", "--task", "T1", "--worker", "w2", "--agent", "droid", "--base", "HEAD", "--reason", "take over")
	if !strings.Contains(out, `"duplicate": true`) {
		t.Fatalf("same-sender replay = %s", out)
	}
	// A different sender reusing the same request id must be rejected.
	if code, _, _ := swarm(t, f.as("w1"), "--request-id", "h-once", "handoff", "--task", "T1", "--worker", "w2", "--agent", "droid", "--base", "HEAD", "--reason", "take over"); code != 2 {
		t.Fatalf("different-sender replay exit %d, want 2", code)
	}
	// Missing SWARM_MEMBER returns UNAUTHORIZED (3).
	anon := env{"SWARM_DIR": f.dir, "SWARM_ADAPTERS": filepath.Join("..", "..", "adapters")}
	if code, _, _ := swarm(t, anon, "--request-id", "h-once", "handoff", "--task", "T1", "--worker", "w2", "--agent", "droid", "--base", "HEAD", "--reason", "take over"); code != 3 {
		t.Fatalf("anonymous replay exit %d, want 3", code)
	}
}
