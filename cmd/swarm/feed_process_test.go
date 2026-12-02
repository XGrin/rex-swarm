package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime/rex"
)

// The Monitor runs each of its steps every monitorTick, so the window shows
// each step of a scenario within moments.
const monitorTick = 250 * time.Millisecond

// TestMonitorProcess is the Monitor of TestMonitorWindowProcess: started in a
// child process, it runs the real `swarm monitor` and exits with its code.
func TestMonitorProcess(t *testing.T) {
	if os.Getenv("SWARM_GO_WANT_MONITOR_PROCESS") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
		}
	}
	os.Exit(run(args, os.Getenv, os.Stdout, os.Stderr))
}

// TestMonitorWindowProcess reads the window of a real `swarm monitor` process
// while a swarm works on a temporary board: what it shows when it opens, a
// run that gets a task integrated, workers and verifiers that get blocked or
// exit and have to be seen to, and how quiet it keeps in between.
func TestMonitorWindowProcess(t *testing.T) {
	p := startMonitor(t)
	t.Cleanup(p.stop)
	e := p.e
	w1, v1 := e.state().Members["w1"].BlockID, e.state().Members["v1"].BlockID
	east := e.state().Members[longVerifier].BlockID

	// The window opens with the board as it stands, then its latest key events.
	e.order(p.wait("—— Live"),
		"swarm s1 Goal slug helpers",
		"Integrated 0/3 · Work 2 · Phase Active",
		"T0 解析 CSV 表头 Assigned w2·droid",
		"T1 给 slug 加校验 Assigned w1·droid",
		"T2 slug helpers 的单元测试 Pending Waiting for T0 to integrate",
		"Recent key events",
		"coordinator member_register Registered v1 (verifier, codex) generation 1")

	// The workers start, and one of them delivers its work.
	e.ok("w1", "task", "start", "--task", "T1")
	e.ok("w2", "task", "start", "--task", "T0")
	e.commitWork("w2", "package src\n\nfunc Head() {}\n")
	mark := len(p.cap.text())
	e.evidence("w2", "T0")
	e.order(p.wait("To review"),
		"w1 task_start T1 Started work · T1 Assigned→Running",
		"w2 task_start T0 Started work · T0 Assigned→Running",
		"w2 evidence T0 Submitted evidence",
		"T0 Running→To review")

	// The Monitor assigns the queued review and wakes the verifier.
	p.waitRex(v1, "working")
	for _, task := range []struct{ id, scope string }{
		{"T3", "slug 规范写进 README"},
		{"T4", "去重查询的索引"},
		{"T5", "slug 的回归测试"},
	} {
		e.create(task.id, task.scope)
	}
	burst := p.settle(mark)
	e.order(burst,
		"monitor review_assign T0 Review assigned to v1",
		"coordinator task_create T3 Created task · T3 Ready",
		"coordinator task_create T4 Created task · T4 Ready",
		"coordinator task_create T5 Created task · T5 Ready",
		"Integrated 0/6 · Work 1 · Review 1 · Phase Active",
		"T0 解析 CSV 表头 To review v1·codex",
		"T4 去重查询的索引 Ready")
	// The three tasks landed in one tick: each gets its line, and the tick ends
	// with a single summary.
	created := squash(burst)
	created = created[strings.Index(created, "coordinator task_create T3"):]
	if got := len(blocks(created)); got != 1 {
		t.Fatalf("the tick printed %d summaries for tasks it took in one go, want 1:\n%s", got, burst)
	}

	// The verifier passes the work and it is integrated. Typing the pointer
	// to the verifier was the Monitor's own business and took no line.
	e.ok("v1", "review", "start", "--task", "T0")
	e.verdict("T0", "v1", "pass", "looks good")
	e.ok("coordinator", "integrate", "--task", "T0")
	e.order(p.wait("Integrated 1/6"),
		"v1 review_start T0 Started review · T0 To review→Reviewing",
		"v1 verdict T0 Review passed",
		"coordinator integration T0 Integrated…",
		"T0 To merge→Integrated · T2 Pending→Ready",
		"Integrated 1/6 · Work 1 · Phase Active",
		"T2 slug helpers 的单元测试 Ready",
		"Integrated T0")
	e.lack(p.cap.text(), "delivery_", "ack ", "runtime_state")

	// A verifier with no task waits for a permission: a note to it then stays
	// with the Monitor until someone sees to its terminal.
	p.setRex(v1, "blocked")
	e.order(p.wait("v1 → waiting_permission"), "monitor runtime_state v1 → waiting_permission")
	e.ok("coordinator", "post", "--body-file", write(t, e.tmp, "v1.md", "look at the header row"), "--to", "v1")
	e.order(p.wait("v1 Waiting for permission"),
		"coordinator note Note → v1: look at the header row",
		"v1 Waiting for permission (1 pending)",
		"→ Approve in the v1 terminal")

	// The worker blocks on a question: the window says what it asks and how to answer.
	question := eventID(e.ok("w1", "--json", "question", "--task", "T1", "--blocking",
		"--body-file", write(t, e.tmp, "q.md", "which DB should the slug live in?")))
	e.order(p.wait("swarm answer --question "+itoa(question)),
		"w1 question T1 Blocking question: which DB should the slug live… · T1 Running→Blocked",
		"Integrated 1/6 · Blocked 1 · Attention 2 · Phase Active",
		"T1 给 slug 加校验 Blocked Question #"+itoa(question)+" · w1·droid",
		"Question #"+itoa(question)+" T1/w1 “which DB should the…”",
		"→ swarm answer --question "+itoa(question)+" --body-file FILE",
		"v1 Waiting for permission (1 pending)")

	// The worker then waits for a permission, which the Monitor reads from its terminal.
	p.setRex(w1, "blocked")
	e.order(p.wait("w1 Waiting for permission"),
		"monitor runtime_state w1 → waiting_permission",
		"Attention 3",
		"w1 Waiting for permission (T1 Blocked)",
		"→ Approve in the w1 terminal")

	// The answer is held back while the terminal waits for a person, and a
	// dispatch that was cut short is for a person to send again.
	e.ack("w1")
	e.ok("coordinator", "answer", "--question", itoa(question), "--body-file", write(t, e.tmp, "a.md", "in the swarm dir"))
	held := e.held("w1")
	e.mon("delivery_dispatch", map[string]any{"delivery_id": held, "generation": 1})
	e.order(p.wait("uncertain"),
		"coordinator answer Answered question #"+itoa(question)+": in the swarm dir · T1 Blocked→Running",
		"monitor delivery_send",
		"Delivery "+itoa(held)+" to w1 uncertain…",
		"→ Inspect w1 terminal, then swarm delivery retry --delivery "+itoa(held))

	// A verifier whose program exits in the middle of a review is replaced by
	// review handoff, which is not the handoff of a worker, or started again.
	e.ok("coordinator", "assign", "--task", "T3", "--worker", "w2", "--agent", "droid", "--base", "HEAD")
	e.ok("w2", "task", "start", "--task", "T3")
	e.commitWork("w2", "package src\n\nfunc Index() {}\n")
	e.evidence("w2", "T3")
	e.ok("coordinator", "review", "assign", "--task", "T3", "--verifier", "v1")
	e.ok("v1", "review", "start", "--task", "T3")
	p.closeRex(v1)
	e.order(p.wait("v1 → exited"),
		"coordinator review_assign T3 Review assigned to v1",
		"v1 review_start T3 Started review · T3 To review→Reviewing",
		"monitor runtime_state v1 → exited",
		"T3 slug 规范写进 README Reviewing v1·codex (Exited)",
		"v1 Exited (T3 Reviewing) → swarm review handoff --task T3 --reason R",
		"or Close window, then swarm member start --member v1 --role verifier --agent codex")
	e.lack(p.cap.text(), "swarm handoff --task T3")

	// The worker's window closes: the task needs someone else, or the worker started again.
	p.closeRex(w1)
	e.order(p.wait("w1 → exited"),
		"monitor runtime_state w1 → exited",
		"T1 给 slug 加校验 Running w1·droid (Exited)",
		"w1 Exited (T1 Running)",
		"→ swarm handoff --task T1 (choose a new worker)",
		"or Close window, then swarm member start --member w1 --role worker --agent droid",
		"Delivery "+itoa(held)+" to w1 uncertain")

	// A verifier with a long name has the same two ways on. What to do before
	// starting it again stays on the line of that way, and the command, which
	// does not fit there, takes a line of its own, whole.
	e.ok("coordinator", "review", "handoff", "--task", "T3", "--reason", "v1 exited")
	e.ok("coordinator", "review", "assign", "--task", "T3", "--verifier", longVerifier)
	e.ok(longVerifier, "review", "start", "--task", "T3")
	p.closeRex(east)
	e.order(p.wait(longVerifier+" → exited"),
		"coordinator review_assign T3 Review assigned to "+longVerifier,
		longVerifier+" review_start T3 Started review · T3 To review→Reviewing",
		"monitor runtime_state "+longVerifier+" → exited",
		longVerifier+" Exited (T3 Reviewing) → swarm review handoff --task T3 --reason R",
		"or Close window, then",
		"swarm member start --member "+longVerifier+" --role verifier --agent codex")

	// What is left is cancelled, which brings the swarm to its gate: the commit
	// waits for the user, and once approved for the coordinator that delivers it.
	after := func(event string) string {
		tail := squash(p.cap.text())
		return tail[strings.Index(tail, event):]
	}
	for _, id := range []string{"T1", "T2", "T3", "T4", "T5"} {
		e.ok("coordinator", "cancel", "--task", id, "--reason", "done without")
	}
	e.ok("coordinator", "gate")
	gate := e.state().Swarm.Gate.Commit
	e.order(p.wait("Gate commit "+gate[:12]+" needs approval"),
		"coordinator gate",
		"Phase Active→Awaiting approval",
		"Integrated 1/6 · Attention",
		"Phase Awaiting approval ──",
		"Gate commit "+gate[:12]+" needs approval",
		"→ SWARM_MEMBER=user swarm approve --commit "+gate[:12])

	e.ok("user", "approve", "--commit", gate)
	e.order(p.wait("Commit "+gate[:12]+" ready to deliver"), "user approve User approved delivery @")
	e.lack(after("user approve"), "Gate commit", "needs approval")
	e.order(after("user approve"),
		"Phase Approved for delivery ──",
		"Commit "+gate[:12]+" ready to deliver; Coordinator can run swarm merge --commit "+gate[:12])

	e.ok("coordinator", "merge", "--commit", gate)
	e.order(p.wait("Phase Completed"),
		"coordinator merged Delivered @",
		"· Phase Awaiting approval→Completed",
		"Phase Completed ──")
	e.order(after("coordinator merged"),
		"Attention 1 · Phase Completed ──",
		"swarm Completed; windows and worktrees await cleanup → swarm teardown")
	e.lack(after("coordinator merged"), "ready to deliver", "Approved", "uncertain")

	// The teardown reclaims them, and with it goes the last thing to handle.
	e.ok("coordinator", "teardown")
	e.order(p.wait("Reclaimed resources"), "coordinator teardown Reclaimed resources", "── ", "Phase Completed ──")
	e.lack(after("coordinator teardown"), "Attention", "await cleanup")

	// With nothing left to move, the ticks pass without a line.
	if idle := p.settle(len(p.cap.text())); idle != "" {
		t.Fatalf("idle ticks printed %q", idle)
	}
	out := p.cap.text()
	e.safe(out)
	e.aligned(out)
	t.Logf("monitor window:\n%s", out)

	// Stopping the Monitor leaves the window as it is and exits cleanly.
	p.stop()
	if p.code != 0 || p.cap.errors() != "" {
		t.Fatalf("monitor exited %d with stderr %q", p.code, p.cap.errors())
	}
}

