//go:build !windows

package rex

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"rex-swarm/internal/runtime"
)

func TestMarkedLaunchDisablesLogin(t *testing.T) {
	r, _ := stub(t, `case "$*" in
*'"login":false'*)
  case "$*" in
  "api call session.create "*) echo '{"session_id":"S1","initial_windows":[{"block_ids":["b1"]}]}';;
  "api call -s S1 session.new_window "*) echo '{"block_ids":["b1"]}';;
  *) exit 1;;
  esac;;
*) echo "direct launch must disable login" >&2; exit 1;;
esac`)
	spec := runtime.LaunchSpec{Session: "swarm-s1", Name: "worker@1", Dir: t.TempDir(), Marker: "marker"}
	for _, session := range []string{"", "S1"} {
		got, err := r.openMarkedLaunch(context.Background(), session, spec)
		if err != nil || got.Session != "S1" || got.Block != "b1" {
			t.Fatalf("marked launch in %q = %+v, %v", session, got, err)
		}
	}
}

func TestMarkedLaunchRejectsWrapperPIDs(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, processes string
		wantPID         int
	}{
		{"login owns idle status", `{"child":{"pid":11,"name":"login"},"foreground":{"pid":11,"name":"login"}}`, 0},
		{"env owns idle status", fmt.Sprintf(`{"child":{"pid":11,"name":"env"},"foreground":{"pid":11,"name":"env","cwd":%q}}`, dir), 0},
		{"harness under login", fmt.Sprintf(`{"child":{"pid":11,"name":"login"},"foreground":{"pid":12,"name":"droid","cwd":%q},"ancestors":[{"pid":11,"name":"login"}]}`, dir), 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := stub(t, fmt.Sprintf(`case "$*" in
"block call -s S1 -b b1 -- process") echo '%s';;
"block call -s S1 -b b1 -- program_status") echo '{"records":[{"state":"idle","owner":{"pid":11}}]}';;
esac`, tc.processes))
			pid, err := r.launchPID(context.Background(), "S1", "b1", dir)
			if pid != tc.wantPID || (err != nil) != (tc.wantPID == 0) {
				t.Fatalf("launch pid = %d, %v; want %d", pid, err, tc.wantPID)
			}
		})
	}
}

func TestMarkedLaunchRejectsAmbiguousPaneAndUnprovedDirectory(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	spec := runtime.LaunchSpec{Session: "swarm-s1", Name: "worker@1", Dir: dir, Marker: "marker"}
	window := `{"label":"worker@1","layers":[{"blocks":[{"block_id":"b1","label":"marker"}]}]}`
	for _, tc := range []struct {
		name, view, problem string
	}{
		{"duplicate window", window + `,{"label":"worker@1"}`, "does not uniquely match"},
		{"moved marker", strings.Replace(window, "worker@1", "other", 1), "conflicting locations"},
		{"unproved worktree", window, "expected worktree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := stub(t, fmt.Sprintf(`case "$*" in
"ls --json") echo '{"sessions":[{"session_id":"S1","label":"swarm-s1"}]}';;
"api call -s S1 session.view") echo '{"session_id":"S1","windows":[%s]}';;
"block call -s S1 -b b1 -- process") echo '{"child":{"pid":11},"foreground":{"pid":11,"cwd":%q},"last_exit":null}';;
"block call -s S1 -b b1 -- program_status") echo '{"records":[]}';;
esac`, tc.view, other))
			if _, found, err := r.Find(context.Background(), spec); found || err == nil || !strings.Contains(err.Error(), tc.problem) {
				t.Fatalf("marked find = %v, %v; want %s", found, err, tc.problem)
			}
		})
	}
}

func TestFindRegisteredMemberWithSidebarFocused(t *testing.T) {
	r, _ := stub(t, `case "$*" in
"ls --json") echo '{"sessions":[{"session_id":"S1","label":"swarm-s1"}]}';;
"api call -s S1 session.view") echo '{"session_id":"S1","windows":[{"label":"worker@1","focused_block_id":"sidebar","layers":[{"blocks":[{"block_id":"b1"},{"block_id":"sidebar"}]}]}]}';;
"block call -s S1 -b b1 -- process") echo '{"foreground":{"pid":11}}';;
esac`)
	got, found, err := r.Find(context.Background(), runtime.LaunchSpec{Session: "swarm-s1", Name: "worker@1", RegisteredBlock: "b1"})
	if err != nil || !found || got.Block != "b1" || got.PID != 11 {
		t.Fatalf("find registered pane = %+v, %v, %v", got, found, err)
	}
}

func TestMarkedLaunchCannotBeCancelledAfterMovingSessions(t *testing.T) {
	r, _ := stub(t, `case "$*" in
"ls --json") echo '{"sessions":[{"session_id":"S1","label":"swarm-s1"},{"session_id":"S2","label":"elsewhere"}]}';;
"api call -s S1 session.view") echo '{"session_id":"S1","windows":[]}';;
"api call -s S2 session.view") echo '{"session_id":"S2","windows":[{"layers":[{"blocks":[{"block_id":"b1","label":"marker"}]}]}]}';;
esac`)
	_, found, err := r.Find(context.Background(), runtime.LaunchSpec{Session: "swarm-s1", Name: "worker@1", Marker: "marker", CheckMoved: true})
	if found || err == nil || !strings.Contains(err.Error(), "pane still exists") {
		t.Fatalf("moved launch = %v, %v", found, err)
	}
}
