// Package registry loads, validates and snapshots swarm agent registries
// (§3, R5). A repository registry (.swarm/registry.yaml) replaces the global
// registry (~/.swarm/registry.yaml) completely instead of merging.
package registry

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"rex-swarm/internal/adapter"
	"rex-swarm/internal/board"
	"rex-swarm/internal/task"
)

const (
	SchemaVersion = 1
	SnapshotFile  = "registry.snapshot.yaml"
)

type Config struct {
	SchemaVersion int                   `yaml:"schema_version" json:"schema_version"`
	Agents        []Agent               `yaml:"agents" json:"agents"`
	Worker        Pool                  `yaml:"worker,omitempty" json:"worker,omitempty"`
	Verifier      Pool                  `yaml:"verifier,omitempty" json:"verifier,omitempty"`
	QuotaGroups   map[string]QuotaGroup `yaml:"quota_groups,omitempty" json:"quota_groups,omitempty"`
	Rules         []string              `yaml:"rules,omitempty" json:"rules,omitempty"`
	Monitor       MonitorConfig         `yaml:"monitor,omitempty" json:"monitor,omitempty"`
	Limits        LimitsConfig          `yaml:"limits,omitempty" json:"limits,omitempty"`
	Summarizer    SummarizerConfig      `yaml:"summarizer,omitempty" json:"summarizer,omitempty"`
}

type Agent struct {
	ID            string   `yaml:"id" json:"id"`
	Harness       string   `yaml:"harness" json:"harness"`
	Model         string   `yaml:"model,omitempty" json:"model,omitempty"`
	Args          []string `yaml:"args,omitempty" json:"args,omitempty"`
	Tags          []string `yaml:"tags,omitempty" json:"tags,omitempty"`
	QuotaGroup    string   `yaml:"quota_group,omitempty" json:"quota_group,omitempty"`
	MaxConcurrent int      `yaml:"max_concurrent,omitempty" json:"max_concurrent,omitempty"`
}

type Pool struct {
	Candidates    []string `yaml:"candidates,omitempty" json:"candidates,omitempty"`
	MaxConcurrent int      `yaml:"max_concurrent,omitempty" json:"max_concurrent,omitempty"`
	Ratio         string   `yaml:"ratio,omitempty" json:"ratio,omitempty"`
}

type QuotaGroup struct {
	MaxConcurrent int `yaml:"max_concurrent,omitempty" json:"max_concurrent,omitempty"`
}

type MonitorConfig struct {
	BoardIntervalSec      int `yaml:"board_interval_sec,omitempty" json:"board_interval_sec,omitempty"`
	RexIntervalSec        int `yaml:"rex_interval_sec,omitempty" json:"rex_interval_sec,omitempty"`
	HealthIntervalSec     int `yaml:"health_interval_sec,omitempty" json:"health_interval_sec,omitempty"`
	StallAfterSec         int `yaml:"stall_after_sec,omitempty" json:"stall_after_sec,omitempty"`
	DeliveryAckTimeoutSec int `yaml:"delivery_ack_timeout_sec,omitempty" json:"delivery_ack_timeout_sec,omitempty"`
}

type LimitsConfig struct {
	MaxRework   *int `yaml:"max_rework,omitempty" json:"max_rework,omitempty"`
	MaxHandoffs *int `yaml:"max_handoffs,omitempty" json:"max_handoffs,omitempty"`
	MaxRestarts *int `yaml:"max_restarts,omitempty" json:"max_restarts,omitempty"`
}

type SummarizerTrigger struct {
	FirstPosts  int `yaml:"first_posts,omitempty" json:"first_posts,omitempty"`
	DeltaPosts  int `yaml:"delta_posts,omitempty" json:"delta_posts,omitempty"`
	DeltaTokens int `yaml:"delta_tokens,omitempty" json:"delta_tokens,omitempty"`
}

type SummarizerConfig struct {
	Enabled bool              `yaml:"enabled" json:"enabled"`
	Agent   string            `yaml:"agent,omitempty" json:"agent,omitempty"`
	Trigger SummarizerTrigger `yaml:"trigger,omitempty" json:"trigger,omitempty"`
}

// Loaded holds a validated registry together with its source path, raw bytes
// for snapshotting, and any non-fatal warnings (such as R5 replacement).
type Loaded struct {
	Config   *Config
	Raw      []byte
	Source   string
	Warnings []string
}

// Parse decodes raw YAML strictly, rejecting unknown fields.
func Parse(raw []byte) (*Config, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("registry file is empty")
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse registry: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("registry must contain a single YAML document")
	}
	return &cfg, nil
}

