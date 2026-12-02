package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"rex-swarm/internal/adapter"
	"rex-swarm/internal/board"
	"rex-swarm/internal/registry"
)

const (
	doctorOK   = "ok"
	doctorWarn = "warn"
	doctorFail = "fail"
)

type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// silentExit ends the command with an exit code after it has already printed
// its own report, so --json stays a single parseable document.
type silentExit struct{ code board.Code }

func (e *silentExit) Error() string { return "exit " + strconv.Itoa(exitCodes[e.code]) }

// cmdDoctor probes this machine's Git, Rex, adapters and registry without
// writing anything or starting a Harness (§11.1, appendix B).
func cmdDoctor(c *cli, fs *flag.FlagSet, args []string) error {
	regPath := fs.String("registry", "", "")
	repoDir := fs.String("repo", ".", "")
	if err := parse(fs, args); err != nil {
		return err
	}

	top, gitCheck := doctorGit(c, *repoDir)
	checks := []doctorCheck{gitCheck, doctorRex(c)}

	adDir, err := adaptersDir(c)
	if err != nil {
		checks = append(checks, doctorCheck{Name: "adapters", Status: doctorFail, Detail: err.Error()})
		adDir = ""
	} else {
		checks = append(checks, doctorAdapters(c, adDir)...)
	}

	regRepo := top
	if regRepo == "" {
		if abs, absErr := filepath.Abs(*repoDir); absErr == nil {
			regRepo = abs
		} else {
			regRepo = *repoDir
		}
	}
	checks = append(checks, doctorRegistry(c, *regPath, regRepo, adDir))

	failures, warnings := 0, 0
	for _, ch := range checks {
		switch ch.Status {
		case doctorFail:
			failures++
		case doctorWarn:
			warnings++
		}
	}
	if c.json {
		c.print(map[string]any{
			"ok":       failures == 0,
			"checks":   checks,
			"failures": failures,
			"warnings": warnings,
		})
	} else {
		tw := tabwriter.NewWriter(c.out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tSTATUS\tDETAIL")
		for _, ch := range checks {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", ch.Name, ch.Status, oneLine(ch.Detail))
		}
		_ = tw.Flush()
		fmt.Fprintf(c.out, "doctor: %d check(s), %d warning(s), %d failure(s)\n", len(checks), warnings, failures)
	}
	if failures > 0 {
		return &silentExit{code: board.IOError}
	}
	return nil
}

// doctorGit reports the Git version and whether the target worktree is clean.
// A dirty worktree is only a warning: it does not block starting a swarm.
func doctorGit(c *cli, dir string) (string, doctorCheck) {
	gitBin, err := doctorLookPath("git", c.getenv("PATH"))
	if err != nil {
		return "", doctorCheck{Name: "git", Status: doctorFail, Detail: "git not found in PATH"}
	}
	version, err := doctorRun(gitBin, "--version")
	if err != nil {
		return "", doctorCheck{Name: "git", Status: doctorFail, Detail: err.Error()}
	}
	top, err := doctorRun(gitBin, "-C", dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", doctorCheck{Name: "git", Status: doctorFail, Detail: fmt.Sprintf("%s is not a Git worktree: %v", dir, err)}
	}
	// --no-optional-locks keeps status from refreshing and rewriting the index,
	// so doctor leaves the repository untouched.
	status, err := doctorRun(gitBin, "--no-optional-locks", "-C", top, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return top, doctorCheck{Name: "git", Status: doctorFail, Detail: err.Error()}
	}
	if status == "" {
		return top, doctorCheck{Name: "git", Status: doctorOK, Detail: fmt.Sprintf("%s; worktree %s is clean", version, top)}
	}
	dirty := len(strings.Split(status, "\n"))
	return top, doctorCheck{Name: "git", Status: doctorWarn, Detail: fmt.Sprintf("%s; worktree %s has %d uncommitted or untracked path(s)", version, top, dirty)}
}

// doctorRex verifies the Rex executable and that its service answers ls.
func doctorRex(c *cli) doctorCheck {
	bin := c.getenv("SWARM_REX_BIN")
	if bin != "" {
		path, err := doctorLookPath(bin, c.getenv("PATH"))
		if err != nil {
			return doctorCheck{Name: "rex", Status: doctorFail, Detail: fmt.Sprintf("SWARM_REX_BIN %s is not executable", bin)}
		}
		bin = path
	} else {
		path, err := doctorLookPath("rex", c.getenv("PATH"))
		if err != nil {
			return doctorCheck{Name: "rex", Status: doctorFail, Detail: "rex not found; set SWARM_REX_BIN or add rex to PATH"}
		}
		bin = path
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := doctorRunContext(ctx, bin, "ls", "--json")
	if err != nil {
		return doctorCheck{Name: "rex", Status: doctorFail, Detail: fmt.Sprintf("%s ls --json failed: %v", bin, err)}
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		return doctorCheck{Name: "rex", Status: doctorFail, Detail: fmt.Sprintf("%s ls --json returned unreadable JSON: %v", bin, err)}
	}
	rawSessions, ok := payload["sessions"]
	if !ok {
		return doctorCheck{Name: "rex", Status: doctorFail, Detail: fmt.Sprintf("%s ls --json returned no sessions field", bin)}
	}
	var sessions []json.RawMessage
	if err := json.Unmarshal(rawSessions, &sessions); err != nil {
		return doctorCheck{Name: "rex", Status: doctorFail, Detail: fmt.Sprintf("%s ls --json sessions is not an array: %v", bin, err)}
	}
	return doctorCheck{Name: "rex", Status: doctorOK, Detail: fmt.Sprintf("%s; service reachable, %d session(s)", bin, len(sessions))}
}

// doctorAdapters loads every adapters/<harness>/adapter.yaml and checks its
// declared capabilities and harness executable.
func doctorAdapters(c *cli, dir string) []doctorCheck {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []doctorCheck{{Name: "adapters", Status: doctorFail, Detail: fmt.Sprintf("read %s: %v", dir, err)}}
	}
	var checks []doctorCheck
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		path := filepath.Join(dir, name, "adapter.yaml")
		if _, err := os.Stat(path); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			checks = append(checks, doctorCheck{Name: "adapter/" + name, Status: doctorFail, Detail: err.Error()})
			continue
		}
		checks = append(checks, doctorAdapter(c, dir, name))
	}
	if len(checks) == 0 {
		checks = append(checks, doctorCheck{Name: "adapters", Status: doctorWarn, Detail: fmt.Sprintf("no adapter.yaml found under %s", dir)})
	}
	return checks
}

