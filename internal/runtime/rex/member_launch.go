package rex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"

	"rex-swarm/internal/runtime"
)

type markedWindow struct {
	Label  string      `json:"window_label"`
	Layout layoutBlock `json:"layout"`
}

func (r *Rex) openMarkedLaunch(ctx context.Context, session string, spec runtime.LaunchSpec) (runtime.Terminal, error) {
	// Rex can wrap direct commands in login on macOS unless explicitly disabled.
	login := false
	window := markedWindow{Label: spec.Name, Layout: layoutBlock{Block: shellBlock{
		Flavor: shellFlavor, Label: spec.Marker,
		Options: shellOptions{Command: spec.Command, Shell: "none", Login: &login, CWD: spec.Dir, Exit: &shellExit{OnCompletion: !spec.KeepOpen}},
	}}}
	type blocks struct {
		IDs []string `json:"block_ids"`
	}
	var opened blocks
	if session == "" {
		out, err := r.api(ctx, "", "session.create", struct {
			Label   string         `json:"label"`
			Windows []markedWindow `json:"initial_windows"`
		}{spec.Session, []markedWindow{window}})
		if err != nil {
			return runtime.Terminal{}, err
		}
		var created struct {
			Session string   `json:"session_id"`
			Windows []blocks `json:"initial_windows"`
		}
		if err := json.Unmarshal(out, &created); err != nil || created.Session == "" || len(created.Windows) != 1 {
			return runtime.Terminal{}, fmt.Errorf("rex session.create did not confirm the member window")
		}
		session, opened = created.Session, created.Windows[0]
	} else {
		out, err := r.api(ctx, session, "session.new_window", struct {
			markedWindow
			Focus bool `json:"focus"`
		}{window, false})
		if err != nil {
			return runtime.Terminal{}, err
		}
		if err := json.Unmarshal(out, &opened); err != nil {
			return runtime.Terminal{}, fmt.Errorf("rex session.new_window did not confirm the member window")
		}
	}
	if len(opened.IDs) != 1 || opened.IDs[0] == "" {
		return runtime.Terminal{}, fmt.Errorf("rex did not confirm exactly one member pane")
	}
	return runtime.Terminal{Session: session, Block: opened.IDs[0]}, nil
}

func (r *Rex) inspectSession(ctx context.Context, session string) (sessionView, error) {
	out, err := r.api(ctx, session, "session.view", nil)
	if err != nil {
		return sessionView{}, err
	}
	var view sessionView
	if err := json.Unmarshal(out, &view); err != nil || view.SessionID != session {
		return sessionView{}, fmt.Errorf("rex could not confirm session %s", session)
	}
	return view, nil
}

func (r *Rex) findMarkedLaunch(ctx context.Context, session string, spec runtime.LaunchSpec) (runtime.Terminal, bool, error) {
	view, err := r.inspectSession(ctx, session)
	if err != nil {
		return runtime.Terminal{}, false, err
	}
	var block string
	var named int
	for _, window := range view.Windows {
		if window.Label == spec.Name {
			named++
		}
		for _, layer := range window.Layers {
			for _, pane := range layer.Blocks {
				if pane.Label != spec.Marker {
					continue
				}
				if block != "" || pane.BlockID == "" || window.Label != spec.Name {
					return runtime.Terminal{}, false, fmt.Errorf("launch marker for %s has conflicting locations", spec.Name)
				}
				block = pane.BlockID
			}
		}
	}
	if named > 1 || named == 1 && block == "" {
		return runtime.Terminal{}, false, fmt.Errorf("window %s does not uniquely match its launch marker", spec.Name)
	}
	if block == "" {
		return runtime.Terminal{}, false, nil
	}
	pid, err := r.launchPID(ctx, session, block, spec.Dir)
	if err != nil {
		return runtime.Terminal{}, false, err
	}
	return runtime.Terminal{Session: session, Block: block, PID: pid}, true, nil
}

func (r *Rex) checkMovedLaunch(ctx context.Context, checkedSession, marker string) error {
	sessions, err := r.listSessions(ctx)
	if err != nil {
		return err
	}
	for _, session := range sessions {
		if session.ID == checkedSession {
			continue
		}
		view, err := r.inspectSession(ctx, session.ID)
		if err != nil {
			return err
		}
		for _, win := range view.Windows {
			for _, layer := range win.Layers {
				for _, pane := range layer.Blocks {
					if pane.Label == marker {
						return fmt.Errorf("launch pane still exists in Rex session %s", session.Label)
					}
				}
			}
		}
	}
	return nil
}

func (r *Rex) launchPID(ctx context.Context, session, block, dir string) (int, error) {
	out, err := r.call(ctx, blockCall, session, block, "process")
	if err != nil {
		return 0, err
	}
	var proc processInfo
	if err := json.Unmarshal(out, &proc); err != nil {
		return 0, fmt.Errorf("rex could not read the process in %s: %w", block, err)
	}
	fg := proc.Foreground
	if fg == nil || fg.PID <= 0 || proc.Child == nil || proc.Child.PID <= 0 ||
		len(proc.LastExit) > 0 && !bytes.Equal(bytes.TrimSpace(proc.LastExit), []byte("null")) {
		return 0, fmt.Errorf("pane %s has no live launch process", block)
	}
	family := []process{*fg}
	if fg.PID != proc.Child.PID {
		if len(proc.Ancestors) == 0 || proc.Ancestors[len(proc.Ancestors)-1].PID != proc.Child.PID {
			return 0, fmt.Errorf("foreground process in pane %s is outside the launched process tree", block)
		}
		family = append(family, proc.Ancestors...)
	}
	expected, err := os.Stat(dir)
	if err != nil {
		return 0, fmt.Errorf("expected worktree of pane %s: %w", block, err)
	}
	inWorktree := false
	for _, p := range family {
		if info, err := os.Stat(p.CWD); err == nil && os.SameFile(expected, info) {
			inWorktree = true
			break
		}
	}
	if fg.PID == proc.Child.PID && inWorktree && !isLaunchWrapper(*fg) {
		return fg.PID, nil
	}
	// A wrapper can have a separate harness process, and the harness can
	// change directory or be running a foreground tool during recovery.
	// Accept its root OSC owner only if Rex places it in this pane's tree.
	if out, err := r.call(ctx, blockCall, session, block, "program_status"); err == nil {
		if records, err := decodeProgramStatus(out); err == nil {
			for _, rec := range records {
				for _, p := range family {
					if rec.ID == "" && rec.Owner.PID > 0 && rec.Owner.PID == p.PID && !isLaunchWrapper(p) {
						return p.PID, nil
					}
				}
			}
		}
	}
	if inWorktree && fg.PID != proc.Child.PID && !isLaunchWrapper(*fg) {
		return fg.PID, nil
	}
	return 0, fmt.Errorf("pane %s has no confirmed process in the expected worktree", block)
}

func isLaunchWrapper(p process) bool {
	name := foregroundProgram(p.InvokedPath, p.Argv0, p.Name)
	return name == "env" || name == "login"
}
