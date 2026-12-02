//go:build !windows

package rex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rex-swarm/internal/runtime"
)

// stub writes a fake rex that logs its arguments and runs body.
func stub(t *testing.T, body string) (*Rex, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "args")
	bin := filepath.Join(dir, "rex")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\n" + body + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := New(bin)
	r.Timeout, r.ConfirmWithin, r.EnterDelay, r.Poll = 2*time.Second, 200*time.Millisecond, 10*time.Millisecond, 20*time.Millisecond
	return r, log
}

func TestStopClosesTheWindow(t *testing.T) {
	ctx := context.Background()
	body := `case "$*" in
"ls --json") echo '{"sessions":[{"session_id":"S1","label":"swarm-s1"}]}';;
"window ls -s S1 --json") echo '{"windows":[{"label":"w1","focused_block_id":"b1"}]}';;
esac`
	r, log := stub(t, body)
	closed, err := r.Stop(ctx, runtime.LaunchSpec{Session: "swarm-s1", Name: "w1"}, "b1")
	if err != nil || !closed {
		t.Fatalf("Stop = %v, %v", closed, err)
	}
	raw, _ := os.ReadFile(log)
	if !strings.Contains(string(raw), "\nwindow close w1 -s S1\n") || strings.Contains(string(raw), "kill S1") {
		t.Fatalf("rex calls:\n%s", raw)
	}

	// A window recreated under the same name holds another block: keep it.
	recreated, log := stub(t, `case "$*" in
"ls --json") echo '{"sessions":[{"session_id":"S1","label":"swarm-s1"}]}';;
"window ls -s S1 --json") echo '{"windows":[{"label":"w1","focused_block_id":"b2"}]}';;
esac`)
	if closed, err := recreated.Stop(ctx, runtime.LaunchSpec{Session: "swarm-s1", Name: "w1"}, "b1"); closed ||
		err == nil || !strings.Contains(err.Error(), "now holds b2, not b1") {
		t.Fatalf("Stop of a recreated window = %v, %v", closed, err)
	}
	if raw, _ := os.ReadFile(log); strings.Contains(string(raw), "window close") {
		t.Fatalf("Stop closed a recreated window: %s", raw)
	}

	// A missing session or window is not an error and closes nothing.
	gone, log := stub(t, `case "$*" in "ls --json") echo '{"sessions":[]}';; esac`)
	if closed, err := gone.Stop(ctx, runtime.LaunchSpec{Session: "swarm-s1", Name: "w1"}, "b1"); err != nil || closed {
		t.Fatalf("Stop without a session = %v, %v", closed, err)
	}
	if raw, _ := os.ReadFile(log); strings.Contains(string(raw), "window close") {
		t.Fatalf("Stop closed something without a session: %s", raw)
	}

	noWindow, log := stub(t, `case "$*" in
"ls --json") echo '{"sessions":[{"session_id":"S1","label":"swarm-s1"}]}';;
"window ls -s S1 --json") echo '{"windows":[]}';;
esac`)
	if closed, err := noWindow.Stop(ctx, runtime.LaunchSpec{Session: "swarm-s1", Name: "w1"}, "b1"); err != nil || closed {
		t.Fatalf("Stop without a window = %v, %v", closed, err)
	}
	if raw, _ := os.ReadFile(log); strings.Contains(string(raw), "window close") {
		t.Fatalf("Stop closed a window that is not listed: %s", raw)
	}

	// The window disappeared between listing and closing: report it as gone.
	raced, _ := stub(t, `case "$*" in
"ls --json") echo '{"sessions":[{"session_id":"S1","label":"swarm-s1"}]}';;
"window ls -s S1 --json") echo '{"windows":[{"label":"w1","focused_block_id":"b1"}]}';;
"window close"*) echo 'Error: window "w1" not found' >&2; exit 3;;
esac`)
	if closed, err := raced.Stop(ctx, runtime.LaunchSpec{Session: "swarm-s1", Name: "w1"}, "b1"); err != nil || closed {
		t.Fatalf("Stop after a race = %v, %v", closed, err)
	}
}

func TestStatusClassifiesErrors(t *testing.T) {
	missing := New(filepath.Join(t.TempDir(), "no-such-rex"))
	if st := missing.Status(context.Background(), "", "b"); st.State != runtime.Unknown {
		t.Fatalf("missing rex binary: %+v", st)
	}
	gone, _ := stub(t, `echo 'Error: block target "b" not found' >&2; exit 3`)
	if st := gone.Status(context.Background(), "", "b"); st.State != runtime.Exited {
		t.Fatalf("missing block: %+v", st)
	}
	noisy, _ := stub(t, `echo 'warning: slow' >&2
case "$*" in *program_status) echo '{"records":[{"id":"","state":"idle","owner":{"pid":7}}]}';;
*) echo '{"last_exit":null,"foreground":{"pid":7}}';; esac`)
	if st := noisy.Status(context.Background(), "", "b"); st.State != runtime.Idle || !st.Wakeable(7) {
		t.Fatalf("stderr noise broke parsing: %+v", st)
	}
	odd, _ := stub(t, `case "$*" in *program_status) echo '{"records":[{"id":"","state":"idle","owner":{"pid":7}},{"id":"","state":"paused","owner":{"pid":7}}]}';;
*) echo '{"last_exit":null,"foreground":{"pid":7}}';; esac`)
	if st := odd.Status(context.Background(), "", "b"); st.State != runtime.Unknown {
		t.Fatalf("unrecognized root state: %+v", st)
	}
}

