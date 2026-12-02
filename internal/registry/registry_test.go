package registry

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const sampleYAML = `
schema_version: 1
agents:
  - id: droid-flash
    harness: droid
    model: custom:magpie/deepseek-flash
    args: [--auto, medium]
    tags: [fast, cheap]
    quota_group: droid-pool
    max_concurrent: 2
  - id: agy-review
    harness: agy
    model: gemini-3.8-flash-medium
    tags: [review, tests]
worker:
  candidates: [droid-flash]
  max_concurrent: 4
verifier:
  candidates: [agy-review]
  ratio: "1:2-4"
  max_concurrent: 2
quota_groups:
  droid-pool:
    max_concurrent: 3
rules:
  - 验收优先用与 worker 不同的模型
monitor:
  board_interval_sec: 3
  delivery_ack_timeout_sec: 90
limits:
  max_rework: 4
  max_handoffs: 1
  max_restarts: 0
summarizer:
  enabled: false
  trigger: {first_posts: 50, delta_posts: 20, delta_tokens: 20000}
`

func TestParseAndValidate(t *testing.T) {
	adaptersDir := filepath.Join("..", "..", "adapters")
	cfg, err := Parse([]byte(sampleYAML))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(adaptersDir); err != nil {
		t.Fatal(err)
	}
	if !cfg.InPool("worker", "droid-flash") || cfg.InPool("worker", "agy-review") {
		t.Fatalf("worker pool mismatch: %v", cfg.Candidates("worker"))
	}
	if !cfg.InPool("verifier", "agy-review") || cfg.InPool("verifier", "droid-flash") {
		t.Fatalf("verifier pool mismatch: %v", cfg.Candidates("verifier"))
	}
	if cfg.Limits.MaxRework == nil || *cfg.Limits.MaxRework != 4 || cfg.Limits.MaxRestarts == nil || *cfg.Limits.MaxRestarts != 0 {
		t.Fatalf("limits = %+v", cfg.Limits)
	}
	if cfg.QuotaGroupMaxConcurrent("droid-pool") != 3 {
		t.Fatalf("quota group cap = %d", cfg.QuotaGroupMaxConcurrent("droid-pool"))
	}
	expanded := ExpandArgs([]string{"--add-dir", "{swarm_dir}"}, "/repo/.swarm/s1")
	if !slices.Equal(expanded, []string{"--add-dir", "/repo/.swarm/s1"}) {
		t.Fatalf("expanded = %v", expanded)
	}
}

