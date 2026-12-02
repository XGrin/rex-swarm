package acceptance

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// TestA02_ConcurrentPostsAndEvidence covers A02: concurrent posts and
// evidence from separate processes commit without duplicate ids or lost
// messages, and replaying the log alone rebuilds the same state.
func TestA02_ConcurrentPostsAndEvidence(t *testing.T) {
	e := newSwarm(t)
	coord := e.cli("coordinator")
	e.createTask("T1")
	e.createTask("T2")
	coord.must("assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	coord.must("assign", "--task", "T2", "--worker", "w2", "--agent", "droid", "--base", "HEAD")
	coord.must("member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")
	coord.must("member", "start", "--member", "w2", "--role", "worker", "--agent", "droid")
	e.cli("w1").must("task", "start", "--task", "T1")
	e.cli("w2").must("task", "start", "--task", "T2")
	e.commitWork("w1", "src/one.go", "package src\n\nfunc One() {}\n", "T1")
	e.commitWork("w2", "src/two.go", "package src\n\nfunc Two() {}\n", "T2")

	type result struct {
		code int
		out  string
	}
	const posts = 8
	var wg sync.WaitGroup
	results := make([]result, posts+4)
	sharedPath := writeFile(t, e.tmp, "shared-post.txt", "shared body")
	postPaths := make([]string, posts)
	for i := 0; i < posts; i++ {
		postPaths[i] = writeFile(t, e.tmp, fmt.Sprintf("post-%d.txt", i), fmt.Sprintf("post body %d", i))
	}
	e.evidenceFile()

	// Concurrent plain posts from separate processes.
	for i := 0; i < posts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, out, _ := e.cli("w1").run("--json", "--request-id", fmt.Sprintf("post-%d", i), "post", "--body-file", postPaths[i])
			results[i] = result{code, out}
		}(i)
	}
	// The same request id from two processes must commit exactly once.
	for j := 0; j < 2; j++ {
		wg.Add(1)
		go func(j int) {
			defer wg.Done()
			code, out, _ := e.cli("w1").run("--json", "--request-id", "shared-post", "post", "--body-file", sharedPath)
			results[posts+j] = result{code, out}
		}(j)
	}
	// Evidence for two different tasks at the same time.
	for j, worker := range []string{"w1", "w2"} {
		wg.Add(1)
		go func(j int, worker string) {
			defer wg.Done()
			task := []string{"T1", "T2"}[j]
			code, out, _ := e.cli(worker).run("--json", "evidence", "--task", task, "--commit", "HEAD", "--file", e.evidenceFile())
			results[posts+2+j] = result{code, out}
		}(j, worker)
	}
	wg.Wait()

	for i, r := range results {
		if r.code != 0 {
			t.Fatalf("concurrent request %d: exit %d: %s", i, r.code, r.out)
		}
	}
	duplicates := 0
	for j := 0; j < 2; j++ {
		if strings.Contains(results[posts+j].out, `"duplicate": true`) {
			duplicates++
		}
	}
	if duplicates < 1 {
		t.Fatalf("the repeated request id was not reported as a duplicate: %s%s", results[posts].out, results[posts+1].out)
	}

	evs, err := boardStore(t, e.dir).Events(0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int64]bool{}
	requests := map[string]bool{}
	notes := map[string]int{}
	for i, ev := range evs {
		if ev.ID != int64(i+1) {
			t.Fatalf("event %d has id %d: ids are not contiguous", i+1, ev.ID)
		}
		if seen[ev.ID] {
			t.Fatalf("event id %d committed twice", ev.ID)
		}
		seen[ev.ID] = true
		if requests[ev.RequestID] {
			t.Fatalf("request %s committed twice", ev.RequestID)
		}
		requests[ev.RequestID] = true
		if ev.Type == "note" {
			notes[ev.Body]++
		}
	}
	for i := 0; i < posts; i++ {
		if notes[fmt.Sprintf("post body %d", i)] != 1 {
			t.Fatalf("post %d was lost or duplicated: %v", i, notes)
		}
	}
	if notes["shared body"] != 1 {
		t.Fatalf("shared post committed %d times", notes["shared body"])
	}
	if got := len(eventsOfType(t, e.dir, "evidence")); got != 2 {
		t.Fatalf("committed %d evidence events, want 2", got)
	}

	// Replay the log alone into a fresh directory and compare the state.
	original := e.state()
	replayDir := t.TempDir()
	raw, err := os.ReadFile(filepath.Join(e.dir, "board.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replayDir, "board.jsonl"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	replayed, err := boardStore(t, replayDir).State()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, replayed) {
		orig, _ := json.Marshal(original)
		got, _ := json.Marshal(replayed)
		t.Fatalf("replayed state differs\noriginal: %s\nreplayed: %s", orig, got)
	}
}
