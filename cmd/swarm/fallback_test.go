package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// TestMonitorFallbackHandoff exercises the whole transfer path: a measured
// quota pattern is recognized, the member is stopped, a T3 checkpoint is saved
// through the handoff command, and the authorized agent is started in the same
// worktree. A second Monitor pass must not transfer again.
func TestMonitorFallbackHandoff(t *testing.T) {
	terms := useFakeTerminals(t)
	repo := newRepo(t)
	dir := filepath.Join(repo, ".swarm", "s1")
	tmp := t.TempDir()
	adapters := filepath.Join(tmp, "adapters")
	write(t, adapters, "droid/adapter.yaml", `harness: droid
launch:
  command: [droid-stub]
  keep_open: true
rate_limit:
  patterns: ['\b429\b']
  auth_patterns: ['invalid api key']
`)
	write(t, adapters, "codex/adapter.yaml", `harness: codex
launch:
  command: [codex-stub]
  keep_open: true
rate_limit:
  patterns: ['codex rate limit exceeded']
`)
	registryFile := write(t, tmp, "registry.yaml", `schema_version: 1
agents:
  - id: droid-a
    harness: droid
  - id: codex-b
    harness: codex
worker:
  candidates: [droid-a, codex-b]
  max_concurrent: 4
`)

	base := env{"SWARM_DIR": dir, "SWARM_ADAPTERS": adapters, "PATH": "/usr/bin"}
	as := func(member string) env {
		e := env{"SWARM_MEMBER": member}
		for k, v := range base {
			e[k] = v
		}
		return e
	}
	coord, mon := as("coordinator"), as("monitor")
	ok := func(e env, args ...string) string {
		t.Helper()
		code, out, eout := swarm(t, e, args...)
		if code != 0 {
			t.Fatalf("swarm %v: exit %d: %s", args, code, eout)
		}
		return out
	}
	ok(coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo,
		"--test", "true", "--registry", registryFile)
	spec := write(t, tmp, "spec.json",
		`{"scope":"src","forbidden":"none","depends_on":[],"done_definition":"d","delivery":"evidence"}`)
	ok(coord, "task", "create", "--task", "T1", "--spec", spec)
	ok(coord, "assign", "--task", "T1", "--worker", "w1", "--agent", "droid-a", "--fallback", "codex-b", "--base", "HEAD")
	ok(coord, "member", "start", "--member", "w1", "--role", "worker")
	if got := len(terms.Launched); got != 1 {
		t.Fatalf("launches after member start = %d", got)
	}
	terms.SetCapture("block:worker@1", "request failed\nHTTP 429 Too Many Requests")

	ok(mon, "monitor", "--once")

	var handoffs []map[string]any
	for _, ev := range boardEvents(t, coord) {
		if ev["type"] == "handoff" {
			handoffs = append(handoffs, ev)
		}
	}
	if len(handoffs) != 1 {
		t.Fatalf("handoff events = %d, want 1", len(handoffs))
	}
	data, _ := handoffs[0]["data"].(map[string]any)
	if data["worker"] != "w1" || data["agent"] != "codex-b" {
		t.Fatalf("handoff data = %v", data)
	}
	cp, hasCP := data["checkpoint"].(map[string]any)
	if !hasCP || cp["path"] == "" {
		t.Fatalf("handoff carries no checkpoint: %v", data)
	}
	if !exists(cp["path"].(string)) {
		t.Fatalf("checkpoint directory %q was not written", cp["path"])
	}
	if !exists(filepath.Join(cp["path"].(string), "head")) {
		t.Fatalf("checkpoint has no head file")
	}

	// The old window was closed and the replacement started in the same
	// member, now registered under the fallback agent.
	if len(terms.Stopped) != 1 || terms.Stopped[0].Name != "worker@1" {
		t.Fatalf("stopped windows = %+v", terms.Stopped)
	}
	if len(terms.Launched) != 2 || terms.Launched[1].Name != "worker@1" {
		t.Fatalf("launches = %+v", terms.Launched)
	}
	status := ok(coord, "--json", "status")
	var st struct {
		Tasks map[string]struct {
			State    string `json:"state"`
			Attempts []struct {
				Agent string `json:"agent"`
			} `json:"attempts"`
		} `json:"tasks"`
		Members map[string]struct {
			Agent      string `json:"agent"`
			Generation int    `json:"generation"`
			Stopped    bool   `json:"stopped"`
		} `json:"members"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(status)), &st); err != nil {
		t.Fatalf("status JSON: %v\n%s", err, status)
	}
	task := st.Tasks["T1"]
	if task.State != "assigned" || len(task.Attempts) != 2 || task.Attempts[1].Agent != "codex-b" {
		t.Fatalf("task after fallback = %+v", task)
	}
	mem := st.Members["w1"]
	if mem.Agent != "codex-b" || mem.Generation != 2 || mem.Stopped {
		t.Fatalf("member after fallback = %+v", mem)
	}

	// A later pass sees the task already on the fallback agent and does not
	// transfer a second time.
	ok(mon, "monitor", "--once")
	if n := len(boardEventsOfType(t, coord, "handoff")); n != 1 {
		t.Fatalf("handoff repeated: %d events", n)
	}
	if len(terms.Launched) != 2 {
		t.Fatalf("launches after second pass = %d", len(terms.Launched))
	}
}

// TestMonitorFallbackAuthDoesNotSwitchModel checks that a measured
// authentication pattern only notifies the coordinator.
func TestMonitorFallbackAuthDoesNotSwitchModel(t *testing.T) {
	terms := useFakeTerminals(t)
	repo := newRepo(t)
	dir := filepath.Join(repo, ".swarm", "s1")
	tmp := t.TempDir()
	adapters := filepath.Join(tmp, "adapters")
	write(t, adapters, "droid/adapter.yaml", `harness: droid
launch:
  command: [droid-stub]
  keep_open: true
rate_limit:
  patterns: ['\b429\b']
  auth_patterns: ['invalid api key']
`)
	write(t, adapters, "codex/adapter.yaml", `harness: codex
launch:
  command: [codex-stub]
  keep_open: true
`)
	registryFile := write(t, tmp, "registry.yaml", `schema_version: 1
agents:
  - id: droid-a
    harness: droid
  - id: codex-b
    harness: codex
worker:
  candidates: [droid-a, codex-b]
`)
	base := env{"SWARM_DIR": dir, "SWARM_ADAPTERS": adapters, "PATH": "/usr/bin"}
	as := func(member string) env {
		e := env{"SWARM_MEMBER": member}
		for k, v := range base {
			e[k] = v
		}
		return e
	}
	coord, mon := as("coordinator"), as("monitor")
	ok := func(e env, args ...string) string {
		t.Helper()
		code, out, eout := swarm(t, e, args...)
		if code != 0 {
			t.Fatalf("swarm %v: exit %d: %s", args, code, eout)
		}
		return out
	}
	ok(coord, "init", "--goal", "g", "--base", "HEAD", "--target", "main", "--repo", repo,
		"--test", "true", "--registry", registryFile)
	ok(coord, "member", "start", "--member", "coordinator", "--role", "coordinator", "--agent", "droid-a")
	spec := write(t, tmp, "spec.json",
		`{"scope":"src","forbidden":"none","depends_on":[],"done_definition":"d","delivery":"evidence"}`)
	ok(coord, "task", "create", "--task", "T1", "--spec", spec)
	ok(coord, "assign", "--task", "T1", "--worker", "w1", "--agent", "droid-a", "--fallback", "codex-b", "--base", "HEAD")
	ok(coord, "member", "start", "--member", "w1", "--role", "worker")
	terms.SetCapture("block:worker@1", "HTTP 401 unauthorized: invalid api key")

	ok(mon, "monitor", "--once")
	if n := len(boardEventsOfType(t, coord, "handoff")); n != 0 {
		t.Fatalf("authentication output caused %d handoffs", n)
	}
	if n := len(boardEventsOfType(t, coord, "note")); n != 1 {
		t.Fatalf("auth notes = %d, want 1", n)
	}
	if len(terms.Stopped) != 0 {
		t.Fatalf("authentication output closed a window: %+v", terms.Stopped)
	}
	var status struct {
		Members map[string]struct {
			RuntimeState string `json:"runtime_state"`
		} `json:"members"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(ok(coord, "--json", "status"))), &status); err != nil {
		t.Fatal(err)
	}
	if got := status.Members["w1"].RuntimeState; got == "rate_limited" {
		t.Fatalf("authentication output was recorded as %q", got)
	}
}

func boardEvents(t *testing.T, e env) []map[string]any {
	t.Helper()
	code, stdout, eout := swarm(t, e, "board", "--task", "T1")
	if code != 0 {
		t.Fatalf("board: exit %d: %s", code, eout)
	}
	var events []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		if line == "" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("event %q: %v", line, err)
		}
		events = append(events, ev)
	}
	return events
}

func boardEventsOfType(t *testing.T, e env, typ string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ev := range boardEvents(t, e) {
		if ev["type"] == typ {
			out = append(out, ev)
		}
	}
	return out
}
