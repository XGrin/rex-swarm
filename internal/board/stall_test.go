package board

import (
	"encoding/json"
	"testing"
)

func TestApplyStall(t *testing.T) {
	s, err := Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	appendEv := func(from, typ, task, reqID string, data any) error {
		raw, _ := json.Marshal(data)
		_, err := s.Append(Request{RequestID: reqID, From: from, Type: typ, Task: task, Data: raw})
		return err
	}
	if err := appendEv(ActorCoordinator, "init", "", "r1", map[string]any{
		"swarm_id": "s1", "repo": "/repo", "goal": "g", "target_branch": "main", "base_commit": "b0", "test_command": "go test",
		"limits": Limits{MaxRework: 3, MaxHandoffs: 2, MaxRestarts: 2},
	}); err != nil {
		t.Fatal(err)
	}
	if err := appendEv(ActorCore, "member_register", "", "r2", map[string]any{
		"member": "w1", "role": RoleWorker, "agent": "droid", "block_id": "b:w1", "pid": 100,
	}); err != nil {
		t.Fatal(err)
	}
	if err := appendEv(ActorCoordinator, "task_create", "T1", "r3", map[string]any{
		"spec": map[string]any{"scope": "a.go", "forbidden": "none", "depends_on": []string{}, "done_definition": "ok", "delivery": "ev"},
	}); err != nil {
		t.Fatal(err)
	}

	// Only monitor may send stall.
	if err := appendEv("w1", "stall", "", "r4", map[string]any{"target": "w1", "reason": "quiet"}); CodeOf(err) != Unauthorized {
		t.Fatalf("worker stall err = %v, want Unauthorized", err)
	}
	// Unknown target is rejected.
	if err := appendEv(ActorMonitor, "stall", "", "r5", map[string]any{"target": "nobody", "reason": "quiet"}); CodeOf(err) != InvalidArgument {
		t.Fatalf("unknown target err = %v, want InvalidArgument", err)
	}
	// Valid stall targeting w1 and coordinator succeed without altering task state.
	if err := appendEv(ActorMonitor, "stall", "", "r6", map[string]any{"target": "w1", "reason": "quiet", "key": "k1"}); err != nil {
		t.Fatalf("valid stall w1: %v", err)
	}
	if err := appendEv(ActorMonitor, "stall", "", "r7", map[string]any{"target": ActorCoordinator, "reason": "all_waiting_user", "key": "k2"}); err != nil {
		t.Fatalf("valid stall coordinator: %v", err)
	}
	st, err := s.State()
	if err != nil {
		t.Fatal(err)
	}
	if st.Tasks["T1"].State != Ready {
		t.Fatalf("task state changed to %s, want %s", st.Tasks["T1"].State, Ready)
	}
}
