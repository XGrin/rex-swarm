package sidebar

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"rex-swarm/internal/board"
)

const logName = "board.jsonl"

type fixture struct {
	t     testing.TB
	store *board.Store
	n     int
}

func newFixture(t testing.TB) *fixture {
	t.Helper()
	store, err := board.Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, store: store}
	f.event(board.ActorCoordinator, "init", "", map[string]any{
		"swarm_id": "s1", "repo": "/repo", "goal": "g", "test_command": "go test ./...",
		"target_branch": "main", "base_commit": "base0",
		"limits": board.Limits{MaxRework: 3, MaxHandoffs: 2, MaxRestarts: 2},
	}, "")
	return f
}

func (f *fixture) event(from, typ, task string, data any, body string) int64 {
	f.t.Helper()
	f.n++
	req := board.Request{RequestID: fmt.Sprintf("r%d", f.n), From: from, Type: typ, Task: task, Body: body}
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			f.t.Fatal(err)
		}
		req.Data = raw
	}
	res, err := f.store.Append(req)
	if err != nil {
		f.t.Fatalf("%s %s: %v", typ, task, err)
	}
	return res.EventID
}

func (f *fixture) note(body string) int64 {
	return f.event("w1", "note", "", nil, body)
}

func taskData(deps ...string) map[string]any {
	if deps == nil {
		deps = []string{}
	}
	return map[string]any{"spec": map[string]any{
		"scope": "internal/x", "forbidden": "none", "depends_on": deps,
		"done_definition": "go test ./... passes", "delivery": "evidence",
	}}
}

func TestOpenReportsUnreadableBoard(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(dir)
	if err == nil || r != nil {
		t.Fatalf("Open(%s) = %v, %v", dir, r, err)
	}
	if !strings.Contains(err.Error(), "sidebar: open") || !strings.Contains(err.Error(), dir) {
		t.Fatalf("error does not name the directory: %v", err)
	}
}

// The first Refresh returns the snapshot and the whole history; later calls
// return only newly committed events, in order and without duplicates.
func TestRefreshFirstLoadAndIncrements(t *testing.T) {
	f := newFixture(t)
	f.event(board.ActorCoordinator, "task_create", "T1", taskData(), "")
	f.event(board.ActorCoordinator, "task_create", "T2", taskData("T1"), "")
	f.event(board.ActorCoordinator, "member_register", "", map[string]any{
		"member": "w1", "role": board.RoleWorker, "agent": "droid",
		"block_id": "b1", "session_id": "s1", "pid": 42, "worktree": "/wt/w1",
	}, "")
	f.note("a")
	f.note("b")

	r, err := Open(f.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	st, evs, err := r.Refresh()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 6 {
		t.Fatalf("first read returned %d events, want 6", len(evs))
	}
	for i := range evs {
		if evs[i].ID != int64(i+1) {
			t.Fatalf("event %d has id %d", i, evs[i].ID)
		}
	}
	if st.LastEventID != evs[len(evs)-1].ID {
		t.Fatalf("snapshot ends at %d, last event %d", st.LastEventID, evs[len(evs)-1].ID)
	}
	if len(st.Tasks) != 2 || st.Tasks["T2"] == nil {
		t.Fatalf("tasks = %+v", st.Tasks)
	}
	if deps := st.Tasks["T2"].Spec.Deps(); len(deps) != 1 || deps[0] != "T1" {
		t.Fatalf("T2 deps = %v", deps)
	}
	if st.Members["w1"] == nil {
		t.Fatalf("members = %+v", st.Members)
	}

	// An idle read is an empty delta, not an error and not a new cursor.
	at := st.LastEventID
	st, evs, err = r.Refresh()
	if err != nil || len(evs) != 0 {
		t.Fatalf("idle read: %d events, %v", len(evs), err)
	}
	if st.LastEventID != at {
		t.Fatalf("idle read moved the state to %d, want %d", st.LastEventID, at)
	}

	f.note("c")
	st, evs, err = r.Refresh()
	if err != nil || len(evs) != 1 || evs[0].Body != "c" {
		t.Fatalf("one-event read: %+v, %v", evs, err)
	}
	if st.LastEventID != evs[0].ID || evs[0].ID != at+1 {
		t.Fatalf("delta id %d, state %d, previous %d", evs[0].ID, st.LastEventID, at)
	}

	f.note("d")
	f.note("e")
	st, evs, err = r.Refresh()
	if err != nil || len(evs) != 2 || evs[0].Body != "d" || evs[1].Body != "e" {
		t.Fatalf("batch read: %+v, %v", evs, err)
	}
	if evs[0].ID != evs[1].ID-1 || st.LastEventID != evs[1].ID {
		t.Fatalf("batch is not contiguous: %+v, state %d", evs, st.LastEventID)
	}
	want, err := f.store.State()
	if err != nil {
		t.Fatal(err)
	}
	sameState(t, st, want)
}

func sameState(t *testing.T, got, want *board.State) {
	t.Helper()
	rawGot, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	rawWant, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rawGot, rawWant) {
		t.Fatalf("reader state differs from board state:\n got %s\nwant %s", rawGot, rawWant)
	}
}