// monitorProcess is the real `swarm monitor` as a process, with Rex replaced
// at the process boundary by the stand-in the acceptance tests use.
type monitorProcess struct {
	t      *testing.T
	e      *feedEnv
	fake   string
	home   string
	cmd    *exec.Cmd
	cap    capture
	code   int
	exited chan error
}

// capture is the stdout and the stderr of the Monitor, safe to read while it runs.
type capture struct {
	mu       sync.Mutex
	out, err strings.Builder
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func (c *capture) stdout(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.Write(p)
}

func (c *capture) stderr(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err.Write(p)
}

func (c *capture) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func (c *capture) errors() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err.String()
}

// startMonitor sets a swarm of three members on a temporary board and starts
// the Monitor on it in a child process. Every member is at rest when the
// window opens, so the Monitor's first tick types each one its pointer.
func startMonitor(t *testing.T) *monitorProcess {
	t.Helper()
	p := &monitorProcess{t: t, exited: make(chan error, 1)}
	p.home = filepath.Join(t.TempDir(), "home")
	p.fake = buildFakeRex(t)
	p.e = newFeedEnv(t, "slug helpers")
	e := p.e
	// The CLI calls the fake Rex as a process, which finds its state in the
	// environment of this test rather than in the one the CLI runs commands with.
	t.Setenv("REX_FAKE_STATE", p.rexState())
	e.extra = map[string]string{"SWARM_REX_BIN": p.fake}
	newTerminals = func(string) terminals { return rex.New(p.fake) }
	e.create("T0", "解析 CSV 表头")
	e.create("T1", "给 slug 加校验")
	e.create("T2", "slug helpers 的单元测试", "T0")
	e.ok("coordinator", "assign", "--task", "T0", "--worker", "w2", "--agent", "droid", "--base", "HEAD")
	e.ok("coordinator", "assign", "--task", "T1", "--worker", "w1", "--agent", "droid", "--base", "HEAD")
	e.startMember("w1", "worker", "droid")
	e.startMember("w2", "worker", "droid")
	e.startMember("v1", "verifier", "codex")
	e.startMember(longVerifier, "verifier", "codex")
	p.start()
	return p
}

