package board

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

type harness struct {
	t *testing.T
	s *Store
	n int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	s, err := Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return time.Date(2026, 11, 27, 12, 0, 0, 0, time.FixedZone("CST", 8*3600)) }
	h := &harness{t: t, s: s}
	h.ok(ActorCoordinator, "init", "", map[string]any{
		"swarm_id": "s1", "repo": "/repo", "goal": "g", "test_command": "go test ./...", "target_branch": "main", "base_commit": "base0",
		"limits": Limits{MaxRework: 3, MaxHandoffs: 2, MaxRestarts: 2},
	})
	return h
}

type opt func(*Request)

func body(b string) opt   { return func(r *Request) { r.Body = b } }
func refs(r ...int64) opt { return func(q *Request) { q.Refs = r } }
func reqID(id string) opt { return func(r *Request) { r.RequestID = id } }

func (h *harness) send(from, typ, task string, data any, opts ...opt) (Result, error) {
	h.n++
	req := Request{RequestID: fmt.Sprintf("r%d", h.n), From: from, Type: typ, Task: task}
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			h.t.Fatal(err)
		}
		req.Data = raw
	}
	for _, o := range opts {
		o(&req)
	}
	return h.s.Append(req)
}

func (h *harness) ok(from, typ, task string, data any, opts ...opt) int64 {
	h.t.Helper()
	res, err := h.send(from, typ, task, data, opts...)
	if err != nil {
		h.t.Fatalf("%s %s %s: %v", from, typ, task, err)
	}
	return res.EventID
}

func (h *harness) reject(code Code, from, typ, task string, data any, opts ...opt) {
	h.t.Helper()
	_, err := h.send(from, typ, task, data, opts...)
	if err == nil {
		h.t.Fatalf("%s %s %s: expected %s, got success", from, typ, task, code)
	}
	if CodeOf(err) != code {
		h.t.Fatalf("%s %s %s: expected %s, got %v", from, typ, task, code, err)
	}
}

func (h *harness) state() *State {
	h.t.Helper()
	st, err := h.s.State()
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}

func (h *harness) task(id string) *Task {
	h.t.Helper()
	t, ok := h.state().Tasks[id]
	if !ok {
		h.t.Fatalf("no task %s", id)
	}
	return t
}

func (h *harness) wantState(id, state string) *Task {
	h.t.Helper()
	t := h.task(id)
	if t.State != state {
		h.t.Fatalf("task %s: state %s (reason %q), want %s", id, t.State, t.Reason, state)
	}
	return t
}

func spec(deps ...string) map[string]any {
	if deps == nil {
		deps = []string{}
	}
	return map[string]any{"spec": map[string]any{
		"scope": "src/x.go", "forbidden": "none", "depends_on": deps,
		"done_definition": "go test ./... passes", "delivery": "evidence",
	}}
}

func (h *harness) create(id string, deps ...string) {
	h.ok(ActorCoordinator, "task_create", id, spec(deps...))
}

func (h *harness) assign(id, worker, base string) {
	h.t.Helper()
	h.ok(ActorCoordinator, "assign", id, map[string]any{"worker": worker, "agent": "droid-a", "base_commit": base, "fallback_agents": []string{"codex-b"}})
}

func (h *harness) auth(id string) map[string]any {
	t := h.task(id)
	return map[string]any{"assignment_epoch": t.Epoch, "spec_version": t.SpecVersion}
}

func (h *harness) start(id, worker string) { h.ok(worker, "task_start", id, h.auth(id)) }

func (h *harness) evidenceData(id, base, head string) map[string]any {
	d := h.auth(id)
	d["base_commit"], d["head_commit"] = base, head
	d["tests"] = []map[string]any{{"command": "go test ./...", "exit_code": 0, "log": "logs/t.log"}}
	return d
}

func (h *harness) evidence(id, worker, head string) int64 {
	h.t.Helper()
	t := h.task(id)
	base := t.Attempts[len(t.Attempts)-1].BaseCommit
	if t.BaseStale {
		base = t.RequiredBase
	}
	return h.ok(worker, "evidence", id, h.evidenceData(id, base, head))
}

func (h *harness) review(id, verifier string) {
	h.t.Helper()
	ev := h.task(id).Evidence.ID
	h.ok(ActorCoordinator, "review_assign", id, map[string]any{"evidence_id": ev, "verifier": verifier})
	h.ok(verifier, "review_start", id, map[string]any{"evidence_id": ev})
}

func (h *harness) verdictData(id, result string) map[string]any {
	t := h.task(id)
	return map[string]any{
		"evidence_id": t.Evidence.ID, "assignment_epoch": t.Evidence.Epoch, "spec_version": t.Evidence.SpecVersion,
		"head_commit": t.Evidence.HeadCommit, "result": result, "log": "logs/v.log",
	}
}

func (h *harness) verdict(id, verifier, result string) {
	h.t.Helper()
	h.ok(verifier, "verdict", id, h.verdictData(id, result), body("empty email is accepted"))
}

// deliver runs one full attempt from start to a passing integration.
func (h *harness) deliver(id, worker, verifier, head, commit string) {
	h.t.Helper()
	h.start(id, worker)
	h.evidence(id, worker, head)
	h.review(id, verifier)
	h.verdict(id, verifier, "pass")
	h.integrate(id, commit)
}

func (h *harness) integrate(id, commit string) {
	h.t.Helper()
	h.ok(ActorCore, "integration", id, map[string]any{"integration_commit": commit, "previous_commit": h.state().Swarm.IntegrationHead, "test_exit_code": 0})
}