// Validate checks structural invariants and, when adaptersDir is non-empty,
// confirms every referenced harness adapter exists and supports configured
// model selection.
func (c *Config) Validate(adaptersDir string) error {
	if c.SchemaVersion != SchemaVersion {
		return fmt.Errorf("registry schema_version must be %d, got %d", SchemaVersion, c.SchemaVersion)
	}
	if len(c.Agents) == 0 {
		return fmt.Errorf("registry must define at least one agent")
	}
	seen := make(map[string]struct{}, len(c.Agents))
	loadedAdapters := map[string]*adapter.Adapter{}
	for _, a := range c.Agents {
		if !task.ValidID(a.ID) {
			return fmt.Errorf("invalid agent id %q", a.ID)
		}
		if _, dup := seen[a.ID]; dup {
			return fmt.Errorf("duplicate agent id %q", a.ID)
		}
		seen[a.ID] = struct{}{}
		if !task.ValidID(a.Harness) {
			return fmt.Errorf("agent %s has invalid harness %q", a.ID, a.Harness)
		}
		if a.MaxConcurrent < 0 {
			return fmt.Errorf("agent %s max_concurrent must not be negative", a.ID)
		}
		if adaptersDir != "" {
			ad, ok := loadedAdapters[a.Harness]
			if !ok {
				var err error
				ad, err = adapter.Load(adaptersDir, a.Harness)
				if err != nil {
					return fmt.Errorf("agent %s: %w", a.ID, err)
				}
				loadedAdapters[a.Harness] = ad
			}
			if a.Model != "" && !ad.SupportsModel() {
				return fmt.Errorf("agent %s sets model %q, but harness %s adapter does not support model selection", a.ID, a.Model, a.Harness)
			}
		}
	}
	for name, pool := range map[string]Pool{"worker": c.Worker, "verifier": c.Verifier} {
		if pool.MaxConcurrent < 0 {
			return fmt.Errorf("%s.max_concurrent must not be negative", name)
		}
		poolSeen := make(map[string]struct{}, len(pool.Candidates))
		for _, id := range pool.Candidates {
			if _, ok := seen[id]; !ok {
				return fmt.Errorf("%s.candidates references unknown agent %q", name, id)
			}
			if _, dup := poolSeen[id]; dup {
				return fmt.Errorf("%s.candidates lists %q more than once", name, id)
			}
			poolSeen[id] = struct{}{}
		}
	}
	for group, qg := range c.QuotaGroups {
		if strings.TrimSpace(group) == "" {
			return fmt.Errorf("quota_groups contains an empty group name")
		}
		if qg.MaxConcurrent < 0 {
			return fmt.Errorf("quota_groups.%s.max_concurrent must not be negative", group)
		}
	}
	for _, a := range c.Agents {
		if a.QuotaGroup != "" {
			if _, ok := c.QuotaGroups[a.QuotaGroup]; !ok {
				return fmt.Errorf("agent %s references unknown quota_group %q (declare it under quota_groups)", a.ID, a.QuotaGroup)
			}
		}
	}
	for name, v := range map[string]int{
		"monitor.board_interval_sec":       c.Monitor.BoardIntervalSec,
		"monitor.rex_interval_sec":         c.Monitor.RexIntervalSec,
		"monitor.health_interval_sec":      c.Monitor.HealthIntervalSec,
		"monitor.stall_after_sec":          c.Monitor.StallAfterSec,
		"monitor.delivery_ack_timeout_sec": c.Monitor.DeliveryAckTimeoutSec,
		"summarizer.trigger.first_posts":   c.Summarizer.Trigger.FirstPosts,
		"summarizer.trigger.delta_posts":   c.Summarizer.Trigger.DeltaPosts,
		"summarizer.trigger.delta_tokens":  c.Summarizer.Trigger.DeltaTokens,
	} {
		if v < 0 {
			return fmt.Errorf("%s must not be negative", name)
		}
	}
	for name, p := range map[string]*int{
		"limits.max_rework":   c.Limits.MaxRework,
		"limits.max_handoffs": c.Limits.MaxHandoffs,
		"limits.max_restarts": c.Limits.MaxRestarts,
	} {
		if p != nil && *p < 0 {
			return fmt.Errorf("%s must not be negative", name)
		}
	}
	if c.Summarizer.Enabled {
		if c.Summarizer.Agent == "" {
			return fmt.Errorf("summarizer.agent is required when summarizer is enabled")
		}
		if _, ok := seen[c.Summarizer.Agent]; !ok {
			return fmt.Errorf("summarizer.agent references unknown agent %q", c.Summarizer.Agent)
		}
	}
	return nil
}

// AgentByID returns the agent entry matching id.
func (c *Config) AgentByID(id string) (*Agent, bool) {
	for i := range c.Agents {
		if c.Agents[i].ID == id {
			return &c.Agents[i], true
		}
	}
	return nil, false
}

// Candidates returns the allowed agent IDs for role. When a role omits
// candidates, all registered agents are eligible (§3.1).
func (c *Config) Candidates(role string) []string {
	var pool []string
	switch role {
	case board.RoleWorker:
		pool = c.Worker.Candidates
	case board.RoleVerifier:
		pool = c.Verifier.Candidates
	}
	if len(pool) > 0 {
		return slices.Clone(pool)
	}
	all := make([]string, len(c.Agents))
	for i, a := range c.Agents {
		all[i] = a.ID
	}
	return all
}