func TestCaptureReturnsTail(t *testing.T) {
	r, log := stub(t, `printf 'one\ntwo\nthree\n\n'`)
	text, err := r.Capture(context.Background(), "s1", "b1", 2)
	if err != nil || text != "two\nthree" {
		t.Fatalf("Capture = %q, %v", text, err)
	}
	raw, _ := os.ReadFile(log)
	if got := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")[0]; got != "capture --trim -s s1 -b b1" {
		t.Fatalf("rex call %q", got)
	}

	all, err := r.Capture(context.Background(), "s1", "b1", 0)
	if err != nil || all != "one\ntwo\nthree" {
		t.Fatalf("unbounded Capture = %q, %v", all, err)
	}

	gone, _ := stub(t, `echo 'Error: block target "b1" not found' >&2; exit 3`)
	if _, err := gone.Capture(context.Background(), "", "b1", 5); err == nil {
		t.Fatal("Capture of a missing block must return an error")
	}
}

func TestSubmitArgumentsAndResults(t *testing.T) {
	r, log := stub(t, `case "$1" in send) ;; *) echo '{"records":[]}';; esac`)
	r.Submit(context.Background(), "s1", "b1", "-n text")
	raw, _ := os.ReadFile(log)
	if lines := strings.Split(string(raw), "\n"); lines[0] != "send -s s1 -b b1 -- -n text" || lines[1] != "send-key -s s1 -b b1 -- enter" {
		t.Fatalf("rex calls:\n%s", raw)
	}

	refused, _ := stub(t, `echo 'Error: unknown flag' >&2; exit 1`)
	if res, _ := refused.Submit(context.Background(), "", "b", "x"); res != runtime.Failed {
		t.Fatalf("rejected send = %s", res)
	}
	hung, _ := stub(t, `sleep 5`)
	if res, _ := hung.Submit(context.Background(), "", "b", "x"); res != runtime.Uncertain {
		t.Fatalf("send killed by timeout = %s", res)
	}
}

func TestCrossSessionBlockFallbackAndLocate(t *testing.T) {
	ctx := context.Background()
	r, log := stub(t, `case "$*" in
"block call -s block:abc -b block:abc -- process") echo '{"last_exit":null,"foreground":{"pid":8942,"name":"droid.old-8942-123","invoked_path":"/usr/local/bin/droid","argv0":"droid"}}';;
"block call -s block:abc -b block:abc -- program_status") echo '{"records":[{"id":"","state":"done","owner":{"pid":8942}}]}';;
"capture --trim -s block:abc -b block:abc") printf 'line1\nline2\n';;
"whoami --json") echo '{"session_id":"session:s9","block_id":"block:abc"}';;
*) echo "unexpected args: $*" >&2; exit 2;;
esac`)
	term, err := r.Locate(ctx, "block:abc")
	if err != nil || term.Session != "session:s9" || term.Block != "block:abc" || term.PID != 8942 || term.Program != "droid" {
		t.Fatalf("Locate = %+v, %v", term, err)
	}
	if got := foregroundProgram("", "-zsh", "zsh"); got != "zsh" {
		t.Fatalf("foregroundProgram argv0 = %q", got)
	}
	if got := foregroundProgram("", "", "codex.exe"); got != "codex" {
		t.Fatalf("foregroundProgram name = %q", got)
	}
	st := r.Status(ctx, "", "block:abc")
	if st.State != runtime.Idle || !st.Wakeable(8942) {
		t.Fatalf("cross-session Status = %+v", st)
	}
	out, err := r.Capture(ctx, "", "block:abc", 1)
	if err != nil || out != "line2" {
		t.Fatalf("cross-session Capture = %q, %v", out, err)
	}
	raw, _ := os.ReadFile(log)
	if !strings.Contains(string(raw), "block call -s block:abc -b block:abc -- program_status") {
		t.Fatalf("missing -s block fallback in log:\n%s", raw)
	}
}