func doctorAdapter(c *cli, dir, name string) doctorCheck {
	// Inspect accepts a declared but not yet launchable adapter (no
	// launch.command); doctor reports that as a warning instead of failing the
	// whole run for a harness that simply has not been measured on this machine.
	a, err := adapter.Inspect(dir, name)
	if err != nil {
		return doctorCheck{Name: "adapter/" + name, Status: doctorFail, Detail: err.Error()}
	}
	status := doctorOK
	var parts []string
	parts = append(parts, a.Harness)
	if a.TestedVersion != "" {
		parts = append(parts, "tested "+a.TestedVersion)
	} else {
		parts = append(parts, "version untested")
	}
	if a.Launch.PermissionPolicy != "" {
		parts = append(parts, "policy "+a.Launch.PermissionPolicy)
	}
	if caps := a.CapabilityValues(); len(caps) > 0 {
		parts = append(parts, "capabilities: "+strings.Join(caps, ", "))
	}
	if unknown := a.UnknownCapabilities(); len(unknown) > 0 {
		status = doctorWarn
		parts = append(parts, "unknown: "+strings.Join(unknown, ", "))
	}
	if !a.LaunchConfigured() {
		status = doctorWarn
		parts = append(parts, "launch command not configured (manual launch only)")
	} else {
		exe := a.Launch.Command[0]
		if _, err := doctorLookPath(exe, c.getenv("PATH")); err != nil {
			status = doctorWarn
			parts = append(parts, "harness executable not found in PATH: "+exe)
		} else {
			parts = append(parts, "harness executable "+exe+" found")
		}
	}
	return doctorCheck{Name: "adapter/" + name, Status: status, Detail: strings.Join(parts, "; ")}
}

// doctorRegistry validates the active registry with the same discovery and
// rules that init and member start use.
func doctorRegistry(c *cli, explicit, repoDir, adaptersDir string) doctorCheck {
	loaded, err := registry.Discover(explicit, repoDir, c.homeDir(), adaptersDir)
	if err != nil {
		return doctorCheck{Name: "registry", Status: doctorFail, Detail: err.Error()}
	}
	if loaded == nil {
		return doctorCheck{Name: "registry", Status: doctorWarn, Detail: fmt.Sprintf("no registry found (checked %s and ~/.swarm/registry.yaml)", filepath.Join(repoDir, ".swarm", "registry.yaml"))}
	}
	status := doctorOK
	detail := fmt.Sprintf("%s; %d agent(s)", loaded.Source, len(loaded.Config.Agents))
	if len(loaded.Warnings) > 0 {
		status = doctorWarn
		detail += "; " + strings.Join(loaded.Warnings, "; ")
	}
	return doctorCheck{Name: "registry", Status: status, Detail: detail}
}

// doctorLookPath resolves an executable with the PATH the CLI was given,
// rather than the process-wide environment.
func doctorLookPath(file, pathEnv string) (string, error) {
	if file == "" {
		return "", exec.ErrNotFound
	}
	if strings.ContainsRune(file, os.PathSeparator) {
		if isExecutable(file) {
			return file, nil
		}
		return "", fmt.Errorf("%s is not an executable file", file)
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, file)
		if isExecutable(candidate) {
			return candidate, nil
		}
	}
	return "", exec.ErrNotFound
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode().Perm()&0o111 != 0
}

func doctorRun(bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return doctorRunContext(ctx, bin, args...)
}

func doctorRunContext(ctx context.Context, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return strings.TrimSpace(stdout.String()), fmt.Errorf("%s: %s", err, msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
