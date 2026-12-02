package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const doctorRexScript = `#!/bin/sh
if [ "$1" = "ls" ] && [ "$2" = "--json" ]; then
  printf '{"sessions":[]}\n'
  exit 0
fi
printf 'unexpected rex arguments: %s\n' "$*" >&2
exit 1
`

const doctorAdapterOK = `harness: droid
tested_version: "1.0"
launch:
  keep_open: true
  command: [harness-ok]
  permission_policy: auto-low
capabilities:
  interactive: true
  structured_status: osc7501
  safe_submit: two_step
`

const doctorRegistryOK = `schema_version: 1
agents:
  - id: droid-a
    harness: droid
`

type doctorFixture struct {
	repo     string
	home     string
	bin      string
	adapters string
	registry string
	rex      string
	env      env
}

func writeExecutable(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := write(t, dir, name, content)
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func newDoctorFixture(t *testing.T) *doctorFixture {
	t.Helper()
	f := &doctorFixture{
		repo:     newRepo(t),
		home:     t.TempDir(),
		bin:      t.TempDir(),
		adapters: t.TempDir(),
	}
	f.rex = writeExecutable(t, f.bin, "rex", doctorRexScript)
	writeExecutable(t, f.bin, "harness-ok", "#!/bin/sh\nexit 0\n")
	write(t, f.adapters, "droid/adapter.yaml", doctorAdapterOK)
	f.registry = write(t, t.TempDir(), "registry.yaml", doctorRegistryOK)
	f.env = env{
		"HOME":           f.home,
		"SWARM_ADAPTERS": f.adapters,
		"SWARM_REX_BIN":  f.rex,
		"PATH":           f.bin + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
	return f
}

type doctorJSON struct {
	OK     bool `json:"ok"`
	Checks []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Detail string `json:"detail"`
	} `json:"checks"`
}

func runDoctorJSON(t *testing.T, f *doctorFixture, args ...string) (int, doctorJSON, string) {
	t.Helper()
	code, out, eout := swarm(t, f.env, append([]string{"--json", "doctor"}, args...)...)
	var res doctorJSON
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("doctor --json is not one JSON document: %v\nout=%s\nerr=%s", err, out, eout)
	}
	return code, res, out
}

func checkByName(t *testing.T, res doctorJSON, name string) (status, detail string) {
	t.Helper()
	for _, ch := range res.Checks {
		if ch.Name == name {
			return ch.Status, ch.Detail
		}
	}
	t.Fatalf("doctor output has no %q check: %+v", name, res.Checks)
	return "", ""
}

func doctorArgs(f *doctorFixture) []string {
	return []string{"--repo", f.repo, "--registry", f.registry}
}

func TestDoctorAllNormal(t *testing.T) {
	f := newDoctorFixture(t)
	board := filepath.Join(t.TempDir(), "board")
	f.env["SWARM_DIR"] = board
	before := treeState(t, f.repo)

	code, out, eout := swarm(t, f.env, "doctor", "--repo", f.repo, "--registry", f.registry)
	if code != 0 {
		t.Fatalf("doctor exit %d, want 0\nout=%s\nerr=%s", code, out, eout)
	}
	if !strings.Contains(out, "doctor: 4 check(s), 0 warning(s), 0 failure(s)") {
		t.Fatalf("doctor summary missing:\n%s", out)
	}
	for _, want := range []string{"git", "rex", "adapter/droid", "registry"} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor table missing %q:\n%s", want, out)
		}
	}

	code, res, _ := runDoctorJSON(t, f, doctorArgs(f)...)
	if code != 0 || !res.OK || len(res.Checks) != 4 {
		t.Fatalf("doctor JSON: code=%d ok=%v checks=%+v", code, res.OK, res.Checks)
	}
	for _, name := range []string{"git", "rex", "adapter/droid", "registry"} {
		if status, _ := checkByName(t, res, name); status != doctorOK {
			t.Fatalf("%s status = %s, want ok", name, status)
		}
	}

	// doctor is read-only: the worktree, its .git and the board directory must
	// be exactly as before.
	if after := treeState(t, f.repo); !equalTree(before, after) {
		t.Fatalf("doctor changed the repository\nbefore=%v\nafter=%v", before, after)
	}
	if _, err := os.Stat(board); !os.IsNotExist(err) {
		t.Fatalf("doctor created the board directory %s", board)
	}
}

func TestDoctorRexUnavailable(t *testing.T) {
	f := newDoctorFixture(t)
	f.env["SWARM_REX_BIN"] = filepath.Join(t.TempDir(), "missing-rex")

	code, res, _ := runDoctorJSON(t, f, doctorArgs(f)...)
	if code != 7 || res.OK {
		t.Fatalf("rex unavailable: code=%d ok=%v, want exit 7 and ok=false", code, res.OK)
	}
	status, detail := checkByName(t, res, "rex")
	if status != doctorFail || !strings.Contains(detail, "not executable") {
		t.Fatalf("rex check = %s %q", status, detail)
	}
	for _, name := range []string{"git", "adapter/droid", "registry"} {
		if status, _ := checkByName(t, res, name); status != doctorOK {
			t.Fatalf("%s status = %s, want ok", name, status)
		}
	}
}

