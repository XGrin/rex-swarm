package board

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

func note(s *Store, id, text string) (Result, error) {
	return s.Append(Request{RequestID: id, From: "w1", Type: "note", Body: text})
}

func readEvents(t *testing.T, dir string) []Event {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, logFile))
	if err != nil {
		t.Fatal(err)
	}
	var out []Event
	for _, line := range bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n")) {
		var ev Event
		if err := json.Unmarshal(line, &ev); err != nil {
			t.Fatalf("bad line %q: %v", line, err)
		}
		out = append(out, ev)
	}
	return out
}

// checkLog asserts ids are 1..n without gaps and that every request id is unique.
func checkLog(t *testing.T, dir string, n int) {
	t.Helper()
	evs := readEvents(t, dir)
	if len(evs) != n {
		t.Fatalf("log has %d events, want %d", len(evs), n)
	}
	seen := map[string]bool{}
	for i, ev := range evs {
		if ev.ID != int64(i+1) {
			t.Fatalf("event %d has id %d", i+1, ev.ID)
		}
		if seen[ev.RequestID] {
			t.Fatalf("request %s committed twice", ev.RequestID)
		}
		seen[ev.RequestID] = true
	}
}

// rebuilt returns the state replayed from the log alone.
func rebuilt(t *testing.T, dir string) *State {
	t.Helper()
	cp := t.TempDir()
	raw, err := os.ReadFile(filepath.Join(dir, logFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cp, logFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(cp)
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.State()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func sameState(t *testing.T, a, b *State) {
	t.Helper()
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if !bytes.Equal(ja, jb) {
		t.Fatalf("states differ:\n%s\n%s", ja, jb)
	}
}

func initStore(t *testing.T) *Store {
	t.Helper()
	return newHarness(t).s
}

// A02: concurrent writers in one process, each with its own Store.
func TestConcurrentAppendsGoroutines(t *testing.T) {
	dir := initStore(t).Dir()
	const writers, each = 8, 40
	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			s, err := Open(dir)
			if err != nil {
				errs <- err
				return
			}
			for i := 0; i < each; i++ {
				if _, err := note(s, fmt.Sprintf("g%d-%d", w, i), "x"); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	checkLog(t, dir, 1+writers*each)
	s, _ := Open(dir)
	st, err := s.State()
	if err != nil {
		t.Fatal(err)
	}
	sameState(t, st, rebuilt(t, dir))
}

// TestHelperWriter is the child side of TestConcurrentAppendsProcesses.
func TestHelperWriter(t *testing.T) {
	dir := os.Getenv("SWARM_TEST_DIR")
	if dir == "" {
		t.Skip("helper process")
	}
	n, _ := strconv.Atoi(os.Getenv("SWARM_TEST_COUNT"))
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := note(s, fmt.Sprintf("p%s-%d", os.Getenv("SWARM_TEST_WRITER"), i), "x"); err != nil {
			t.Fatal(err)
		}
	}
}

// A02: concurrent writers in separate processes.
func TestConcurrentAppendsProcesses(t *testing.T) {
	dir := initStore(t).Dir()
	const procs, each = 4, 40
	cmds := make([]*exec.Cmd, procs)
	for p := range cmds {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperWriter$")
		cmd.Env = append(os.Environ(), "SWARM_TEST_DIR="+dir, "SWARM_TEST_COUNT="+strconv.Itoa(each), "SWARM_TEST_WRITER="+strconv.Itoa(p))
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds[p] = cmd
		t.Cleanup(func() {
			if t.Failed() {
				t.Log(out.String())
			}
		})
	}
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("writer failed: %v", err)
		}
	}
	checkLog(t, dir, 1+procs*each)
	s, _ := Open(dir)
	st, err := s.State()
	if err != nil {
		t.Fatal(err)
	}
	sameState(t, st, rebuilt(t, dir))
}

func TestIdempotentRetry(t *testing.T) {
	s := initStore(t)
	first, err := note(s, "same", "x")
	if err != nil {
		t.Fatal(err)
	}
	again, err := note(s, "same", "x")
	if err != nil || !again.Duplicate || again.EventID != first.EventID {
		t.Fatalf("retry = %+v, %v", again, err)
	}
	if _, err := note(s, "same", "different"); CodeOf(err) != InvalidArgument {
		t.Fatalf("reused request id with new content: %v", err)
	}
	checkLog(t, s.Dir(), 2)
}

// A03: an append interrupted mid-line leaves an unterminated tail.
func TestTornTailIsBackedUpAndTruncated(t *testing.T) {
	s := initStore(t)
	if _, err := note(s, "n1", "x"); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(s.Dir(), logFile)
	f, _ := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"v":1,"id":3,"ts":"2026`)
	f.Close()

	// Readers ignore the tail without touching the file.
	st, err := s.State()
	if err != nil || st.LastEventID != 2 {
		t.Fatalf("state = %d, %v", st.LastEventID, err)
	}
	if raw, _ := os.ReadFile(logPath); raw[len(raw)-1] == '\n' {
		t.Fatal("a reader repaired the log")
	}

	res, err := note(s, "n2", "y")
	if err != nil || res.EventID != 3 {
		t.Fatalf("append after torn tail = %+v, %v", res, err)
	}
	checkLog(t, s.Dir(), 3)
	backups, _ := filepath.Glob(filepath.Join(s.Dir(), "artifacts", "torn-tail-*.bin"))
	if len(backups) != 1 {
		t.Fatalf("backups = %v", backups)
	}
	if raw, _ := os.ReadFile(backups[0]); string(raw) != `{"v":1,"id":3,"ts":"2026` {
		t.Fatalf("backup = %q", raw)
	}
}

// A03: the event is durable but the process dies before state.json is written.
func TestCrashBetweenAppendAndSnapshot(t *testing.T) {
	s := initStore(t)
	s.afterAppend = func() error { return fmt.Errorf("simulated crash") }
	res, err := note(s, "n1", "x")
	if err != nil || !res.SnapshotStale || res.EventID != 2 {
		t.Fatalf("result = %+v, %v", res, err)
	}

	fresh, _ := Open(s.Dir())
	st, err := fresh.State()
	if err != nil || st.LastEventID != 2 {
		t.Fatalf("replayed state = %d, %v", st.LastEventID, err)
	}
	again, err := note(fresh, "n1", "x")
	if err != nil || !again.Duplicate || again.EventID != 2 {
		t.Fatalf("retry after crash = %+v, %v", again, err)
	}
	checkLog(t, s.Dir(), 2)
}

func TestBrokenSnapshotIsRebuilt(t *testing.T) {
	h := newHarness(t)
	h.create("T1")
	h.assign("T1", "w1", "base0")
	want := rebuilt(t, h.s.Dir())
	for _, junk := range []string{"not json", `{"schema_version":1,"last_event_id":9,"last_offset":5}`, `{"schema_version":99}`} {
		if err := os.WriteFile(filepath.Join(h.s.Dir(), snapshotFile), []byte(junk), 0o600); err != nil {
			t.Fatal(err)
		}
		sameState(t, h.state(), want)
	}
}

func TestSnapshotMatchesReplay(t *testing.T) {
	h := newHarness(t)
	h.create("T1")
	h.create("T2", "T1")
	h.assign("T1", "w1", "base0")
	h.deliver("T1", "w1", "v1", "head1", "int1")
	h.assign("T2", "w2", "int1")
	sameState(t, h.state(), rebuilt(t, h.s.Dir()))
}

// A03: damage that is not a torn tail stops the board.
func TestCorruptionStopsWrites(t *testing.T) {
	corrupt := map[string]func(lines [][]byte) [][]byte{
		"bad middle line": func(l [][]byte) [][]byte { l[1] = []byte(`{"v":1,"id":2,`); return l },
		"id gap":          func(l [][]byte) [][]byte { l[1] = bytes.Replace(l[1], []byte(`"id":2`), []byte(`"id":5`), 1); return l },
		"duplicate id":    func(l [][]byte) [][]byte { return append(l[:2], l[1:]...) },
		"rejected event": func(l [][]byte) [][]byte {
			l[1] = bytes.Replace(l[1], []byte(`"from":"w1"`), []byte(`"from":""`), 1)
			return l
		},
	}
	for name, mutate := range corrupt {
		t.Run(name, func(t *testing.T) {
			s := initStore(t)
			note(s, "n1", "x")
			note(s, "n2", "y")
			logPath := filepath.Join(s.Dir(), logFile)
			raw, _ := os.ReadFile(logPath)
			lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
			damaged := append(bytes.Join(mutate(lines), []byte("\n")), '\n')
			os.WriteFile(logPath, damaged, 0o600)
			os.Remove(filepath.Join(s.Dir(), snapshotFile))

			if _, err := note(s, "n3", "z"); CodeOf(err) != BoardCorrupt {
				t.Fatalf("append on damaged board: %v", err)
			}
			if _, err := s.State(); CodeOf(err) != BoardCorrupt {
				t.Fatalf("read on damaged board: %v", err)
			}
			if after, _ := os.ReadFile(logPath); !bytes.Equal(after, damaged) {
				t.Fatal("a damaged board was modified")
			}
		})
	}
}

func TestLockTimeout(t *testing.T) {
	s := initStore(t)
	held := flock.New(filepath.Join(s.Dir(), lockFile))
	if err := held.Lock(); err != nil {
		t.Fatal(err)
	}
	defer held.Unlock()
	s.LockTimeout = 50 * time.Millisecond
	if _, err := note(s, "n1", "x"); CodeOf(err) != LockTimeout {
		t.Fatalf("append under a held lock: %v", err)
	}
	if _, err := s.State(); CodeOf(err) != LockTimeout {
		t.Fatalf("read under a held exclusive lock: %v", err)
	}
}

func TestRejectedRequestLeavesNoTrace(t *testing.T) {
	h := newHarness(t)
	before, _ := os.ReadFile(filepath.Join(h.s.Dir(), logFile))
	h.reject(InvalidArgument, ActorCoordinator, "assign", "T9", nil)
	h.reject(InvalidArgument, "w1", "note", "", nil)
	after, _ := os.ReadFile(filepath.Join(h.s.Dir(), logFile))
	if !bytes.Equal(before, after) {
		t.Fatal("a rejected request reached the log")
	}
}

// A reader that keeps its cursor sees each committed event exactly once and
// never an unterminated tail.
func TestEventsSince(t *testing.T) {
	s := initStore(t)
	if _, err := note(s, "n1", "x"); err != nil {
		t.Fatal(err)
	}
	evs, c, err := s.EventsSince(Cursor{})
	if err != nil || len(evs) != 2 || c.ID != 2 {
		t.Fatalf("first read: %d events, %+v, %v", len(evs), c, err)
	}
	if evs, again, err := s.EventsSince(c); err != nil || len(evs) != 0 || again != c {
		t.Fatalf("read without new events: %d events, %+v, %v", len(evs), again, err)
	}
	f, _ := os.OpenFile(filepath.Join(s.Dir(), logFile), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"v":1,"id":3,"ts":"2026`)
	f.Close()
	if evs, again, err := s.EventsSince(c); err != nil || len(evs) != 0 || again != c {
		t.Fatalf("read with a torn tail: %d events, %+v, %v", len(evs), again, err)
	}
	if _, err := note(s, "n2", "y"); err != nil {
		t.Fatal(err)
	}
	evs, c, err = s.EventsSince(c)
	if err != nil || len(evs) != 1 || evs[0].Body != "y" || c.ID != 3 {
		t.Fatalf("read after repair: %+v, %+v, %v", evs, c, err)
	}
}

// StateSince must return a snapshot and the delta up to that same boundary.
func TestStateSince(t *testing.T) {
	h := newHarness(t)
	h.create("T1")
	h.assign("T1", "w1", "base0")
	s := h.s

	all := readEvents(t, s.Dir())
	st, evs, cur, err := s.StateSince(Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != len(all) {
		t.Fatalf("first read returned %d events, want %d", len(evs), len(all))
	}
	for i := range evs {
		if evs[i].ID != all[i].ID || evs[i].RequestID != all[i].RequestID {
			t.Fatalf("event %d = %+v, want %+v", i, evs[i], all[i])
		}
	}
	if st.LastEventID != cur.ID || cur.ID != int64(len(all)) {
		t.Fatalf("state ends at event %d, cursor %+v, want %d", st.LastEventID, cur, len(all))
	}
	raw, err := os.ReadFile(filepath.Join(s.Dir(), logFile))
	if err != nil {
		t.Fatal(err)
	}
	if st.LastOffset != cur.Offset || cur.Offset != int64(len(raw)) {
		t.Fatalf("state offset %d, cursor %+v, log %d bytes", st.LastOffset, cur, len(raw))
	}
	sameState(t, st, rebuilt(t, s.Dir()))

	// Nothing new: no events, same cursor, same state.
	st2, evs2, again, err := s.StateSince(cur)
	if err != nil || len(evs2) != 0 || again != cur {
		t.Fatalf("idle read: %d events, %+v, %v", len(evs2), again, err)
	}
	sameState(t, st2, st)

	// Two events between reads come back in order, then only the next one.
	h.ok("w1", "note", "", nil, body("a"))
	h.ok("w1", "note", "", nil, body("b"))
	st3, evs3, cur3, err := s.StateSince(cur)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs3) != 2 || evs3[0].Body != "a" || evs3[1].Body != "b" {
		t.Fatalf("delta = %+v", evs3)
	}
	if st3.LastEventID != cur3.ID || cur3.ID != evs3[len(evs3)-1].ID {
		t.Fatalf("delta and snapshot disagree: state %d, cursor %+v", st3.LastEventID, cur3)
	}
	sameState(t, st3, rebuilt(t, s.Dir()))

	evs4, cur4, err := s.EventsSince(cur3)
	if err != nil || len(evs4) != 0 || cur4 != cur3 {
		t.Fatalf("store and sidebar disagree: %+v, %+v, %v", evs4, cur4, err)
	}
	h.ok("w1", "note", "", nil, body("c"))
	_, evs5, cur5, err := s.StateSince(cur3)
	if err != nil || len(evs5) != 1 || evs5[0].Body != "c" || cur5.ID != cur3.ID+1 {
		t.Fatalf("next delta = %+v, %+v, %v", evs5, cur5, err)
	}

	if _, _, _, err := s.StateSince(Cursor{Offset: cur5.Offset + 1, ID: cur5.ID}); CodeOf(err) != BoardCorrupt {
		t.Fatalf("cursor past the log: %v", err)
	}
	if _, _, _, err := s.StateSince(Cursor{Offset: cur5.Offset, ID: cur5.ID + 1}); CodeOf(err) != BoardCorrupt {
		t.Fatalf("cursor id mismatch at the log end: %v", err)
	}
}

// ApplySince must fold a committed batch into a cached state exactly the way
// the store would, so a reader can skip state.json on later reads.
func TestApplySince(t *testing.T) {
	h := newHarness(t)
	h.create("T1")
	s := h.s
	st, _, cur, err := s.StateSince(Cursor{})
	if err != nil {
		t.Fatal(err)
	}

	h.assign("T1", "w1", "base0")
	h.ok("w1", "note", "", nil, body("x"))
	events, next, err := s.EventsSince(cur)
	if err != nil || len(events) != 2 {
		t.Fatalf("delta = %d events, %v", len(events), err)
	}
	if err := ApplySince(st, events, next); err != nil {
		t.Fatal(err)
	}
	want, err := s.State()
	if err != nil {
		t.Fatal(err)
	}
	sameState(t, st, want)
	if st.LastEventID != next.ID || st.LastOffset != next.Offset {
		t.Fatalf("state boundary = %d/%d, cursor %+v", st.LastEventID, st.LastOffset, next)
	}

	// An empty delta keeps the same boundary.
	if err := ApplySince(st, nil, next); err != nil {
		t.Fatal(err)
	}
	sameState(t, st, want)

	// A cursor that does not match the applied events is rejected.
	if err := ApplySince(st, nil, Cursor{Offset: next.Offset, ID: next.ID + 1}); CodeOf(err) != BoardCorrupt {
		t.Fatalf("mismatched cursor: %v", err)
	}
}

// A crash after the append leaves state.json behind the log; StateSince must
// replay only the tail and leave the cache alone.
func TestStateSinceReplaysTailAfterCrash(t *testing.T) {
	h := newHarness(t)
	s := h.s
	snapPath := filepath.Join(s.Dir(), snapshotFile)
	before, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	s.afterAppend = func() error { return fmt.Errorf("simulated crash") }
	res, err := note(s, "n1", "x")
	if err != nil || !res.SnapshotStale {
		t.Fatalf("append = %+v, %v", res, err)
	}

	st, evs, cur, err := s.StateSince(Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	if st.LastEventID != res.EventID || cur.ID != res.EventID || len(evs) != int(res.EventID) {
		t.Fatalf("state %d, cursor %+v, %d events, want %d events", st.LastEventID, cur, len(evs), res.EventID)
	}
	sameState(t, st, rebuilt(t, s.Dir()))
	after, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("a reader rewrote the stale snapshot")
	}
}

// A torn tail is not committed; the reader ignores it and keeps its cursor at
// the committed end without repairing the log.
func TestStateSinceIgnoresTornTail(t *testing.T) {
	h := newHarness(t)
	s := h.s
	if _, err := note(s, "n1", "x"); err != nil {
		t.Fatal(err)
	}
	_, _, cur, err := s.StateSince(Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(s.Dir(), logFile)
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"v":1,"id":3,"ts":"2026`)
	f.Close()

	st, evs, next, err := s.StateSince(cur)
	if err != nil || len(evs) != 0 || next != cur {
		t.Fatalf("torn tail read: %d events, %+v, %v", len(evs), next, err)
	}
	if st.LastEventID != 2 {
		t.Fatalf("state ends at %d, want 2", st.LastEventID)
	}
	raw, _ := os.ReadFile(logPath)
	if raw[len(raw)-1] == '\n' {
		t.Fatal("a reader repaired the log")
	}
}

// Damage after the cursor is an error, and it must not move the cursor or
// make the next read skip the events that follow the repair.
func TestStateSinceCorruptionKeepsCursor(t *testing.T) {
	h := newHarness(t)
	s := h.s
	_, _, cur, err := s.StateSince(Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(s.Dir(), logFile)
	committed, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"v":1,"id":2,"ts":` + "\n")
	f.Close()

	st, evs, next, err := s.StateSince(cur)
	if CodeOf(err) != BoardCorrupt || st != nil || evs != nil || next != cur {
		t.Fatalf("damaged tail: %+v, %+v, %+v, %v", st, evs, next, err)
	}
	if err := os.WriteFile(logPath, committed, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := note(s, "n1", "x"); err != nil {
		t.Fatal(err)
	}
	st, evs, next, err = s.StateSince(cur)
	if err != nil || len(evs) != 1 || evs[0].Body != "x" || next.ID != st.LastEventID {
		t.Fatalf("read after repair: %+v, %+v, %+v, %v", st, evs, next, err)
	}
}

// Without state.json the reader replays the whole committed log once.
func TestStateSinceWithoutSnapshot(t *testing.T) {
	h := newHarness(t)
	h.create("T1")
	h.assign("T1", "w1", "base0")
	if err := os.Remove(filepath.Join(h.s.Dir(), snapshotFile)); err != nil {
		t.Fatal(err)
	}
	all := readEvents(t, h.s.Dir())
	st, evs, cur, err := h.s.StateSince(Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != len(all) || cur.ID != int64(len(all)) || st.LastEventID != cur.ID {
		t.Fatalf("replay read: %d events, state %d, cursor %+v", len(evs), st.LastEventID, cur)
	}
	sameState(t, st, rebuilt(t, h.s.Dir()))
}

// A cursor past the end of a truncated log is an error, not an empty delta,
// and the same cursor works again once the log is restored.
func TestEventsSinceRejectsCursorPastLogEnd(t *testing.T) {
	s := initStore(t)
	if _, err := note(s, "n1", "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := note(s, "n2", "y"); err != nil {
		t.Fatal(err)
	}
	_, c, err := s.EventsSince(Cursor{})
	if err != nil || c.ID != 3 {
		t.Fatalf("first read: %+v, %v", c, err)
	}
	logPath := filepath.Join(s.Dir(), logFile)
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	truncated := append(bytes.Join(lines[:2], []byte("\n")), '\n')
	if err := os.WriteFile(logPath, truncated, 0o600); err != nil {
		t.Fatal(err)
	}

	evs, next, err := s.EventsSince(c)
	if CodeOf(err) != BoardCorrupt || next != c || evs != nil {
		t.Fatalf("cursor past log end: %+v, %+v, %v", evs, next, err)
	}

	if err := os.WriteFile(logPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := note(s, "n3", "z"); err != nil {
		t.Fatal(err)
	}
	evs, next, err = s.EventsSince(c)
	if err != nil || len(evs) != 1 || evs[0].Body != "z" || next.ID != 4 {
		t.Fatalf("read after restore: %+v, %+v, %v", evs, next, err)
	}
}