// InPool reports whether agentID is allowed for role without an override.
func (c *Config) InPool(role, agentID string) bool {
	return slices.Contains(c.Candidates(role), agentID)
}

// PoolMaxConcurrent returns the configured concurrency cap for role (0 means unlimited).
func (c *Config) PoolMaxConcurrent(role string) int {
	switch role {
	case board.RoleWorker:
		return c.Worker.MaxConcurrent
	case board.RoleVerifier:
		return c.Verifier.MaxConcurrent
	default:
		return 0
	}
}

// QuotaGroupMaxConcurrent returns the concurrency cap for group (0 means unlimited).
func (c *Config) QuotaGroupMaxConcurrent(group string) int {
	if group == "" {
		return 0
	}
	return c.QuotaGroups[group].MaxConcurrent
}

// ExpandArgs replaces {swarm_dir} placeholders in agent launch arguments.
func ExpandArgs(args []string, swarmDir string) []string {
	if len(args) == 0 {
		return nil
	}
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = strings.ReplaceAll(a, "{swarm_dir}", swarmDir)
	}
	return out
}

func statIfExists(path string) (os.FileInfo, bool, error) {
	if path == "" {
		return nil, false, nil
	}
	info, err := os.Stat(path)
	if err == nil {
		return info, true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return nil, false, err
}

func loadFile(path, adaptersDir string) (*Loaded, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read registry %s: %w", path, err)
	}
	cfg, err := Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.Validate(adaptersDir); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &Loaded{Config: cfg, Raw: raw, Source: path}, nil
}

// Discover resolves the active registry according to §3.1:
// explicit --registry > <repo>/.swarm/registry.yaml > <home>/.swarm/registry.yaml.
// It returns (nil, nil) when explicit is empty and neither default file exists.
func Discover(explicit, repoDir, homeDir, adaptersDir string) (*Loaded, error) {
	if explicit != "" {
		return loadFile(explicit, adaptersDir)
	}
	repoPath := ""
	if repoDir != "" {
		repoPath = filepath.Join(repoDir, ".swarm", "registry.yaml")
	}
	globalPath := ""
	if homeDir != "" {
		globalPath = filepath.Join(homeDir, ".swarm", "registry.yaml")
	}
	repoInfo, hasRepo, err := statIfExists(repoPath)
	if err != nil {
		return nil, err
	}
	if hasRepo {
		loaded, err := loadFile(repoPath, adaptersDir)
		if err != nil {
			return nil, err
		}
		// Best-effort check for global registry so an unrelated ~/.swarm stat
		// error never blocks a valid repo registry, and SameFile avoids false
		// warnings when repoDir and homeDir refer to the same directory.
		if globalInfo, hasGlobal, err := statIfExists(globalPath); err == nil && hasGlobal && !os.SameFile(repoInfo, globalInfo) {
			loaded.Warnings = append(loaded.Warnings, replacementWarning(repoPath, globalPath, loaded.Config))
		}
		return loaded, nil
	}
	_, hasGlobal, err := statIfExists(globalPath)
	if err != nil {
		return nil, err
	}
	if !hasGlobal {
		return nil, nil
	}
	return loadFile(globalPath, adaptersDir)
}

func replacementWarning(repoPath, globalPath string, repoCfg *Config) string {
	base := fmt.Sprintf("repo registry %s replaces global registry %s completely (not merged)", repoPath, globalPath)
	raw, err := os.ReadFile(globalPath)
	if err != nil {
		return base
	}
	globalCfg, err := Parse(raw)
	if err != nil {
		return base
	}
	var missing []string
	for _, a := range globalCfg.Agents {
		if _, ok := repoCfg.AgentByID(a.ID); !ok {
			missing = append(missing, a.ID)
		}
	}
	if len(missing) == 0 {
		return base
	}
	return fmt.Sprintf("%s; global agents not defined in repo registry: %s", base, strings.Join(missing, ", "))
}

// SnapshotPath returns the path to the frozen registry snapshot in swarmDir.
func SnapshotPath(swarmDir string) string {
	return filepath.Join(swarmDir, SnapshotFile)
}

// WriteSnapshot atomically writes raw registry bytes to registry.snapshot.yaml.
func WriteSnapshot(swarmDir string, raw []byte) error {
	dst := SnapshotPath(swarmDir)
	tmp := dst + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// LoadSnapshot reads registry.snapshot.yaml from swarmDir. It returns
// (nil, false, nil) when the swarm was initialized without a registry.
func LoadSnapshot(swarmDir string) (*Config, bool, error) {
	path := SnapshotPath(swarmDir)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	cfg, err := Parse(raw)
	if err != nil {
		return nil, true, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.Validate(""); err != nil {
		return nil, true, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, true, nil
}