// A reader polling while events are committed still sees one contiguous,
// gap-free sequence up to the snapshot it returns.
func TestRefreshDuringWrites(t *testing.T) {
	f := newFixture(t)
	r, err := Open(f.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Refresh(); err != nil {
		t.Fatal(err)
	}

	const writes = 20
	done := make(chan error, 1)
	go func() {
		for i := 0; i < writes; i++ {
			_, err := f.store.Append(board.Request{
				RequestID: fmt.Sprintf("w%d", i), From: "w1", Type: "note", Body: "x",
			})
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	last := int64(1)
	finished := false
	deadline := time.After(30 * time.Second)
	for {
		st, evs, err := r.Refresh()
		if err != nil {
			t.Fatal(err)
		}
		for i := range evs {
			if evs[i].ID != last+1 {
				t.Fatalf("event %d follows %d", evs[i].ID, last)
			}
			last = evs[i].ID
		}
		if st.LastEventID != last {
			t.Fatalf("snapshot ends at %d, events read to %d", st.LastEventID, last)
		}
		if finished {
			if last != writes+1 {
				t.Fatalf("read %d events during writes, want %d", last-1, writes)
			}
			return
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			finished = true
		case <-deadline:
			t.Fatal("writer did not finish")
		default:
			time.Sleep(time.Millisecond)
		}
	}
}

// A broken read leaves the cursor where it was, so the events after the repair
// are delivered instead of skipped.
func TestRefreshKeepsCursorOnError(t *testing.T) {
	f := newFixture(t)
	r, err := Open(f.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	st, evs, err := r.Refresh()
	if err != nil || len(evs) != 1 || st.LastEventID != 1 {
		t.Fatalf("first read: %+v, %+v, %v", st, evs, err)
	}

	logPath := filepath.Join(f.store.Dir(), logName)
	committed, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	fh, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	fh.WriteString(`{"v":1,"id":2,"ts":` + "\n")
	fh.Close()

	st, evs, err = r.Refresh()
	if err == nil || board.CodeOf(err) != board.BoardCorrupt {
		t.Fatalf("damaged read: %+v, %+v, %v", st, evs, err)
	}
	if st != nil || evs != nil {
		t.Fatalf("damaged read returned partial data: %+v, %+v", st, evs)
	}
	if !strings.Contains(err.Error(), "sidebar: refresh") {
		t.Fatalf("error does not name the refresh: %v", err)
	}

	if err := os.WriteFile(logPath, committed, 0o600); err != nil {
		t.Fatal(err)
	}
	f.note("after")
	st, evs, err = r.Refresh()
	if err != nil || len(evs) != 1 || evs[0].Body != "after" || st.LastEventID != evs[0].ID {
		t.Fatalf("read after repair: %+v, %+v, %v", st, evs, err)
	}
}

// The replay state is private: even when a caller edits the view it received,
// later increments still apply to the reader's own snapshot.
func TestRefreshIsolatesCallerSnapshot(t *testing.T) {
	f := newFixture(t)
	f.event(board.ActorCoordinator, "task_create", "T1", taskData(), "")
	r, err := Open(f.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	st, evs, err := r.Refresh()
	if err != nil || len(evs) != 2 || st.Tasks["T1"] == nil {
		t.Fatalf("first read: %+v, %d events, %v", st, len(evs), err)
	}

	delete(st.Tasks, "T1")
	if _, evs, err := r.Refresh(); err != nil || len(evs) != 0 {
		t.Fatalf("idle read after editing the snapshot: %d events, %v", len(evs), err)
	}

	f.event(board.ActorCoordinator, "task_update", "T1", map[string]any{
		"limits": map[string]any{"max_rework": 1, "max_handoffs": 1, "max_restarts": 1},
	}, "")
	st, evs, err = r.Refresh()
	if err != nil {
		t.Fatalf("refresh after caller edited the snapshot: %v", err)
	}
	if len(evs) != 1 || st.Tasks["T1"] == nil {
		t.Fatalf("delta after caller edit: %d events, T1=%+v", len(evs), st.Tasks["T1"])
	}
	if st.Tasks["T1"].Limits.MaxRework != 1 {
		t.Fatalf("T1 limits not applied: %+v", st.Tasks["T1"].Limits)
	}
}

// A log truncated below the cursor is an error, not an empty delta; after the
// log is restored the next refresh still delivers only the new event.
func TestRefreshRejectsCursorPastLogEnd(t *testing.T) {
	f := newFixture(t)
	f.note("a")
	f.note("b")
	r, err := Open(f.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	st, evs, err := r.Refresh()
	if err != nil || len(evs) != 3 || st.LastEventID != 3 {
		t.Fatalf("first read: %d events, state %d, %v", len(evs), st.LastEventID, err)
	}

	logPath := filepath.Join(f.store.Dir(), logName)
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	if len(lines) != 3 {
		t.Fatalf("log has %d lines, want 3", len(lines))
	}
	truncated := append(bytes.Join(lines[:2], []byte("\n")), '\n')
	if err := os.WriteFile(logPath, truncated, 0o600); err != nil {
		t.Fatal(err)
	}

	st, evs, err = r.Refresh()
	if err == nil || board.CodeOf(err) != board.BoardCorrupt {
		t.Fatalf("truncated log: %+v, %+v, %v", st, evs, err)
	}
	if st != nil || evs != nil {
		t.Fatalf("truncated read returned partial data: %+v, %+v", st, evs)
	}

	if err := os.WriteFile(logPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	f.note("c")
	st, evs, err = r.Refresh()
	if err != nil || len(evs) != 1 || evs[0].Body != "c" || st.LastEventID != 4 {
		t.Fatalf("read after restore: %+v, %+v, %v", evs, st, err)
	}
}

type fileState struct {
	data []byte
	mod  time.Time
}

func snapshotTree(t *testing.T, dir string) map[string]fileState {
	t.Helper()
	out := map[string]fileState{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		out[rel] = fileState{data: data, mod: info.ModTime()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Reading a live board changes neither the log nor the snapshot.
func TestRefreshWritesNothing(t *testing.T) {
	f := newFixture(t)
	f.note("a")
	r, err := Open(f.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Refresh(); err != nil {
		t.Fatal(err)
	}

	f.note("b")
	before := snapshotTree(t, f.store.Dir())
	if _, _, err := r.Refresh(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Refresh(); err != nil {
		t.Fatal(err)
	}
	after := snapshotTree(t, f.store.Dir())
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("reads changed the board:\nbefore %+v\nafter  %+v", before, after)
	}
}

// A long history is read once; idle and incremental refreshes stay small.
func TestRefreshLongHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("long history")
	}
	f := newFixture(t)
	const history = 300
	for i := 0; i < history; i++ {
		f.note(fmt.Sprintf("n%d", i))
	}
	r, err := Open(f.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	st, evs, err := r.Refresh()
	first := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != history+1 || st.LastEventID != int64(history+1) {
		t.Fatalf("first read: %d events, state %d", len(evs), st.LastEventID)
	}

	start = time.Now()
	st, evs, err = r.Refresh()
	idle := time.Since(start)
	if err != nil || len(evs) != 0 || st.LastEventID != int64(history+1) {
		t.Fatalf("idle read: %d events, %v", len(evs), err)
	}

	f.note("tail")
	start = time.Now()
	st, evs, err = r.Refresh()
	increment := time.Since(start)
	if err != nil || len(evs) != 1 || evs[0].Body != "tail" || st.LastEventID != int64(history+2) {
		t.Fatalf("incremental read: %+v, %v", evs, err)
	}
	t.Logf("history=%d first=%s idle=%s increment=%s", history, first, idle, increment)
}

// After a first load without state.json, idle refreshes must reuse the cached
// snapshot instead of replaying the log or decoding the missing cache again.
func TestRefreshIdleReusesSnapshot(t *testing.T) {
	f := newFixture(t)
	const history = 200
	for i := 0; i < history; i++ {
		f.note(fmt.Sprintf("n%d", i))
	}
	if err := os.Remove(filepath.Join(f.store.Dir(), "state.json")); err != nil {
		t.Fatal(err)
	}

	r, err := Open(f.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	st, evs, err := r.Refresh()
	if err != nil || len(evs) != history+1 {
		t.Fatalf("first read: %d events, %v", len(evs), err)
	}

	again, evs, err := r.Refresh()
	if err != nil || len(evs) != 0 {
		t.Fatalf("idle read: %d events, %v", len(evs), err)
	}
	if again != st {
		t.Fatal("idle refresh rebuilt the snapshot instead of reusing it")
	}
	if again.LastEventID != st.LastEventID {
		t.Fatalf("idle view ends at %d, want %d", again.LastEventID, st.LastEventID)
	}
	want, err := f.store.State()
	if err != nil {
		t.Fatal(err)
	}
	sameState(t, again, want)

	allocs := testing.AllocsPerRun(20, func() {
		got, evs, err := r.Refresh()
		if err != nil || len(evs) != 0 || got != st {
			t.Fatalf("idle read rebuilt the snapshot: %d events, %v", len(evs), err)
		}
	})
	t.Logf("history=%d idle allocs/op=%.1f", history, allocs)
	if allocs > 100 {
		t.Fatalf("idle refresh allocated %.0f objects, want snapshot reuse", allocs)
	}
}

func BenchmarkRefresh(b *testing.B) {
	f := newFixture(b)
	for i := 0; i < 1000; i++ {
		f.note("x")
	}
	dir := f.store.Dir()
	b.Run("first", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			r, err := Open(dir)
			if err != nil {
				b.Fatal(err)
			}
			if _, _, err := r.Refresh(); err != nil {
				b.Fatal(err)
			}
		}
	})
	r, err := Open(dir)
	if err != nil {
		b.Fatal(err)
	}
	if _, _, err := r.Refresh(); err != nil {
		b.Fatal(err)
	}
	b.Run("idle", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, evs, err := r.Refresh()
			if err != nil || len(evs) != 0 {
				b.Fatalf("%d events, %v", len(evs), err)
			}
		}
	})
	b.Run("no-snapshot-idle", func(b *testing.B) {
		if err := os.Remove(filepath.Join(dir, "state.json")); err != nil && !os.IsNotExist(err) {
			b.Fatal(err)
		}
		cold, err := Open(dir)
		if err != nil {
			b.Fatal(err)
		}
		if _, _, err := cold.Refresh(); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, evs, err := cold.Refresh()
			if err != nil || len(evs) != 0 {
				b.Fatalf("%d events, %v", len(evs), err)
			}
		}
	})
}
