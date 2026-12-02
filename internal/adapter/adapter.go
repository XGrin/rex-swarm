// Package adapter reads adapters/<harness>/adapter.yaml, the measured launch
// settings of each harness (§11.1).
package adapter

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"rex-swarm/internal/task"
)

// ModelSettings describes a harness that selects its model via a JSON settings
// file passed to a CLI flag (for example droid --settings <path>).
type ModelSettings struct {
	Flag     string `yaml:"flag"`
	Template string `yaml:"template"`
}

// Control holds measured in-session terminal actions that do not restart the
// harness process. Empty values disable the corresponding automatic behavior.
type Control struct {
	// ResetCommand is a slash command (for example "/clear" or "/new") that
	// starts a fresh conversation between distinct tasks.
	ResetCommand string `yaml:"reset_command,omitempty"`
	// InterruptKeys is the key sequence (for example ["escape"] or
	// ["escape", "ctrl+u"]) that cancels an in-flight turn and leaves the
	// prompt clean and idle.
	InterruptKeys []string `yaml:"interrupt_keys,omitempty"`
}

type Adapter struct {
	Harness       string `yaml:"harness"`
	TestedVersion string `yaml:"tested_version,omitempty"`
	Launch        struct {
		KeepOpen         bool           `yaml:"keep_open"`
		Command          []string       `yaml:"command"`
		ModelArgs        []string       `yaml:"model_args,omitempty"`
		ModelSettings    *ModelSettings `yaml:"model_settings,omitempty"`
		SwarmDirArgs     []string       `yaml:"swarm_dir_args,omitempty"`
		PermissionPolicy string         `yaml:"permission_policy,omitempty"`
	} `yaml:"launch"`
	Control Control `yaml:"control,omitempty"`
	// RateLimit holds the measured output patterns of quota and authentication
	// errors. It stays empty until a harness has actually been observed.
	RateLimit RateLimit `yaml:"rate_limit,omitempty"`
	// Capabilities keeps the declared values verbatim so `swarm doctor` can
	// report measured, unknown and future capability names alike.
	Capabilities map[string]any `yaml:"capabilities,omitempty"`
}

// CapabilityValues returns the declared capabilities as sorted "name=value"
// strings.
func (a *Adapter) CapabilityValues() []string {
	out := make([]string, 0, len(a.Capabilities))
	for name, value := range a.Capabilities {
		out = append(out, fmt.Sprintf("%s=%v", name, value))
	}
	slices.Sort(out)
	return out
}