// longVerifier is a member with a name long enough that the command which
// starts it again does not fit on the line of its way on.
const longVerifier = "verifier-payments-api-east"

// buildFakeRex builds the process-level stand-in for the Rex CLI.
func buildFakeRex(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fakerex")
	cmd := exec.Command("go", "build", "-o", bin, "./tests/acceptance/testdata/fakerex")
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fakerex: %v\n%s", err, out)
	}
	return bin
}

// rexState is the file the fake Rex keeps its sessions and windows in.
func (p *monitorProcess) rexState() string { return filepath.Join(p.e.tmp, "fakerex.json") }

// start runs the real `swarm monitor` from the test binary in a child process.
func (p *monitorProcess) start() {
	p.t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMonitorProcess$", "--", "monitor",
		"--interval", monitorTick.String(), "--rex-interval", monitorTick.String(), "--health-interval", monitorTick.String())
	// The child gets a home of its own and the fake Rex, so it reaches neither
	// the user's configuration nor a real session.
	cmd.Env = monitorEnv(map[string]string{
		"SWARM_GO_WANT_MONITOR_PROCESS": "1",
		"HOME":                          p.home,
		"SWARM_DIR":                     p.e.dir,
		"SWARM_MEMBER":                  board.ActorMonitor,
		"SWARM_ADAPTERS":                filepath.Join("..", "..", "adapters"),
		"SWARM_REX_BIN":                 p.fake,
		"REX_FAKE_STATE":                p.rexState(),
	})
	cmd.Stdout = writerFunc(p.cap.stdout)
	cmd.Stderr = writerFunc(p.cap.stderr)
	if err := cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	p.cmd = cmd
	go func() { p.exited <- cmd.Wait() }()
}

