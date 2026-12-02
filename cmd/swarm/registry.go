package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"rex-swarm/internal/adapter"
	"rex-swarm/internal/board"
	"rex-swarm/internal/git"
	"rex-swarm/internal/monitor"
	"rex-swarm/internal/registry"
)

func (c *cli) homeDir() string {
	if h := c.getenv("HOME"); h != "" {
		return h
	}
	return c.getenv("USERPROFILE")
}

// snapshot loads the swarm's frozen registry.snapshot.yaml when present.
func (c *cli) snapshot() (*registry.Config, error) {
	if c.dir == "" {
		return nil, nil
	}
	cfg, ok, err := registry.LoadSnapshot(c.dir)
	if err != nil {
		if !ok {
			return nil, &board.Error{Code: board.IOError, Msg: err.Error()}
		}
		return nil, &board.Error{Code: board.BoardCorrupt, Msg: err.Error()}
	}
	if !ok {
		return nil, nil
	}
	return cfg, nil
}

// discoverErr maps file I/O errors from registry.Discover to IOError (exit 7)
// while keeping missing explicit files and schema errors as InvalidArgument (exit 2).
func discoverErr(err error) error {
	if errors.Is(err, fs.ErrPermission) {
		return &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && !errors.Is(err, fs.ErrNotExist) {
		return &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	return usageErr("%v", err)
}

// checkAgentPolicy enforces registry agent existence, role pool membership
// (with optional documented override), and role/agent/quota_group concurrency
// limits against the active slots in s. excludeTask names a task being handed
// off so its outgoing unstarted worker does not block the replacement.
func checkAgentPolicy(cfg *registry.Config, s *board.State, member, role, agentID, excludeTask string, allowOverride bool, reason string) (*registry.Agent, error) {
	ag, ok := cfg.AgentByID(agentID)
	if !ok {
		return nil, usageErr("unknown agent %q; define it in registry.yaml", agentID)
	}
	if role != board.RoleWorker && role != board.RoleVerifier {
		return ag, nil
	}
	if !cfg.InPool(role, agentID) {
		if !allowOverride {
			return nil, usageErr("agent %q is not in %s.candidates (%s); pass --allow-pool-override with --reason to override",
				agentID, role, strings.Join(cfg.Candidates(role), ", "))
		}
		if strings.TrimSpace(reason) == "" {
			return nil, usageErr("--allow-pool-override requires --reason")
		}
	}
	slots := monitor.ActiveSlots(s, excludeTask)
	slots[member] = monitor.Slot{Role: role, Agent: agentID}
	if err := monitor.Capacity(cfg, slots, role, agentID); err != nil {
		return nil, conflict("%s", err.Error())
	}
	return ag, nil
}

func formatCap(n int) string {
	if n <= 0 {
		return "unlimited"
	}
	return fmt.Sprintf("%d", n)
}

// cmdRegistry inspects and validates the active registry: the swarm's frozen
// snapshot when SWARM_DIR has one (unless --registry or --repo is passed),
// otherwise the discovered repo/global file.
func cmdRegistry(c *cli, fs *flag.FlagSet, args []string) error {
	regPath := fs.String("registry", "", "")
	repoDir := fs.String("repo", ".", "")
	if err := parse(fs, args); err != nil {
		return err
	}
	set := visitedFlags(fs)
	var (
		cfg      *registry.Config
		source   string
		isSnap   bool
		warnings []string
	)
	if !set["registry"] && !set["repo"] && c.dir != "" {
		snap, err := c.snapshot()
		if err != nil {
			return err
		}
		if snap != nil {
			cfg = snap
			source = registry.SnapshotPath(c.dir)
			isSnap = true
		}
	}
	if cfg == nil {
		repo, err := git.TopLevel(*repoDir)
		if err != nil {
			if set["repo"] {
				return usageErr("%s is not inside a Git repository", *repoDir)
			}
			repo = ""
		}
		adDir, err := adaptersDir(c)
		if err != nil {
			return err
		}
		loaded, err := registry.Discover(*regPath, repo, c.homeDir(), adDir)
		if err != nil {
			return discoverErr(err)
		}
		if loaded == nil {
			return usageErr("no registry found (checked repo .swarm/registry.yaml and ~/.swarm/registry.yaml)")
		}
		cfg, source, warnings = loaded.Config, loaded.Source, loaded.Warnings
	}
	if c.json {
		out := map[string]any{"ok": true, "source": source, "snapshot": isSnap, "registry": cfg}
		if len(warnings) > 0 {
			out["warnings"] = warnings
		}
		c.print(out)
		return nil
	}
	for _, w := range warnings {
		fmt.Fprintf(c.eout, "swarm: warning: %s\n", w)
	}
	kind := "file"
	if isSnap {
		kind = "snapshot"
	}
	fmt.Fprintf(c.out, "registry (%s): %s\n", kind, source)
	tw := tabwriter.NewWriter(c.out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tHARNESS\tMODEL\tTAGS\tQUOTA_GROUP\tMAX_CONCURRENT")
	for _, a := range cfg.Agents {
		model := a.Model
		if model == "" {
			model = "-"
		}
		tags := strings.Join(a.Tags, ",")
		if tags == "" {
			tags = "-"
		}
		qg := a.QuotaGroup
		if qg == "" {
			qg = "-"
		}
		mc := "-"
		if a.MaxConcurrent > 0 {
			mc = fmt.Sprintf("%d", a.MaxConcurrent)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", a.ID, a.Harness, model, tags, qg, mc)
	}
	_ = tw.Flush()
	fmt.Fprintf(c.out, "worker candidates: %s (max_concurrent=%s)\n", strings.Join(cfg.Candidates(board.RoleWorker), ", "), formatCap(cfg.Worker.MaxConcurrent))
	fmt.Fprintf(c.out, "verifier candidates: %s (max_concurrent=%s", strings.Join(cfg.Candidates(board.RoleVerifier), ", "), formatCap(cfg.Verifier.MaxConcurrent))
	if cfg.Verifier.Ratio != "" {
		fmt.Fprintf(c.out, ", ratio=%s", cfg.Verifier.Ratio)
	}
	fmt.Fprintln(c.out, ")")
	if len(cfg.QuotaGroups) > 0 {
		names := make([]string, 0, len(cfg.QuotaGroups))
		for name := range cfg.QuotaGroups {
			names = append(names, name)
		}
		sort.Strings(names)
		parts := make([]string, len(names))
		for i, name := range names {
			parts[i] = fmt.Sprintf("%s=%s", name, formatCap(cfg.QuotaGroups[name].MaxConcurrent))
		}
		fmt.Fprintf(c.out, "quota_groups: %s\n", strings.Join(parts, ", "))
	}
	if len(cfg.Rules) > 0 {
		fmt.Fprintln(c.out, "rules:")
		for _, r := range cfg.Rules {
			fmt.Fprintf(c.out, "  - %s\n", r)
		}
	}
	return nil
}

// resolveCoordinatorAgent validates --agent for coordinator join when a
// registry snapshot is active, accepting either a registry agent ID or an
// installed harness name.
func resolveCoordinatorAgent(c *cli, cfg *registry.Config, name string) error {
	if cfg == nil {
		return nil
	}
	if _, ok := cfg.AgentByID(name); ok {
		return nil
	}
	dir, err := adaptersDir(c)
	if err != nil {
		return err
	}
	if _, err := adapter.Load(dir, name); err == nil {
		return nil
	}
	return usageErr("unknown agent or harness %q", name)
}

// applyMonitorDefaults fills monitor intervals and ackTimeout from the frozen
// registry snapshot when those flags were not passed explicitly on fs.
func applyMonitorDefaults(c *cli, fs *flag.FlagSet, interval, rexInterval, healthInterval, stallAfter, ackTimeout *time.Duration) error {
	set := visitedFlags(fs)
	cfg, err := c.snapshot()
	if err != nil {
		return err
	}
	if cfg != nil {
		if !set["interval"] && cfg.Monitor.BoardIntervalSec > 0 {
			*interval = time.Duration(cfg.Monitor.BoardIntervalSec) * time.Second
		}
		if !set["rex-interval"] && cfg.Monitor.RexIntervalSec > 0 {
			*rexInterval = time.Duration(cfg.Monitor.RexIntervalSec) * time.Second
		}
		if !set["health-interval"] && cfg.Monitor.HealthIntervalSec > 0 {
			*healthInterval = time.Duration(cfg.Monitor.HealthIntervalSec) * time.Second
		}
		if !set["stall-after"] && cfg.Monitor.StallAfterSec > 0 {
			*stallAfter = time.Duration(cfg.Monitor.StallAfterSec) * time.Second
		}
		if !set["ack-timeout"] && cfg.Monitor.DeliveryAckTimeoutSec > 0 {
			*ackTimeout = time.Duration(cfg.Monitor.DeliveryAckTimeoutSec) * time.Second
		}
	}
	return nil
}

// visitedFlags records which flags were explicitly set on fs.
func visitedFlags(fs *flag.FlagSet) map[string]bool {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return set
}

// writeSettingsFile atomically writes rendered adapter model settings JSON
// inside the swarm's artifacts directory.
func writeSettingsFile(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	return nil
}
