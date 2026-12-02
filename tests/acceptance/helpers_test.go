// Package acceptance exercises the CLI, Monitor, and Rex sidebar.
//
// The scenarios drive the real CLI binary, real Git worktrees and the real
// board, while terminals are replaced at the process boundary by
// testdata/fakerex. Monitor-only assertions use the in-memory runtime from
// internal/runtime/fake. No test reads the user's HOME configuration. The
// tests that start a real Rex session are gated behind SWARM_E2E=1 and create
// the temporary sessions they use.
package acceptance

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"rex-swarm/internal/board"
	"rex-swarm/internal/monitor"
	"rex-swarm/internal/runtime/fake"
)

var (
	root       string
	swarmBin   string
	fakeRexBin string
)

func TestMain(m *testing.M) {
	var err error
	if root, err = filepath.Abs("../.."); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	binDir, err := os.MkdirTemp("", "swarm-acceptance-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	swarmBin = filepath.Join(binDir, "swarm")
	fakeRexBin = filepath.Join(binDir, "fakerex")
	for _, b := range []struct{ out, pkg string }{
		{swarmBin, "./cmd/swarm"},
		{fakeRexBin, "./tests/acceptance/testdata/fakerex"},
	} {
		cmd := exec.Command("go", "build", "-o", b.out, b.pkg)
		cmd.Dir, cmd.Stdout, cmd.Stderr = root, os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "build %s: %v\n", b.pkg, err)
			os.RemoveAll(binDir)
			os.Exit(1)
		}
	}
	code := m.Run()
	_ = os.RemoveAll(binDir)
	os.Exit(code)
}

// cleanEnv returns the process environment with over overlaid.
func cleanEnv(over map[string]string) []string {
	replaced := make(map[string]bool, len(over))
	for k := range over {
		replaced[k] = true
	}
	out := make([]string, 0, len(os.Environ())+len(over))
	for _, kv := range os.Environ() {
		if i := strings.IndexByte(kv, '='); i > 0 && replaced[kv[:i]] {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range over {
		out = append(out, k+"="+v)
	}
	return out
}

func randID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// cli runs the built swarm binary as one member in one swarm. extra names
// variables of the environment it runs in, such as REX_BLOCK.
type cli struct {
	t        *testing.T
	repo     string
	dir      string
	home     string
	rexState string
	member   string
	realRex  bool
	extra    map[string]string
}

func (c *cli) run(args ...string) (int, string, string) {
	c.t.Helper()
	env := map[string]string{
		"HOME":                c.home,
		"SWARM_DIR":           c.dir,
		"SWARM_ADAPTERS":      filepath.Join(root, "adapters"),
		"PATH":                os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM": "1",
	}
	if c.member != "" {
		env["SWARM_MEMBER"] = c.member
	}
	if !c.realRex {
		env["SWARM_REX_BIN"] = fakeRexBin
		env["REX_FAKE_STATE"] = c.rexState
	}
	for k, v := range c.extra {
		env[k] = v
	}
	cmd := exec.Command(swarmBin, args...)
	cmd.Dir = c.repo
	cmd.Env = cleanEnv(env)
	var out, eout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &eout
	err := cmd.Run()
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			c.t.Fatalf("run swarm %v: %v", args, err)
		}
		code = exit.ExitCode()
	}
	return code, out.String(), eout.String()
}

// must runs a command that has to succeed and returns its stdout.
func (c *cli) must(args ...string) string {
	c.t.Helper()
	code, out, eout := c.run(args...)
	if code != 0 {
		c.t.Fatalf("swarm %v as %s: exit %d: %s%s", args, c.member, code, out, eout)
	}
	return out
}

// wantExit runs a command that has to fail with the given exit code and
// returns stderr.
func (c *cli) wantExit(want int, args ...string) string {
	c.t.Helper()
	code, out, eout := c.run(args...)
	if code != want {
		c.t.Fatalf("swarm %v as %s: exit %d, want %d: %s%s", args, c.member, code, want, out, eout)
	}
	return eout
}

// jsonOut runs a command with --json and decodes its output.
func (c *cli) jsonOut(v any, args ...string) {
	c.t.Helper()
	out := c.must(append([]string{"--json"}, args...)...)
	if err := json.Unmarshal([]byte(out), v); err != nil {
		c.t.Fatalf("swarm %v output %q: %v", args, out, err)
	}
}

type submission struct {
	OK        bool  `json:"ok"`
	EventID   int64 `json:"event_id"`
	Duplicate bool  `json:"duplicate"`
}

func (c *cli) submit(args ...string) submission {
	c.t.Helper()
	var s submission
	c.jsonOut(&s, args...)
	return s
}