// UnknownCapabilities returns the sorted capability names whose declared value
// is "unknown" (case-insensitive).
func (a *Adapter) UnknownCapabilities() []string {
	var out []string
	for name, value := range a.Capabilities {
		if strings.EqualFold(fmt.Sprint(value), "unknown") {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// SupportsModel reports whether the adapter knows how to pass a model to its
// harness.
func (a *Adapter) SupportsModel() bool {
	return len(a.Launch.ModelArgs) > 0 || a.Launch.ModelSettings != nil
}

// LaunchConfigured reports whether the adapter declares how to start its
// harness. An adapter without a command is a valid capability declaration for
// a harness that has not been measured or installed yet, but it cannot be
// launched automatically.
func (a *Adapter) LaunchConfigured() bool {
	return len(a.Launch.Command) > 0
}

// SwarmDirLaunch returns the CLI arguments granting the harness access to
// swarmDir (for example --add-dir <swarmDir>), or nil when undeclared.
func (a *Adapter) SwarmDirLaunch(swarmDir string) []string {
	if swarmDir == "" || len(a.Launch.SwarmDirArgs) == 0 {
		return nil
	}
	out := make([]string, len(a.Launch.SwarmDirArgs))
	for i, arg := range a.Launch.SwarmDirArgs {
		out[i] = strings.ReplaceAll(arg, "{swarm_dir}", swarmDir)
	}
	return out
}

// ModelLaunch returns the CLI arguments to select model and, when the adapter
// uses model_settings, the JSON file bytes to write at settingsPath.
func (a *Adapter) ModelLaunch(model, settingsPath string) (args []string, settingsJSON []byte, err error) {
	if model == "" {
		return nil, nil, nil
	}
	if len(a.Launch.ModelArgs) > 0 {
		out := make([]string, len(a.Launch.ModelArgs))
		for i, arg := range a.Launch.ModelArgs {
			out[i] = strings.ReplaceAll(arg, "{model}", model)
		}
		return out, nil, nil
	}
	if a.Launch.ModelSettings != nil {
		if settingsPath == "" {
			return nil, nil, fmt.Errorf("%s adapter requires a settings file path for model %q", a.Harness, model)
		}
		encoded, err := json.Marshal(model)
		if err != nil {
			return nil, nil, err
		}
		raw := []byte(strings.ReplaceAll(a.Launch.ModelSettings.Template, "{{model_json}}", string(encoded)))
		if !json.Valid(raw) {
			return nil, nil, fmt.Errorf("%s adapter model_settings template rendered invalid JSON", a.Harness)
		}
		return []string{a.Launch.ModelSettings.Flag, settingsPath}, raw, nil
	}
	return nil, nil, fmt.Errorf("%s adapter does not define model_args or model_settings", a.Harness)
}

// Load reads the adapter of harness from dir and requires it to be launchable.
func Load(dir, harness string) (*Adapter, error) {
	return load(dir, harness, true)
}

// Inspect reads and validates the structure of the adapter of harness from dir
// without requiring launch.command. Doctor uses it to report adapters that are
// declared but not yet configured for automatic launch; Load stays strict for
// member start and registry validation.
func Inspect(dir, harness string) (*Adapter, error) {
	return load(dir, harness, false)
}

func load(dir, harness string, requireCommand bool) (*Adapter, error) {
	if !task.ValidID(harness) {
		return nil, fmt.Errorf("invalid harness name %q", harness)
	}
	raw, err := os.ReadFile(filepath.Join(dir, harness, "adapter.yaml"))
	if err != nil {
		return nil, err
	}
	var a Adapter
	if err := yaml.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("%s adapter: %w", harness, err)
	}
	if a.Harness != harness {
		return nil, fmt.Errorf("%s adapter declares harness %q", harness, a.Harness)
	}
	if requireCommand && len(a.Launch.Command) == 0 {
		return nil, fmt.Errorf("%s adapter needs harness: %s and launch.command", harness, harness)
	}
	if len(a.Launch.ModelArgs) > 0 && a.Launch.ModelSettings != nil {
		return nil, fmt.Errorf("%s adapter cannot define both model_args and model_settings", harness)
	}
	if len(a.Launch.ModelArgs) > 0 && !slices.ContainsFunc(a.Launch.ModelArgs, func(s string) bool {
		return strings.Contains(s, "{model}")
	}) {
		return nil, fmt.Errorf("%s adapter model_args must contain {model}", harness)
	}
	if ms := a.Launch.ModelSettings; ms != nil {
		if strings.TrimSpace(ms.Flag) == "" || !strings.Contains(ms.Template, "{{model_json}}") {
			return nil, fmt.Errorf("%s adapter model_settings needs flag and template containing {{model_json}}", harness)
		}
		if _, _, err := a.ModelLaunch("probe", "probe.json"); err != nil {
			return nil, err
		}
	}
	if len(a.Launch.SwarmDirArgs) > 0 && !slices.ContainsFunc(a.Launch.SwarmDirArgs, func(s string) bool {
		return strings.Contains(s, "{swarm_dir}")
	}) {
		return nil, fmt.Errorf("%s adapter swarm_dir_args must contain {swarm_dir}", harness)
	}
	if a.Control.ResetCommand != "" && (strings.ContainsAny(a.Control.ResetCommand, "\r\n") || strings.TrimSpace(a.Control.ResetCommand) == "") {
		return nil, fmt.Errorf("%s adapter control.reset_command must be a single non-empty line", harness)
	}
	for _, key := range a.Control.InterruptKeys {
		if key == "" || strings.ContainsAny(key, " \t\r\n") {
			return nil, fmt.Errorf("%s adapter control.interrupt_keys contains invalid key %q", harness, key)
		}
	}
	if err := a.RateLimit.Compile(); err != nil {
		return nil, fmt.Errorf("%s adapter rate_limit pattern: %w", harness, err)
	}
	return &a, nil
}