// monitorEnv is the environment of the Monitor process: that of the test with
// what names a swarm, a Rex or a home replaced.
func monitorEnv(over map[string]string) []string {
	var out []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(key, "SWARM_") && !strings.HasPrefix(key, "REX_") && key != "HOME" {
			out = append(out, kv)
		}
	}
	for k, v := range over {
		out = append(out, k+"="+v)
	}
	return out
}

// wait returns the window once it said want.
func (p *monitorProcess) wait(want string) string {
	p.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		out := p.cap.text()
		if strings.Contains(out, want) {
			return out
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("window lacks %q:\n%s", want, out)
		}
		select {
		case err := <-p.exited:
			p.t.Fatalf("monitor exited before saying %q: %v\n%s%s", want, err, out, p.cap.errors())
		default:
		}
	}
}

// settle returns what the window printed after mark once it stayed silent
// for longer than a few ticks.
func (p *monitorProcess) settle(mark int) string {
	p.t.Helper()
	const quiet = 6 * monitorTick
	last, changed := p.cap.text(), time.Now()
	for {
		if out := p.cap.text(); out != last {
			last, changed = out, time.Now()
		} else if time.Since(changed) >= quiet {
			return last[mark:]
		}
		if time.Since(changed) > 20*time.Second {
			p.t.Fatalf("window keeps printing:\n%s", last[mark:])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stop signals the Monitor and waits for it to exit.
func (p *monitorProcess) stop() {
	if p.cmd == nil {
		return
	}
	p.t.Helper()
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	err := <-p.exited
	p.cmd = nil
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		p.code = exit.ExitCode()
	}
}

// editRex lets change alter the windows of the fake Rex, which is what the
// Monitor finds when it looks at a terminal.
func (p *monitorProcess) editRex(change func([]map[string]any) []map[string]any) {
	p.t.Helper()
	raw, err := os.ReadFile(p.rexState())
	if err != nil {
		p.t.Fatal(err)
	}
	var st map[string]any
	if err := json.Unmarshal(raw, &st); err != nil {
		p.t.Fatal(err)
	}
	list, _ := st["windows"].([]any)
	windows := make([]map[string]any, len(list))
	for i, w := range list {
		windows[i], _ = w.(map[string]any)
	}
	st["windows"] = change(windows)
	if raw, err = json.Marshal(st); err != nil {
		p.t.Fatal(err)
	}
	tmp := p.rexState() + ".edit"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		p.t.Fatal(err)
	}
	if err := os.Rename(tmp, p.rexState()); err != nil {
		p.t.Fatal(err)
	}
}

// setRex puts the program in the window of block in state.
func (p *monitorProcess) setRex(block, state string) {
	p.t.Helper()
	p.editRex(func(windows []map[string]any) []map[string]any {
		for _, w := range windows {
			if w["block"] == block {
				w["state"] = state
			}
		}
		return windows
	})
}

// closeRex closes the window of block.
func (p *monitorProcess) closeRex(block string) {
	p.t.Helper()
	p.editRex(func(windows []map[string]any) []map[string]any {
		kept := windows[:0]
		for _, w := range windows {
			if w["block"] != block {
				kept = append(kept, w)
			}
		}
		return kept
	})
}

// waitRex waits until the program in the window of block is in state.
func (p *monitorProcess) waitRex(block, state string) {
	p.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		for _, w := range p.rexWindows() {
			if w["block"] == block && w["state"] == state {
				return
			}
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("window %s of the fake Rex never got to %s: %v", block, state, p.rexWindows())
		}
	}
}

func (p *monitorProcess) rexWindows() []map[string]any {
	p.t.Helper()
	raw, err := os.ReadFile(p.rexState())
	if err != nil {
		p.t.Fatal(err)
	}
	var st struct {
		Windows []map[string]any `json:"windows"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		p.t.Fatal(err)
	}
	return st.Windows
}