// swarmEnv is one initialized swarm in a disposable Git repository.
type swarmEnv struct {
	t            *testing.T
	repo         string
	dir          string
	tmp          string
	home         string
	rexState     string
	evidencePath string
}

// newSwarm creates a repository and initializes a swarm whose integration
// test always passes.
func newSwarm(t *testing.T) *swarmEnv {
	return newSwarmWithTest(t, "true")
}

func newSwarmWithTest(t *testing.T, testCommand string) *swarmEnv {
	t.Helper()
	repo := newRepo(t)
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	e := &swarmEnv{
		t: t, repo: repo, tmp: tmp, home: home,
		dir:      filepath.Join(repo, ".swarm", "s1"),
		rexState: filepath.Join(tmp, "fakerex.json"),
	}
	e.cli("coordinator").must("init", "--goal", "g", "--base", "HEAD", "--target", "main",
		"--repo", repo, "--test", testCommand)
	return e
}

func (e *swarmEnv) cli(member string) *cli {
	return &cli{t: e.t, repo: e.repo, dir: e.dir, home: e.home, rexState: e.rexState, member: member}
}

// realCLI uses the real rex binary instead of testdata/fakerex. Only the
// SWARM_E2E-gated test calls it.
func (e *swarmEnv) realCLI(member string) *cli {
	c := e.cli(member)
	c.realRex = true
	return c
}

func (e *swarmEnv) state() *board.State {
	e.t.Helper()
	st, err := board.Open(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	s, err := st.State()
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *swarmEnv) taskState(id string) string {
	e.t.Helper()
	s := e.state()
	t, ok := s.Tasks[id]
	if !ok {
		e.t.Fatalf("task %s is missing", id)
	}
	return t.State
}

func (e *swarmEnv) worktree(member string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(e.repo)))
	key := fmt.Sprintf("%s-%x", filepath.Base(e.repo), sum[:4])
	return filepath.Join(e.home, ".swarm", "worktrees", key, filepath.Base(e.dir), member)
}

func (e *swarmEnv) createTask(id string, deps ...string) {
	e.t.Helper()
	e.cli("coordinator").must("task", "create", "--task", id, "--spec", e.specFile(e.tmp, id, deps...))
}

func (e *swarmEnv) specFile(dir, name string, deps ...string) string {
	e.t.Helper()
	quoted := make([]string, len(deps))
	for i, d := range deps {
		quoted[i] = fmt.Sprintf("%q", d)
	}
	body := fmt.Sprintf(`{"scope":"src","forbidden":"none","depends_on":[%s],"done_definition":"tests pass","delivery":"evidence","paths":["src/**"]}`,
		strings.Join(quoted, ","))
	return writeFile(e.t, dir, name+"-spec.json", body)
}

func (e *swarmEnv) evidenceFile() string {
	e.t.Helper()
	if e.evidencePath == "" {
		e.evidencePath = writeFile(e.t, e.tmp, "evidence.json",
			`{"diff_summary":"acceptance work","tests":[{"command":"go test ./...","exit_code":0,"log":"logs/test.log"}]}`)
	}
	return e.evidencePath
}

// commitWork writes a file in the worker's worktree and commits it on the
// task branch.
func (e *swarmEnv) commitWork(worker, rel, content, message string) string {
	e.t.Helper()
	wt := e.worktree(worker)
	writeFile(e.t, wt, rel, content)
	gitIn(e.t, wt, "add", "-A")
	gitIn(e.t, wt, "commit", "-q", "-m", message)
	return gitIn(e.t, wt, "rev-parse", "HEAD")
}

func (e *swarmEnv) submitEvidence(worker, task string) int64 {
	e.t.Helper()
	var s submission
	e.cli(worker).jsonOut(&s, "evidence", "--task", task, "--commit", "HEAD", "--file", e.evidenceFile())
	return s.EventID
}

func (e *swarmEnv) review(task, verifier, result, body string) {
	e.t.Helper()
	e.cli("coordinator").must("review", "assign", "--task", task, "--verifier", verifier)
	e.cli(verifier).must("review", "start", "--task", task)
	e.cli(verifier).must("verdict", "--evidence", e.currentEvidence(task), "--result", result,
		"--file", writeFile(e.t, e.tmp, randID("verdict-")+".md", body), "--log", "logs/review.log")
}

func (e *swarmEnv) currentEvidence(task string) string {
	e.t.Helper()
	st := e.state()
	t, ok := st.Tasks[task]
	if !ok || t.Evidence == nil {
		e.t.Fatalf("task %s has no evidence", task)
	}
	return fmt.Sprintf("%d", t.Evidence.ID)
}