func TestOmittedPoolsUseAllAgents(t *testing.T) {
	cfg, err := Parse([]byte("schema_version: 1\nagents:\n  - id: a1\n    harness: droid\n  - id: a2\n    harness: agy\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(filepath.Join("..", "..", "adapters")); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"worker", "verifier"} {
		if !slices.Equal(cfg.Candidates(role), []string{"a1", "a2"}) {
			t.Fatalf("%s candidates = %v", role, cfg.Candidates(role))
		}
	}
}

func TestValidateRejectsInvalidConfigs(t *testing.T) {
	adaptersDir := filepath.Join("..", "..", "adapters")
	cases := map[string]string{
		"empty":           "",
		"bad_version":     "schema_version: 2\nagents:\n  - id: a\n    harness: droid\n",
		"unknown_field":   "schema_version: 1\nagents:\n  - id: a\n    harness: droid\n    modle: x\n",
		"no_agents":       "schema_version: 1\nagents: []\n",
		"dup_id":          "schema_version: 1\nagents:\n  - id: a\n    harness: droid\n  - id: a\n    harness: agy\n",
		"bad_adapter":     "schema_version: 1\nagents:\n  - id: a\n    harness: missing-harness\n",
		"unknown_pool":    "schema_version: 1\nagents:\n  - id: a\n    harness: droid\nworker:\n  candidates: [nope]\n",
		"dup_pool":        "schema_version: 1\nagents:\n  - id: a\n    harness: droid\nworker:\n  candidates: [a, a]\n",
		"neg_limit":       "schema_version: 1\nagents:\n  - id: a\n    harness: droid\nlimits:\n  max_rework: -1\n",
		"neg_monitor":     "schema_version: 1\nagents:\n  - id: a\n    harness: droid\nmonitor:\n  board_interval_sec: -2\n",
		"bad_quota_group": "schema_version: 1\nagents:\n  - id: a\n    harness: droid\n    quota_group: typo\n",
		"bad_summarizer":  "schema_version: 1\nagents:\n  - id: a\n    harness: droid\nsummarizer:\n  enabled: true\n  agent: missing\n",
		"two_docs":        "schema_version: 1\nagents:\n  - id: a\n    harness: droid\n---\nschema_version: 1\n",
	}
	for name, body := range cases {
		cfg, err := Parse([]byte(body))
		if err == nil {
			err = cfg.Validate(adaptersDir)
		}
		if err == nil {
			t.Errorf("%s: expected error", name)
		}
	}

	// An adapter without model_args/model_settings rejects agents setting model.
	customAdapters := t.TempDir()
	writeFile(t, filepath.Join(customAdapters, "nomodel", "adapter.yaml"), "harness: nomodel\nlaunch:\n  command: [nm]\n")
	writeFile(t, filepath.Join(customAdapters, "nolaunch", "adapter.yaml"), "harness: nolaunch\ncapabilities:\n  interactive: true\n")
	cfg, err := Parse([]byte("schema_version: 1\nagents:\n  - id: a\n    harness: nomodel\n    model: m1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(customAdapters); err == nil {
		t.Fatal("expected error when adapter does not support model")
	}
	cfg, err = Parse([]byte("schema_version: 1\nagents:\n  - id: a\n    harness: nolaunch\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(customAdapters); err == nil {
		t.Fatal("expected error when adapter has no launch.command")
	}
}

func TestDiscoverPrecedenceAndR5Warning(t *testing.T) {
	adaptersDir := filepath.Join("..", "..", "adapters")
	repo := t.TempDir()
	home := t.TempDir()

	// Neither file exists -> nil, nil.
	got, err := Discover("", repo, home, adaptersDir)
	if err != nil || got != nil {
		t.Fatalf("empty discover: got=%v err=%v", got, err)
	}

	// Global only.
	globalPath := writeFile(t, filepath.Join(home, ".swarm", "registry.yaml"), `
schema_version: 1
agents:
  - id: droid-global
    harness: droid
  - id: agy-global
    harness: agy
`)
	got, err = Discover("", repo, home, adaptersDir)
	if err != nil || got == nil || got.Source != globalPath || len(got.Warnings) != 0 {
		t.Fatalf("global discover: got=%+v err=%v", got, err)
	}

	// Repo replaces global completely and emits R5 warning listing missing global agents.
	repoPath := writeFile(t, filepath.Join(repo, ".swarm", "registry.yaml"), `
schema_version: 1
agents:
  - id: droid-global
    harness: droid
  - id: droid-repo
    harness: droid
`)
	got, err = Discover("", repo, home, adaptersDir)
	if err != nil || got == nil || got.Source != repoPath {
		t.Fatalf("repo discover: got=%+v err=%v", got, err)
	}
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "agy-global") || strings.Contains(got.Warnings[0], "droid-global") {
		t.Fatalf("R5 warning = %v", got.Warnings)
	}

	// Repo pointing to the same directory as home emits no false R5 warning.
	sameGot, err := Discover("", home, home, adaptersDir)
	if err != nil || sameGot == nil || len(sameGot.Warnings) != 0 {
		t.Fatalf("same dir discover: got=%+v err=%v", sameGot, err)
	}

	// Explicit --registry takes precedence with no replacement warning.
	explicitPath := writeFile(t, filepath.Join(t.TempDir(), "custom.yaml"), "schema_version: 1\nagents:\n  - id: agy-only\n    harness: agy\n")
	got, err = Discover(explicitPath, repo, home, adaptersDir)
	if err != nil || got == nil || got.Source != explicitPath || len(got.Warnings) != 0 {
		t.Fatalf("explicit discover: got=%+v err=%v", got, err)
	}

	// Snapshot round-trip.
	swarmDir := t.TempDir()
	if err := WriteSnapshot(swarmDir, got.Raw); err != nil {
		t.Fatal(err)
	}
	snap, ok, err := LoadSnapshot(swarmDir)
	if err != nil || !ok || len(snap.Agents) != 1 || snap.Agents[0].ID != "agy-only" {
		t.Fatalf("snapshot = %+v ok=%v err=%v", snap, ok, err)
	}
}
