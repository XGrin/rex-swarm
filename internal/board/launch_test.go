package board

import "testing"

func TestPendingLaunchGuards(t *testing.T) {
	t.Run("rework", func(t *testing.T) {
		h := reviewing(t)
		h.verdict("T1", "v1", "changes")
		launch := MemberLaunch{Member: "w1", Role: RoleWorker, Agent: "droid", Generation: 1,
			Task: "T1", Epoch: h.state().Tasks["T1"].Epoch, Worktree: t.TempDir(), Marker: "mark-w1", RegisterRequest: "reg-w1"}
		id := h.ok(ActorCore, "member_launch", "", launch)
		data := map[string]any{"worker": "w2", "agent": "droid", "base_commit": "base0"}
		h.reject(StateConflict, ActorCoordinator, "assign", "T1", data)
		h.reject(StateConflict, ActorCore, "member_launch_cancel", "", map[string]any{"member": "w1", "launch_id": id + 1})
		h.ok(ActorCoordinator, "member_launch_cancel", "", map[string]any{"member": "w1", "launch_id": id})
		h.ok(ActorCoordinator, "assign", "T1", data)
		if st := h.state(); st.MemberLaunches["w1"] != nil || !st.CancelledLaunchWorktrees[launch.Worktree] {
			t.Fatal("launch cancellation did not preserve only its worktree")
		}
	})
	t.Run("handoff target and stop", func(t *testing.T) {
		h := running(t)
		h.create("T2")
		h.assign("T2", "w2", "base0")
		h.ok(ActorCore, "member_register", "", map[string]any{"member": "w2", "role": RoleWorker, "agent": "droid", "pid": 101, "block_id": "b2"})
		h.ok(ActorCore, "member_launch", "", MemberLaunch{Member: "w2", Role: RoleWorker, Agent: "droid", Generation: 2,
			Task: "T2", Epoch: h.state().Tasks["T2"].Epoch, Worktree: t.TempDir(), Marker: "mark-w2", RegisterRequest: "reg-w2"})
		h.reject(StateConflict, ActorCoordinator, "handoff", "T1", map[string]any{"worker": "w2", "agent": "droid", "base_commit": "base0"})
		h.reject(StateConflict, ActorCoordinator, "member_stop", "", map[string]any{"member": "w2"})
		if h.state().Members["w2"].Stopped {
			t.Fatal("stop changed the member while registration was still pending")
		}
	})
	t.Run("review assign", func(t *testing.T) {
		h := running(t)
		evidence := h.evidence("T1", "w1", "head1")
		h.ok(ActorCore, "member_launch", "", MemberLaunch{Member: "v1", Role: RoleVerifier, Agent: "codex", Generation: 1,
			Worktree: t.TempDir(), Marker: "mark-v1", RegisterRequest: "reg-v1"})
		h.reject(StateConflict, ActorCoordinator, "review_assign", "T1", map[string]any{"verifier": "v1", "evidence_id": evidence})
	})
}
