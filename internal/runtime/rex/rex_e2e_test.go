package rex

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"rex-swarm/internal/runtime"
)

// fakeAgent reports OSC 7501 states like the measured harnesses: idle at the
// prompt, working for two seconds after each submitted line, then done.
const fakeAgent = `osc() { printf '\033]7501;state=%s:app=fakeagent\033\\' "$1"; }
osc idle
while IFS= read -r line; do
  osc working
  echo "got: $line"
  sleep 2
  osc done
done
`

// TestAgainstRex drives a real Rex server. Run it with
// SWARM_REX_E2E=1 SWARM_REX_BIN=/path/to/rex go test ./internal/runtime/rex/
func TestAgainstRex(t *testing.T) {
	if os.Getenv("SWARM_REX_E2E") == "" {
		t.Skip("set SWARM_REX_E2E=1 to run against a Rex server")
	}
	r := New(os.Getenv("SWARM_REX_BIN"))
	dir := t.TempDir()
	script := filepath.Join(dir, "agent.sh")
	if err := os.WriteFile(script, []byte(fakeAgent), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Launched the way swarm member start launches a harness: through env,
	// which must leave the agent itself as the foreground process.
	spec := runtime.LaunchSpec{Session: fmt.Sprintf("swarm-rex-e2e-%d", os.Getpid()), Name: "agent", Dir: dir,
		Command: []string{"env", "SWARM_MEMBER=w1", "sh", script}, KeepOpen: true}
	if _, found, err := r.Find(ctx, spec); found || err != nil {
		t.Fatalf("find before launch: %v %v", found, err)
	}
	term, err := r.Launch(ctx, spec)
	if term.Session != "" {
		t.Cleanup(func() { exec.Command(r.Bin, "kill", term.Session).Run() })
	}
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	if again, found, err := r.Find(ctx, spec); !found || err != nil || again != term {
		t.Fatalf("find after launch = %+v %v %v, want %+v", again, found, err, term)
	}
	block := term.Block

	waitFor := func(want runtime.State) runtime.Status {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			st := r.Status(ctx, term.Session, block)
			if st.State == want {
				return st
			}
			if time.Now().After(deadline) {
				t.Fatalf("state %s (%s), want %s", st.State, st.Detail, want)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}

	idle := waitFor(runtime.Idle)
	if idle.OwnerPID != term.PID || !idle.Wakeable(term.PID) {
		t.Fatalf("idle agent is not wakeable with the launched pid %d: %+v", term.PID, idle)
	}
	if idle.Wakeable(idle.OwnerPID + 1) {
		t.Fatal("a different pid must not be wakeable")
	}
	if res, why := r.Submit(ctx, term.Session, block, "Swarm w1: ping"); res != runtime.Sent {
		t.Fatalf("submit = %s (%s)", res, why)
	}
	done := waitFor(runtime.Idle)
	if !done.Wakeable(idle.OwnerPID) {
		t.Fatalf("finished turn is not wakeable: %+v", done)
	}
	screen, _ := exec.Command(r.Bin, "capture", "-s", term.Session, "-b", block, "--trim").Output()
	if !containsLine(string(screen), "got: Swarm w1: ping") {
		t.Fatalf("agent did not receive the pointer:\n%s", screen)
	}

	exec.Command(r.Bin, "send-key", "-s", term.Session, "-b", block, "ctrl+d").Run()
	exited := waitFor(runtime.Exited)
	if exited.Wakeable(idle.OwnerPID) {
		t.Fatal("an exited program must not be wakeable")
	}
	if _, _, err := r.Find(ctx, spec); err == nil {
		t.Fatal("finding a window whose program exited must fail")
	}
	if res, _ := r.Submit(ctx, term.Session, block, "late"); res == runtime.Sent {
		t.Fatal("submit to an exited program cannot be confirmed as sent")
	}

	gone := r.Status(ctx, term.Session, "block:00000000-0000-0000-0000-000000000000")
	if gone.State != runtime.Exited {
		t.Fatalf("missing block = %+v", gone)
	}
}

func TestMarkedLaunchAgainstRex(t *testing.T) {
	if os.Getenv("SWARM_REX_E2E") == "" {
		t.Skip("set SWARM_REX_E2E=1 to run against a Rex server")
	}
	r := New(os.Getenv("SWARM_REX_BIN"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir, other := t.TempDir(), t.TempDir()
	session := fmt.Sprintf("swarm-rex-marked-e2e-%d", os.Getpid())
	t.Cleanup(func() { _ = exec.Command(r.Bin, "kill", session).Run() })
	script := filepath.Join(dir, "agent.sh")
	if err := os.WriteFile(script, []byte(`cd "$1" || exit 1
`+fakeAgent), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"worker-1", "worker-2"} {
		spec := runtime.LaunchSpec{Session: session, Name: name, Marker: "a04-" + name, Dir: dir,
			Command:  []string{"/usr/bin/env", "/bin/sh", "-c", `cd "$2" && /bin/sh "$1" "$2"; exit $?`, "wrapper", script, other},
			KeepOpen: true}
		term, err := r.Launch(ctx, spec)
		if err != nil {
			t.Fatalf("marked launch %s: %v", name, err)
		}
		if st := r.Status(ctx, term.Session, term.Block); st.State != runtime.Idle || st.OwnerPID != term.PID {
			t.Fatalf("marked launch registered the wrong process: term=%+v status=%+v", term, st)
		}
		if got, found, err := r.Find(ctx, spec); err != nil || !found || got != term {
			t.Fatalf("marked recovery = %+v, %v, %v; want %+v", got, found, err, term)
		}
		if _, err := r.call(ctx, []string{"send-key"}, term.Session, term.Block, "ctrl+d"); err != nil {
			t.Fatal(err)
		}
		for {
			if r.Status(ctx, term.Session, term.Block).State == runtime.Exited {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("marked process did not exit")
			case <-time.After(r.Poll):
			}
		}
		if _, found, err := r.Find(ctx, spec); found || err == nil {
			t.Fatalf("exited marked window: found=%v err=%v", found, err)
		}
	}
}

func containsLine(s, want string) bool {
	for len(s) > 0 {
		i := 0
		for i < len(s) && s[i] != '\n' {
			i++
		}
		if s[:i] == want {
			return true
		}
		if i == len(s) {
			break
		}
		s = s[i+1:]
	}
	return false
}