func TestDoctorRexProbeFails(t *testing.T) {
	for name, script := range map[string]string{
		"nonzero-exit": "#!/bin/sh\nexit 3\n",
		"bad-json":     "#!/bin/sh\nprintf 'not json\\n'\n",
		"no-sessions":  "#!/bin/sh\nprintf '{}\\n'\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newDoctorFixture(t)
			f.env["SWARM_REX_BIN"] = writeExecutable(t, f.bin, "rex-"+name, script)

			code, res, _ := runDoctorJSON(t, f, doctorArgs(f)...)
			if code != 7 || res.OK {
				t.Fatalf("rex probe %s: code=%d ok=%v, want exit 7 and ok=false", name, code, res.OK)
			}
			if status, _ := checkByName(t, res, "rex"); status != doctorFail {
				t.Fatalf("rex status = %s, want fail", status)
			}
		})
	}
}

func TestDoctorHarnessMissingWarns(t *testing.T) {
	f := newDoctorFixture(t)
	write(t, f.adapters, "droid/adapter.yaml", `harness: droid
launch:
  command: [swarm-doctor-missing-harness]
capabilities:
  interactive: true
`)

	code, res, _ := runDoctorJSON(t, f, doctorArgs(f)...)
	if code != 0 || !res.OK {
		t.Fatalf("missing harness: code=%d ok=%v, want exit 0 and ok=true", code, res.OK)
	}
	status, detail := checkByName(t, res, "adapter/droid")
	if status != doctorWarn || !strings.Contains(detail, "harness executable not found in PATH") {
		t.Fatalf("adapter check = %s %q", status, detail)
	}
}

func TestDoctorUnknownCapabilityWarns(t *testing.T) {
	f := newDoctorFixture(t)
	write(t, f.adapters, "droid/adapter.yaml", `harness: droid
launch:
  command: [harness-ok]
capabilities:
  interactive: true
  safe_submit: unknown
  structured_status: unknown
`)

	code, res, _ := runDoctorJSON(t, f, doctorArgs(f)...)
	if code != 0 || !res.OK {
		t.Fatalf("unknown capability: code=%d ok=%v, want exit 0 and ok=true", code, res.OK)
	}
	status, detail := checkByName(t, res, "adapter/droid")
	if status != doctorWarn {
		t.Fatalf("adapter status = %s, want warn", status)
	}
	if !strings.Contains(detail, "capabilities: interactive=true, safe_submit=unknown, structured_status=unknown") ||
		!strings.Contains(detail, "unknown: safe_submit, structured_status") {
		t.Fatalf("adapter detail does not report capabilities and unknowns: %q", detail)
	}
}

func TestDoctorBrokenAdapterFails(t *testing.T) {
	for name, body := range map[string]string{
		"corrupt":          "harness: [broken\n",
		"harness-mismatch": "harness: other\nlaunch:\n  command: [harness-ok]\n",
		"bad-model-args":   "harness: broken\nlaunch:\n  command: [harness-ok]\n  model_args: [--m]\n",
		"both-model-modes": "harness: broken\nlaunch:\n  command: [harness-ok]\n  model_args: [--m, '{model}']\n  model_settings:\n    flag: --s\n    template: '{\"m\":{{model_json}}}'\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newDoctorFixture(t)
			write(t, f.adapters, "broken/adapter.yaml", body)

			code, res, _ := runDoctorJSON(t, f, doctorArgs(f)...)
			if code != 7 || res.OK {
				t.Fatalf("broken adapter: code=%d ok=%v, want exit 7 and ok=false", code, res.OK)
			}
			if status, _ := checkByName(t, res, "adapter/broken"); status != doctorFail {
				t.Fatalf("adapter/broken status = %s, want fail", status)
			}
		})
	}
}

func TestDoctorAdapterWithoutLaunchWarns(t *testing.T) {
	f := newDoctorFixture(t)
	write(t, f.adapters, "stub/adapter.yaml", `harness: stub
tested_version: null
capabilities:
  interactive: true
  structured_status: unknown
`)

	code, res, _ := runDoctorJSON(t, f, doctorArgs(f)...)
	if code != 0 || !res.OK {
		t.Fatalf("adapter without launch: code=%d ok=%v, want exit 0 and ok=true", code, res.OK)
	}
	status, detail := checkByName(t, res, "adapter/stub")
	if status != doctorWarn {
		t.Fatalf("adapter/stub status = %s, want warn", status)
	}
	for _, want := range []string{"capabilities: interactive=true, structured_status=unknown", "unknown: structured_status", "launch command not configured"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("adapter/stub detail %q missing %q", detail, want)
		}
	}
}