// verify runs the full worker → verifier → pass path for a task that is
// already assigned and whose worker is running.
func (e *swarmEnv) verify(task, worker, verifier, rel, content string) string {
	e.t.Helper()
	e.cli(worker).must("task", "start", "--task", task)
	head := e.commitWork(worker, rel, content, task)
	e.submitEvidence(worker, task)
	e.review(task, verifier, "pass", "looks good")
	return head
}

// ---- Git helpers ----------------------------------------------------------

func newRepo(t *testing.T) string {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "app")
	writeFile(t, dir, "src/a.go", "package src\n")
	gitIn(t, dir, "init", "-q", "-b", "main")
	gitIn(t, dir, "config", "user.name", "t")
	gitIn(t, dir, "config", "user.email", "t@t")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	return dir
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitOut(dir, args...)
	if err != nil {
		t.Fatalf("git -C %s %v: %v %s", dir, args, err, out)
	}
	return strings.TrimSpace(out)
}

func gitOut(dir string, args ...string) (string, error) {
	full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	return string(out), err
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ---- Board helpers --------------------------------------------------------

var requestSeq atomic.Int64

func boardStore(t *testing.T, dir string) *board.Store {
	t.Helper()
	st, err := board.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func appendEvent(t *testing.T, dir string, req board.Request) (board.Result, error) {
	t.Helper()
	if req.RequestID == "" {
		req.RequestID = fmt.Sprintf("acceptance-%d-%s", requestSeq.Add(1), randID(""))
	}
	return boardStore(t, dir).Append(req)
}

func mustAppend(t *testing.T, dir string, req board.Request) board.Result {
	t.Helper()
	res, err := appendEvent(t, dir, req)
	if err != nil {
		t.Fatalf("%s %s: %v", req.From, req.Type, err)
	}
	return res
}

func rawJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func eventsOfType(t *testing.T, dir, typ string) []board.Event {
	t.Helper()
	evs, err := boardStore(t, dir).Events(0)
	if err != nil {
		t.Fatal(err)
	}
	var out []board.Event
	for _, ev := range evs {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func countEvents(t *testing.T, dir, typ string) int {
	t.Helper()
	return len(eventsOfType(t, dir, typ))
}

// ---- Monitor helpers ------------------------------------------------------

// monitorEnv drives the real Monitor in-process with an in-memory runtime and
// a controllable clock.
type monitorEnv struct {
	t   *testing.T
	sw  *swarmEnv
	rt  *fake.Runtime
	now time.Time
}

func newMonitorEnv(sw *swarmEnv) *monitorEnv {
	return &monitorEnv{t: sw.t, sw: sw, rt: fake.New(), now: time.Now()}
}

func (m *monitorEnv) acquire(cfg monitor.Config) *monitor.Monitor {
	m.t.Helper()
	cfg.Now = func() time.Time { return m.now }
	if cfg.Command == "" {
		cfg.Command = swarmBin
	}
	if cfg.AckTimeout == 0 {
		cfg.AckTimeout = time.Minute
	}
	store := boardStore(m.t, m.sw.dir)
	// Keep event timestamps on the same clock as the Monitor's ticker, so
	// ACK timeouts and stall windows are measured against test time.
	store.Now = func() time.Time { return m.now }
	mon, err := monitor.Acquire(store, m.rt, cfg)
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { _ = mon.Close() })
	return mon
}

func (m *monitorEnv) tick(mon *monitor.Monitor) {
	m.t.Helper()
	if err := mon.Tick(context.Background()); err != nil {
		m.t.Fatal(err)
	}
}

func (m *monitorEnv) later(d time.Duration) { m.now = m.now.Add(d) }

// idle marks the member's registered terminal as safely wakeable.
func (m *monitorEnv) idle(member string) {
	m.t.Helper()
	st := m.sw.state()
	mem := st.Members[member]
	if mem == nil {
		m.t.Fatalf("member %s is not registered", member)
	}
	m.rt.Idle(mem.BlockID, mem.PID)
}

func (m *monitorEnv) deliveries(member string) []*board.Delivery {
	return m.sw.state().MemberDeliveries(member)
}

func taskOf(t *testing.T, st *board.State, id string) *board.Task {
	t.Helper()
	task := st.Tasks[id]
	if task == nil {
		t.Fatalf("task %s is missing", id)
	}
	return task
}

func intString(n int64) string { return strconv.FormatInt(n, 10) }

func decodeEvent(t *testing.T, ev board.Event, v any) {
	t.Helper()
	if len(ev.Data) == 0 {
		t.Fatalf("event %d has no data", ev.ID)
	}
	if err := json.Unmarshal(ev.Data, v); err != nil {
		t.Fatalf("event %d data %s: %v", ev.ID, ev.Data, err)
	}
}
