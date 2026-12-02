package main

import (
	"bytes"
	"flag"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"rex-swarm/internal/board"
)

func TestFeedRendersStallEvent(t *testing.T) {
	useFakeTerminals(t)
	repo := newRepo(t)
	dir := filepath.Join(repo, ".swarm", "s1")
	tmp := t.TempDir()
	coord := env{"SWARM_DIR": dir, "SWARM_MEMBER": "coordinator", "SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"), "PATH": "/usr/bin"}
	mustOK := func(e env, args ...string) {
		t.Helper()
		if code, _, eout := swarm(t, e, args...); code != 0 {
			t.Fatalf("swarm %v: exit %d: %s", args, code, eout)
		}
	}
	mustOK(coord, "init", "--goal", "stall feed", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "go test ./...")
	spec := write(t, tmp, "spec.json", `{"scope":"src","forbidden":"none","depends_on":[],"done_definition":"tests pass","delivery":"evidence"}`)
	mustOK(coord, "task", "create", "--task", "T1", "--spec", spec)
	mustOK(coord, "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	mustOK(coord, "member", "start", "--member", "w1", "--role", "worker", "--agent", "droid")

	store, err := board.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	f := newFeed(&out, store, time.UTC)
	if err := f.start(); err != nil {
		t.Fatal(err)
	}
	out.Reset()

	if _, err := store.Append(board.Request{
		RequestID: "stall-feed-1",
		From:      board.ActorMonitor,
		Type:      "stall",
		Data:      []byte(`{"target":"w1","reason":"quiet"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.flush(); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "stall") || !strings.Contains(got, "Stall notice for w1: quiet") {
		t.Fatalf("feed did not render stall event:\n%s", got)
	}
}

func TestMonitorStartForwardsTieredFlags(t *testing.T) {
	terms := useFakeTerminals(t)
	repo := newRepo(t)
	dir := filepath.Join(repo, ".swarm", "s1")
	coord := env{"SWARM_DIR": dir, "SWARM_MEMBER": "coordinator", "SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"), "PATH": "/usr/bin"}
	if code, _, eout := swarm(t, coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "go test ./..."); code != 0 {
		t.Fatalf("init: %s", eout)
	}
	if code, _, eout := swarm(t, coord, "monitor", "start", "--rex-interval", "7s", "--health-interval", "45s", "--stall-after", "90s"); code != 0 {
		t.Fatalf("monitor start: %s", eout)
	}
	cmd := terms.Launched[0].Command
	for _, want := range []string{"--rex-interval", "7s", "--health-interval", "45s", "--stall-after", "1m30s"} {
		if !slices.Contains(cmd, want) {
			t.Fatalf("monitor start command missing %q: %v", want, cmd)
		}
	}
}

func TestMonitorDefaultsFromRegistrySnapshotAndFlagOverride(t *testing.T) {
	terms := useFakeTerminals(t)
	repo := newRepo(t)
	dir := filepath.Join(repo, ".swarm", "s1")
	tmp := t.TempDir()
	regFile := write(t, tmp, "registry.yaml", `schema_version: 1
agents:
  - id: droid-w
    harness: droid
monitor:
  board_interval_sec: 3
  rex_interval_sec: 9
  health_interval_sec: 45
  stall_after_sec: 120
  delivery_ack_timeout_sec: 75
`)
	coord := env{"SWARM_DIR": dir, "SWARM_MEMBER": "coordinator", "SWARM_ADAPTERS": filepath.Join("..", "..", "adapters"), "PATH": "/usr/bin"}
	if code, _, eout := swarm(t, coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo, "--test", "go test ./...", "--registry", regFile); code != 0 {
		t.Fatalf("init: %s", eout)
	}
	if code, _, eout := swarm(t, coord, "monitor", "start"); code != 0 {
		t.Fatalf("monitor start: %s", eout)
	}
	if got := terms.Launched[0].Command; !slices.Contains(got, "3s") || !slices.Contains(got, "1m15s") {
		t.Fatalf("monitor start did not apply board/ack defaults: %v", got)
	}
	// Verify applyMonitorDefaults loads rex/health/stall from snapshot and allows flag override.
	c := &cli{dir: dir, getenv: func(k string) string { return coord[k] }}
	fs1 := flag.NewFlagSet("monitor", flag.ContinueOnError)
	b1 := fs1.Duration("interval", 2*time.Second, "")
	r1 := fs1.Duration("rex-interval", 5*time.Second, "")
	h1 := fs1.Duration("health-interval", 30*time.Second, "")
	s1 := fs1.Duration("stall-after", 60*time.Second, "")
	a1 := fs1.Duration("ack-timeout", 60*time.Second, "")
	if err := applyMonitorDefaults(c, fs1, b1, r1, h1, s1, a1); err != nil {
		t.Fatal(err)
	}
	if *b1 != 3*time.Second || *r1 != 9*time.Second || *h1 != 45*time.Second || *s1 != 120*time.Second || *a1 != 75*time.Second {
		t.Fatalf("snapshot defaults mismatch: %v %v %v %v %v", *b1, *r1, *h1, *s1, *a1)
	}
	fs2 := flag.NewFlagSet("monitor", flag.ContinueOnError)
	b2 := fs2.Duration("interval", 2*time.Second, "")
	r2 := fs2.Duration("rex-interval", 5*time.Second, "")
	h2 := fs2.Duration("health-interval", 30*time.Second, "")
	s2 := fs2.Duration("stall-after", 60*time.Second, "")
	a2 := fs2.Duration("ack-timeout", 60*time.Second, "")
	if err := fs2.Parse([]string{"--rex-interval", "11s", "--health-interval", "50s", "--stall-after", "150s"}); err != nil {
		t.Fatal(err)
	}
	if err := applyMonitorDefaults(c, fs2, b2, r2, h2, s2, a2); err != nil {
		t.Fatal(err)
	}
	if *r2 != 11*time.Second || *h2 != 50*time.Second || *s2 != 150*time.Second {
		t.Fatalf("flag override failed: %v %v %v", *r2, *h2, *s2)
	}
}