func TestDoctorRepositoryAdaptersHaveNoFailures(t *testing.T) {
	f := newDoctorFixture(t)
	f.env["SWARM_ADAPTERS"] = filepath.Join("..", "..", "adapters")

	code, res, _ := runDoctorJSON(t, f, doctorArgs(f)...)
	if code != 0 || !res.OK {
		t.Fatalf("repository adapters: code=%d ok=%v, want exit 0 and ok=true", code, res.OK)
	}
	for _, ch := range res.Checks {
		if ch.Status == doctorFail {
			t.Fatalf("repository adapter check failed: %s: %s", ch.Name, ch.Detail)
		}
	}
	status, detail := checkByName(t, res, "adapter/claude")
	if status != doctorWarn ||
		!strings.Contains(detail, "tested 2.1.326") ||
		!strings.Contains(detail, "policy acceptEdits") ||
		!strings.Contains(detail, "interactive=true") ||
		!strings.Contains(detail, "context_reset=slash") ||
		!strings.Contains(detail, "soft_interrupt=escape") ||
		!strings.Contains(detail, "unknown:") ||
		strings.Contains(detail, "launch command not configured") {
		t.Fatalf("adapter/claude = %s %q", status, detail)
	}
}

func TestDoctorInvalidRegistryFails(t *testing.T) {
	for name, body := range map[string]string{
		"schema": "schema_version: 99\nagents:\n  - id: a\n    harness: droid\n",
		"yaml":   "schema_version: [\n",
		"missing-adapter": `schema_version: 1
agents:
  - id: ghost
    harness: ghost-harness
`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newDoctorFixture(t)
			f.registry = write(t, t.TempDir(), "bad-registry.yaml", body)

			code, res, _ := runDoctorJSON(t, f, doctorArgs(f)...)
			if code != 7 || res.OK {
				t.Fatalf("invalid registry: code=%d ok=%v, want exit 7 and ok=false", code, res.OK)
			}
			if status, _ := checkByName(t, res, "registry"); status != doctorFail {
				t.Fatalf("registry status = %s, want fail", status)
			}
		})
	}
}

func TestDoctorRegistryDiscovery(t *testing.T) {
	f := newDoctorFixture(t)
	write(t, f.repo, ".swarm/registry.yaml", doctorRegistryOK)
	gitIn(t, f.repo, "add", ".swarm/registry.yaml")
	gitIn(t, f.repo, "commit", "-q", "-m", "registry")

	code, res, _ := runDoctorJSON(t, f, "--repo", f.repo)
	if code != 0 || !res.OK {
		t.Fatalf("discovered registry: code=%d ok=%v, want 0/true", code, res.OK)
	}
	status, detail := checkByName(t, res, "registry")
	if status != doctorOK || !strings.Contains(detail, filepath.Join(".swarm", "registry.yaml")) || !strings.Contains(detail, "1 agent(s)") {
		t.Fatalf("registry check = %s %q", status, detail)
	}
	if status, _ := checkByName(t, res, "git"); status != doctorOK {
		t.Fatalf("git status = %s, want ok on a clean repo", status)
	}
}

func TestDoctorNoRegistryWarns(t *testing.T) {
	f := newDoctorFixture(t)
	code, res, _ := runDoctorJSON(t, f, "--repo", f.repo)
	if code != 0 || !res.OK {
		t.Fatalf("no registry: code=%d ok=%v, want 0/true", code, res.OK)
	}
	if status, detail := checkByName(t, res, "registry"); status != doctorWarn || !strings.Contains(detail, "no registry found") {
		t.Fatalf("registry check = %s %q", status, detail)
	}
}

func TestDoctorDirtyRepoWarns(t *testing.T) {
	f := newDoctorFixture(t)
	write(t, f.repo, "src/a.go", "package src\n// modified\n")

	code, res, _ := runDoctorJSON(t, f, doctorArgs(f)...)
	if code != 0 || !res.OK {
		t.Fatalf("dirty repo: code=%d ok=%v, want 0/true", code, res.OK)
	}
	if status, detail := checkByName(t, res, "git"); status != doctorWarn || !strings.Contains(detail, "1 uncommitted or untracked path(s)") {
		t.Fatalf("git check = %s %q", status, detail)
	}
}

func TestDoctorNonGitRepoFails(t *testing.T) {
	f := newDoctorFixture(t)
	code, res, _ := runDoctorJSON(t, f, "--repo", t.TempDir(), "--registry", f.registry)
	if code != 7 || res.OK {
		t.Fatalf("non-git repo: code=%d ok=%v, want exit 7 and ok=false", code, res.OK)
	}
	if status, _ := checkByName(t, res, "git"); status != doctorFail {
		t.Fatalf("git status = %s, want fail", status)
	}
}

// treeState maps every regular file under dir to its mode and content hash.
func treeState(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[rel+"/"] = "dir"
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			out[rel] = "link:" + target
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		out[rel] = info.Mode().String() + ":" + hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func equalTree(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