func TestLaunchCreatesSessionWithFirstWindowAndStopKillsEmptySession(t *testing.T) {
	ctx := context.Background()
	state := filepath.Join(t.TempDir(), "state")
	r, log := stub(t, `STATE="`+state+`"
case "$*" in
"ls --json")
  if [ -f "$STATE.session" ]; then
    echo '{"sessions":[{"session_id":"S1","label":"swarm-s1"}]}'
  else
    echo '{"sessions":[]}'
  fi;;
"new swarm-s1 --window worker@1 -c /tmp --json --keep-open -- env droid")
  touch "$STATE.session" "$STATE.w1"
  echo '{"session_id":"S1","initial_windows":[{"window_id":"W1","block_ids":["b1"]}]}';;
"window new monitor -s S1 -c /tmp --focus=false --json --keep-open -- env monitor")
  touch "$STATE.mon"
  echo '{"block_ids":["b2"]}';;
"block call -s S1 -b b1 -- process") echo '{"last_exit":null,"foreground":{"pid":111}}';;
"block call -s S1 -b b2 -- process") echo '{"last_exit":null,"foreground":{"pid":222}}';;
"window ls -s S1 --json")
  if [ -f "$STATE.w1" ] && [ -f "$STATE.mon" ]; then
    echo '{"windows":[{"label":"worker@1","focused_block_id":"b1"},{"label":"monitor","focused_block_id":"b2"}]}'
  elif [ -f "$STATE.w1" ]; then
    echo '{"windows":[{"label":"worker@1","focused_block_id":"b1"}]}'
  elif [ -f "$STATE.mon" ]; then
    echo '{"windows":[{"label":"monitor","focused_block_id":"b2"}]}'
  else
    echo '{"windows":[]}'
  fi;;
"window close worker@1 -s S1") rm -f "$STATE.w1";;
"window close monitor -s S1") rm -f "$STATE.mon";;
"kill S1") rm -f "$STATE.session";;
*) echo "unexpected args: $*" >&2; exit 2;;
esac`)

	specW1 := runtime.LaunchSpec{Session: "swarm-s1", Name: "worker@1", Dir: "/tmp", Command: []string{"env", "droid"}, KeepOpen: true}
	if _, found, err := r.Find(ctx, specW1); err != nil || found {
		t.Fatalf("Find before session exists = %v, %v", found, err)
	}
	raw, _ := os.ReadFile(log)
	if strings.Contains(string(raw), "new ") {
		t.Fatalf("Find must not create a session:\n%s", raw)
	}

	termW1, err := r.Launch(ctx, specW1)
	if err != nil || termW1.Session != "S1" || termW1.Block != "b1" || termW1.PID != 111 {
		t.Fatalf("Launch first window = %+v, %v", termW1, err)
	}

	specMon := runtime.LaunchSpec{Session: "swarm-s1", Name: "monitor", Dir: "/tmp", Command: []string{"env", "monitor"}, KeepOpen: true}
	termMon, err := r.Launch(ctx, specMon)
	if err != nil || termMon.Session != "S1" || termMon.Block != "b2" || termMon.PID != 222 {
		t.Fatalf("Launch second window = %+v, %v", termMon, err)
	}

	// Closing the first window leaves monitor open: session must stay alive.
	if closed, err := r.Stop(ctx, specW1, "b1"); err != nil || !closed {
		t.Fatalf("Stop w1 = %v, %v", closed, err)
	}
	raw, _ = os.ReadFile(log)
	if strings.Contains(string(raw), "kill S1") {
		t.Fatalf("Stop killed non-empty session:\n%s", raw)
	}

	// Closing the last window empties the session: Stop cleans up S1.
	if closed, err := r.Stop(ctx, specMon, "b2"); err != nil || !closed {
		t.Fatalf("Stop monitor = %v, %v", closed, err)
	}
	raw, _ = os.ReadFile(log)
	if !strings.Contains(string(raw), "\nkill S1\n") {
		t.Fatalf("Stop did not kill empty session:\n%s", raw)
	}
}

func TestSendKeysAndSendCommand(t *testing.T) {
	ctx := context.Background()
	state := filepath.Join(t.TempDir(), "state")
	r, log := stub(t, `STATE="`+state+`"
case "$*" in
"send-key -s S1 -b b1 -- escape") touch "$STATE.esc";;
"block call -s S1 -b b1 -- program_status")
  if [ -f "$STATE.esc" ]; then
    echo '{"records":[{"id":"","state":"idle","owner":{"pid":9}}]}'
  else
    echo '{"records":[{"id":"","state":"working","owner":{"pid":9}}]}'
  fi;;
"block call -s S1 -b b1 -- process") echo '{"last_exit":null,"foreground":{"pid":9}}';;
"send-key -s S1 -b b1 -- ctrl+u") ;;
"send -s S1 -b b1 -- /clear") ;;
"send-key -s S1 -b b1 -- enter") ;;
*) echo "unexpected args: $*" >&2; exit 2;;
esac`)

	if err := r.SendKeys(ctx, "S1", "b1", "escape", "ctrl+u"); err != nil {
		t.Fatalf("SendKeys: %v", err)
	}
	if err := r.SendCommand(ctx, "S1", "b1", "/clear"); err != nil {
		t.Fatalf("SendCommand: %v", err)
	}
	raw, _ := os.ReadFile(log)
	got := string(raw)
	for _, want := range []string{
		"send-key -s S1 -b b1 -- escape\n",
		"send-key -s S1 -b b1 -- ctrl+u\n",
		"send -s S1 -b b1 -- /clear\n",
		"send-key -s S1 -b b1 -- enter\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("rex log missing %q:\n%s", want, got)
		}
	}
}
