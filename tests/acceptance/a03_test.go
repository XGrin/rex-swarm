package acceptance

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rex-swarm/internal/board"
)

func boardBytes(t *testing.T, dir string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "board.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func writeBoardBytes(t *testing.T, dir string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "board.jsonl"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func snapshotOf(t *testing.T, dir string) *board.State {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	st := board.NewState()
	if err := json.Unmarshal(raw, st); err != nil {
		t.Fatal(err)
	}
	return st
}

func tornTailBackups(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "torn-tail-") {
			out = append(out, entry.Name())
		}
	}
	return out
}

func lastEventID(t *testing.T, dir string) int64 {
	t.Helper()
	st, err := boardStore(t, dir).State()
	if err != nil {
		t.Fatal(err)
	}
	return st.LastEventID
}

// TestA03_InterruptedWritesRecoverWithoutDuplicates covers A03. It injects a
// missing snapshot, an incomplete tail line and a committed line whose snapshot
// write never happened, then checks that recovery is decidable and a retried
// request is not committed twice. A hole in the middle stops all writes.
func TestA03_InterruptedWritesRecoverWithoutDuplicates(t *testing.T) {
	e := newSwarm(t)
	e.createTask("T1")

	// An append that never happened leaves the log byte for byte unchanged.
	before := boardBytes(t, e.dir)
	e.cli("w1").wantExit(2, "post", "--body-file", filepath.Join(e.tmp, "missing.txt"))
	if got := boardBytes(t, e.dir); string(got) != string(before) {
		t.Fatalf("a failed append changed the log: %q", got)
	}

	// Crash before an append: the snapshot is gone but the log is intact.
	if err := os.Remove(filepath.Join(e.dir, "state.json")); err != nil {
		t.Fatal(err)
	}
	var st board.State
	e.cli("coordinator").jsonOut(&st, "status")
	if st.LastEventID != 2 || len(st.Tasks) != 1 {
		t.Fatalf("state after a missing snapshot: last=%d tasks=%d", st.LastEventID, len(st.Tasks))
	}
	// The next accepted write rebuilds the snapshot from the log.
	warm := writeFile(t, e.tmp, "warm.txt", "warm body")
	e.cli("w1").must("post", "--body-file", warm)
	if got := snapshotOf(t, e.dir); got.LastEventID != 3 {
		t.Fatalf("snapshot was not rebuilt by the next write: last=%d", got.LastEventID)
	}

	// An interrupted append leaves an unterminated tail line.
	good := boardBytes(t, e.dir)
	if err := os.WriteFile(filepath.Join(e.dir, "board.jsonl"), append(append([]byte{}, good...), []byte(`{"v":1,"id":`)...), 0o600); err != nil {
		t.Fatal(err)
	}
	var recovered board.State
	e.cli("coordinator").jsonOut(&recovered, "status")
	if recovered.LastEventID != 3 {
		t.Fatalf("torn tail changed the state: last=%d", recovered.LastEventID)
	}
	// Readers ignore the tail without touching it; only a write repairs it.
	if got := boardBytes(t, e.dir); string(got) == string(good) {
		t.Fatal("a reader truncated the torn tail")
	}
	keep := writeFile(t, e.tmp, "keep.txt", "kept body")
	kept := e.cli("w1").submit("--request-id", "keep-1", "post", "--body-file", keep)
	if kept.EventID != 4 {
		t.Fatalf("append after a torn tail got event %d, want 4", kept.EventID)
	}
	got := string(boardBytes(t, e.dir))
	if !strings.HasSuffix(got, "\n") || strings.Count(got, "\n") != 4 {
		t.Fatalf("the torn tail was not repaired before the append: %q", got)
	}
	if backups := tornTailBackups(t, e.dir); len(backups) != 1 {
		t.Fatalf("torn tail backups %v", backups)
	} else if tail := readFile(t, filepath.Join(e.dir, "artifacts", backups[0])); tail != `{"v":1,"id":` {
		t.Fatalf("backed up tail %q", tail)
	}
	dup := e.cli("w1").submit("--request-id", "keep-1", "post", "--body-file", keep)
	if !dup.Duplicate || dup.EventID != 4 {
		t.Fatalf("retry after torn tail: %+v", dup)
	}
	if got := countEvents(t, e.dir, "note"); got != 2 {
		t.Fatalf("retry stored %d notes, want 2", got)
	}

	// A crash after fsync but before the snapshot leaves a full line in the
	// log and an older state.json. Replay must pick it up, and resubmitting the
	// same content must be recognized as the committed event.
	last := lastEventID(t, e.dir)
	ev := board.Event{
		V: board.EventVersion, ID: last + 1, TS: time.Now().Format(time.RFC3339),
		RequestID: "crash-1", From: "w1", Type: "note", Body: "crash note",
	}
	line, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	raw := append(boardBytes(t, e.dir), append(line, '\n')...)
	writeBoardBytes(t, e.dir, raw)
	var replayed board.State
	e.cli("coordinator").jsonOut(&replayed, "status")
	if replayed.LastEventID != ev.ID {
		t.Fatalf("replay missed the committed line: last=%d want %d", replayed.LastEventID, ev.ID)
	}
	crashBody := writeFile(t, e.tmp, "crash.txt", "crash note")
	dup = e.cli("w1").submit("--request-id", "crash-1", "post", "--body-file", crashBody)
	if !dup.Duplicate || dup.EventID != ev.ID {
		t.Fatalf("resubmitted committed event: %+v", dup)
	}
	if got := snapshotOf(t, e.dir); got.LastEventID != ev.ID {
		t.Fatalf("snapshot after the duplicate: last=%d want %d", got.LastEventID, ev.ID)
	}
	if got := len(eventsOfType(t, e.dir, "note")); got != 3 {
		t.Fatalf("notes after replay retry: %d", got)
	}

	// Damage in the middle of the log is not repairable automatically.
	broken := newSwarm(t)
	broken.createTask("T1")
	lines := strings.Split(strings.TrimSuffix(string(boardBytes(t, broken.dir)), "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("log has %d lines", len(lines))
	}
	lines[1] = `{"v":1,"id":2,"from":"coordinator"}garbage`
	damaged := strings.Join(lines, "\n") + "\n"
	writeBoardBytes(t, broken.dir, []byte(damaged))
	broken.cli("coordinator").wantExit(8, "status")
	sizeBefore := len(boardBytes(t, broken.dir))
	body := writeFile(t, broken.tmp, "after-corrupt.txt", "must not be written")
	broken.cli("coordinator").wantExit(8, "post", "--body-file", body)
	if after := len(boardBytes(t, broken.dir)); after != sizeBefore {
		t.Fatalf("a write went through a corrupt board: %d -> %d bytes", sizeBefore, after)
	}
	if got := boardBytes(t, broken.dir); string(got) != damaged {
		t.Fatal("a corrupt board in the middle was modified automatically")
	}
}
