package adapter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLoadRepositoryAdapters(t *testing.T) {
	dir := filepath.Join("..", "..", "adapters")
	for harness, want := range map[string][]string{
		"droid":  {"droid", "--auto", "low"},
		"codex":  {"codex"},
		"agy":    {"agy", "--mode", "accept-edits"},
		"claude": {"claude", "--permission-mode", "acceptEdits"},
	} {
		a, err := Load(dir, harness)
		if err != nil {
			t.Fatal(err)
		}
		if !a.Launch.KeepOpen || !slices.Equal(a.Launch.Command, want) {
			t.Fatalf("%s: %+v", harness, a.Launch)
		}
		if !a.SupportsModel() {
			t.Fatalf("%s: expected model support", harness)
		}
	}

	agy, err := Load(dir, "agy")
	if err != nil {
		t.Fatal(err)
	}
	args, raw, err := agy.ModelLaunch("gemini-3.8-flash-medium", "")
	if err != nil || raw != nil || !slices.Equal(args, []string{"--model", "gemini-3.8-flash-medium"}) {
		t.Fatalf("agy ModelLaunch: args=%v raw=%q err=%v", args, raw, err)
	}

	codex, err := Load(dir, "codex")
	if err != nil {
		t.Fatal(err)
	}
	args, raw, err = codex.ModelLaunch("gpt-5.6", "")
	if err != nil || raw != nil || !slices.Equal(args, []string{"-m", "gpt-5.6"}) {
		t.Fatalf("codex ModelLaunch: args=%v raw=%q err=%v", args, raw, err)
	}

	claude, err := Load(dir, "claude")
	if err != nil {
		t.Fatal(err)
	}
	args, raw, err = claude.ModelLaunch("sonnet", "")
	if err != nil || raw != nil || !slices.Equal(args, []string{"--model", "sonnet"}) {
		t.Fatalf("claude ModelLaunch: args=%v raw=%q err=%v", args, raw, err)
	}

	droid, err := Load(dir, "droid")
	if err != nil {
		t.Fatal(err)
	}
	args, raw, err = droid.ModelLaunch(`custom:foo/"bar"`, "/tmp/s.json")
	if err != nil || !slices.Equal(args, []string{"--settings", "/tmp/s.json"}) {
		t.Fatalf("droid ModelLaunch: args=%v err=%v", args, err)
	}
	var parsed struct {
		SessionDefaultSettings struct {
			Model string `json:"model"`
		} `json:"sessionDefaultSettings"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.SessionDefaultSettings.Model != `custom:foo/"bar"` {
		t.Fatalf("droid settings JSON %q: %v", raw, err)
	}
}

func TestCapabilitiesAndNullVersion(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `harness: a
tested_version: null
launch:
  command: [a]
capabilities:
  interactive: true
  structured_status: osc7501
  safe_submit: unknown
  future: 3
`
	if err := os.WriteFile(filepath.Join(dir, "a", "adapter.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := Load(dir, "a")
	if err != nil {
		t.Fatal(err)
	}
	if a.TestedVersion != "" {
		t.Fatalf("tested_version null decoded as %q", a.TestedVersion)
	}
	wantValues := []string{"future=3", "interactive=true", "safe_submit=unknown", "structured_status=osc7501"}
	if got := a.CapabilityValues(); !slices.Equal(got, wantValues) {
		t.Fatalf("CapabilityValues = %v, want %v", got, wantValues)
	}
	if got := a.UnknownCapabilities(); !slices.Equal(got, []string{"safe_submit"}) {
		t.Fatalf("UnknownCapabilities = %v", got)
	}
}

func TestInspectAllowsMissingLaunchCommand(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `harness: stub
tested_version: null
capabilities:
  interactive: true
  safe_submit: unknown
`
	if err := os.WriteFile(filepath.Join(dir, "stub", "adapter.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, "stub"); err == nil {
		t.Fatal("Load must reject an adapter without launch.command")
	}
	a, err := Inspect(dir, "stub")
	if err != nil {
		t.Fatal(err)
	}
	if a.LaunchConfigured() {
		t.Fatal("LaunchConfigured = true without launch.command")
	}
	if got := a.CapabilityValues(); !slices.Equal(got, []string{"interactive=true", "safe_submit=unknown"}) {
		t.Fatalf("CapabilityValues = %v", got)
	}
}

func TestInspectRejectsStructuralErrors(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "adapter.yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("mismatch", "harness: other\nlaunch:\n  command: [other]\n")
	write("badargs", "harness: badargs\nlaunch:\n  command: [x]\n  model_args: [--m]\n")
	write("broken", "harness: [broken\n")
	for _, name := range []string{"mismatch", "badargs", "broken"} {
		if _, err := Inspect(dir, name); err == nil {
			t.Fatalf("%s: expected Inspect to reject", name)
		}
	}
}

func TestRateLimitPatterns(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `harness: a
launch:
  command: [a]
rate_limit:
  patterns: ['\b429\b', 'rate limit exceeded']
  auth_patterns: ['invalid api key', 'not logged in']
`
	if err := os.WriteFile(filepath.Join(dir, "a", "adapter.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := Load(dir, "a")
	if err != nil {
		t.Fatal(err)
	}
	if a.RateLimit.Empty() {
		t.Fatal("declared patterns were dropped")
	}
	for text, want := range map[string]RateLimitKind{
		"error: 429 Too Many Requests":           RateLimitExceeded,
		"rate limit exceeded, retry in 30s":      RateLimitExceeded,
		"invalid api key":                        RateLimitAuth,
		"you are not logged in":                  RateLimitAuth,
		"command failed: exit status 1":          RateLimitNone,
		"rate limit exceeded; invalid api key":   RateLimitExceeded, // quota wins
		"token expired but the request went out": RateLimitNone,
	} {
		if got := a.ClassifyRateLimit(text).Kind; got != want {
			t.Fatalf("ClassifyRateLimit(%q) = %v, want %v", text, got, want)
		}
	}

	// The shipped adapters stay conservative until their output is measured.
	repo := filepath.Join("..", "..", "adapters")
	for _, harness := range []string{"droid", "codex", "agy", "claude"} {
		ad, err := Inspect(repo, harness)
		if err != nil {
			t.Fatalf("%s: %v", harness, err)
		}
		if !ad.RateLimit.Empty() {
			t.Fatalf("%s declares unmeasured rate_limit patterns: %+v", harness, ad.RateLimit)
		}
	}
}

func TestLoadRejectsBadRateLimitPattern(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "bad"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `harness: bad
launch:
  command: [bad]
rate_limit:
  patterns: ['(unclosed']
`
	if err := os.WriteFile(filepath.Join(dir, "bad", "adapter.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, "bad"); err == nil {
		t.Fatal("Load must reject an invalid rate_limit pattern")
	}
}

func TestLoadRejects(t *testing.T) {
	dir := t.TempDir()
	writeAdapter := func(name, body string) {
		os.MkdirAll(filepath.Join(dir, name), 0o755)
		os.WriteFile(filepath.Join(dir, name, "adapter.yaml"), []byte(body), 0o644)
	}
	writeAdapter("x", "harness: y\nlaunch:\n  command: [y]\n")
	writeAdapter("both", "harness: both\nlaunch:\n  command: [b]\n  model_args: [--m, '{model}']\n  model_settings:\n    flag: --s\n    template: '{\"m\":{{model_json}}}'\n")
	writeAdapter("noplaceholder", "harness: noplaceholder\nlaunch:\n  command: [n]\n  model_args: [--m]\n")
	writeAdapter("badjson", "harness: badjson\nlaunch:\n  command: [n]\n  model_settings:\n    flag: --s\n    template: '{broken: {{model_json}}'\n")
	writeAdapter("badswarmdir", "harness: badswarmdir\nlaunch:\n  command: [n]\n  swarm_dir_args: [--add-dir]\n")
	writeAdapter("badreset", "harness: badreset\nlaunch:\n  command: [n]\ncontrol:\n  reset_command: \"/clear\\nextra\"\n")
	writeAdapter("badkey", "harness: badkey\nlaunch:\n  command: [n]\ncontrol:\n  interrupt_keys: [\"escape bad\"]\n")
	for _, name := range []string{"x", "../x", "missing", "both", "noplaceholder", "badjson", "badswarmdir", "badreset", "badkey"} {
		if _, err := Load(dir, name); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

func TestRepositoryControlDeclarations(t *testing.T) {
	dir := filepath.Join("..", "..", "adapters")
	want := map[string]Control{
		"claude": {ResetCommand: "/clear", InterruptKeys: []string{"escape", "ctrl+u"}},
		"droid":  {ResetCommand: "/new", InterruptKeys: []string{"escape"}},
		"agy":    {ResetCommand: "/clear", InterruptKeys: []string{"escape"}},
		"codex":  {ResetCommand: "/clear", InterruptKeys: []string{"escape"}},
	}
	for harness, wantCtrl := range want {
		ad, err := Load(dir, harness)
		if err != nil {
			t.Fatalf("%s: %v", harness, err)
		}
		if ad.Control.ResetCommand != wantCtrl.ResetCommand || !slices.Equal(ad.Control.InterruptKeys, wantCtrl.InterruptKeys) {
			t.Fatalf("%s Control = %+v, want %+v", harness, ad.Control, wantCtrl)
		}
	}
}

func TestSwarmDirLaunch(t *testing.T) {
	dir := filepath.Join("..", "..", "adapters")
	for _, harness := range []string{"agy", "codex", "claude"} {
		ad, err := Load(dir, harness)
		if err != nil {
			t.Fatal(err)
		}
		if got := ad.SwarmDirLaunch("/repo/.swarm/s1"); !slices.Equal(got, []string{"--add-dir", "/repo/.swarm/s1"}) {
			t.Fatalf("%s SwarmDirLaunch = %v", harness, got)
		}
	}
	droid, err := Load(dir, "droid")
	if err != nil {
		t.Fatal(err)
	}
	if got := droid.SwarmDirLaunch("/repo/.swarm/s1"); len(got) != 0 {
		t.Fatalf("droid SwarmDirLaunch = %v, want empty", got)
	}
}
