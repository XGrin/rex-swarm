package rex

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"rex-swarm/internal/runtime"
)

// lookupSession returns the id of the session labeled label, or "" when it
// does not exist. Unlike session it never creates one.
func (r *Rex) lookupSession(ctx context.Context, label string) (string, error) {
	sessions, err := r.listSessions(ctx)
	if err != nil {
		return "", err
	}
	var found string
	for _, s := range sessions {
		if s.Label == label {
			if found != "" {
				return "", fmt.Errorf("Rex session label %s is ambiguous", label)
			}
			found = s.ID
		}
	}
	return found, nil
}

type listedSession struct {
	ID    string `json:"session_id"`
	Label string `json:"label"`
}

func (r *Rex) listSessions(ctx context.Context) ([]listedSession, error) {
	out, err := r.run(ctx, "ls", "--json")
	if err != nil {
		return nil, err
	}
	var ls struct {
		Sessions []listedSession `json:"sessions"`
	}
	if err := json.Unmarshal(out, &ls); err != nil {
		return nil, fmt.Errorf("rex ls: %w", err)
	}
	return ls.Sessions, nil
}

// foregroundInfo returns the pid and command name in front of block, or 0 when none.
func (r *Rex) foregroundInfo(ctx context.Context, session, block string) (int, string, error) {
	out, err := r.call(ctx, blockCall, session, block, "process")
	if err != nil {
		return 0, "", err
	}
	var proc processInfo
	if err := json.Unmarshal(out, &proc); err != nil {
		return 0, "", fmt.Errorf("unreadable process: %w", err)
	}
	if proc.Foreground == nil {
		return 0, "", nil
	}
	return proc.Foreground.PID, foregroundProgram(proc.Foreground.InvokedPath, proc.Foreground.Argv0, proc.Foreground.Name), nil
}

// foregroundProgram extracts the clean executable name from Rex process fields.
// Prefer invoked_path and argv0 over name because some harnesses rename their
// binary on disk (for example droid.old-<pid>-<ts>).
func foregroundProgram(invokedPath, argv0, name string) string {
	for _, raw := range []string{invokedPath, argv0, name} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		base := filepath.Base(raw)
		base = strings.TrimPrefix(base, "-")
		base = strings.TrimSuffix(base, ".exe")
		if base != "" && base != "." && base != string(filepath.Separator) {
			return base
		}
	}
	return ""
}

// foreground returns the pid in front of block, or 0 when none.
func (r *Rex) foreground(ctx context.Context, session, block string) (int, error) {
	pid, _, err := r.foregroundInfo(ctx, session, block)
	return pid, err
}

type listedWindow struct {
	Label string `json:"label"`
	Block string `json:"focused_block_id"`
	ID    string `json:"window_id"`
}

func (r *Rex) listWindows(ctx context.Context, session string) ([]listedWindow, error) {
	out, err := r.run(ctx, "window", "ls", "-s", session, "--json")
	if err != nil {
		return nil, err
	}
	var ls struct {
		Windows []listedWindow `json:"windows"`
	}
	if err := json.Unmarshal(out, &ls); err != nil {
		return nil, fmt.Errorf("rex window ls: %w", err)
	}
	return ls.Windows, nil
}

func (r *Rex) findWindow(ctx context.Context, session string, spec runtime.LaunchSpec) (listedWindow, error) {
	if spec.RegisteredBlock != "" {
		view, err := r.inspectSession(ctx, session)
		if err != nil {
			return listedWindow{}, err
		}
		if win := view.window(spec.RegisteredBlock); win != nil && (win.Label == spec.Name || win.Label == spec.LegacyName) {
			return listedWindow{Label: win.Label, Block: spec.RegisteredBlock, ID: win.WindowID}, nil
		}
	}
	windows, err := r.listWindows(ctx, session)
	if err != nil {
		return listedWindow{}, err
	}
	var primary listedWindow
	for _, w := range windows {
		if w.Label == spec.Name && primary.Label == "" {
			primary = w
		}
	}
	return primary, nil
}

func (r *Rex) Find(ctx context.Context, spec runtime.LaunchSpec) (runtime.Terminal, bool, error) {
	session, err := r.lookupSession(ctx, spec.Session)
	if err != nil {
		return runtime.Terminal{}, false, err
	}
	if spec.Marker != "" {
		if session != "" {
			term, found, err := r.findMarkedLaunch(ctx, session, spec)
			if found || err != nil {
				return term, found, err
			}
		}
		if spec.CheckMoved {
			return runtime.Terminal{}, false, r.checkMovedLaunch(ctx, session, spec.Marker)
		}
		return runtime.Terminal{}, false, nil
	}
	if session == "" {
		return runtime.Terminal{}, false, nil
	}
	w, err := r.findWindow(ctx, session, spec)
	if err != nil {
		return runtime.Terminal{}, false, err
	}
	if w.Label == "" {
		return runtime.Terminal{Session: session}, false, nil
	}
	pid, err := r.foreground(ctx, session, w.Block)
	if err != nil {
		return runtime.Terminal{}, false, err
	}
	if pid == 0 {
		return runtime.Terminal{}, false, fmt.Errorf("window %s exists but its program exited; close it before starting again", w.Label)
	}
	return runtime.Terminal{Session: session, Block: w.Block, PID: pid}, true, nil
}

func (r *Rex) locateSession(ctx context.Context, block string) string {
	out, err := r.run(ctx, "whoami", "--json")
	if err != nil {
		return ""
	}
	var who struct {
		SessionID string `json:"session_id"`
		BlockID   string `json:"block_id"`
	}
	if json.Unmarshal(out, &who) != nil || who.BlockID != block {
		return ""
	}
	return who.SessionID
}

func (r *Rex) Locate(ctx context.Context, block string) (runtime.Terminal, error) {
	pid, prog, err := r.foregroundInfo(ctx, "", block)
	if err != nil {
		return runtime.Terminal{}, err
	}
	if pid == 0 {
		return runtime.Terminal{}, fmt.Errorf("no program is running in %s", block)
	}
	return runtime.Terminal{Session: r.locateSession(ctx, block), Block: block, PID: pid, Program: prog}, nil
}

func (r *Rex) Launch(ctx context.Context, spec runtime.LaunchSpec) (runtime.Terminal, error) {
	session, err := r.lookupSession(ctx, spec.Session)
	if err != nil {
		return runtime.Terminal{}, err
	}
	var t runtime.Terminal
	if spec.Marker != "" {
		t, err = r.openMarkedLaunch(ctx, session, spec)
		if err != nil {
			return t, err
		}
		session = t.Session
	} else if session == "" {
		// Create the session with spec as its first window so Rex does not
		// leave an extra idle shell pane behind.
		args := []string{"new", spec.Session, "--window", spec.Name, "-c", spec.Dir, "--json"}
		if spec.KeepOpen {
			args = append(args, "--keep-open")
		}
		out, err := r.run(ctx, append(append(args, "--"), spec.Command...)...)
		if err != nil {
			return runtime.Terminal{}, err
		}
		var created struct {
			ID             string `json:"session_id"`
			InitialWindows []struct {
				Blocks []string `json:"block_ids"`
			} `json:"initial_windows"`
		}
		if err := json.Unmarshal(out, &created); err != nil || created.ID == "" ||
			len(created.InitialWindows) != 1 || len(created.InitialWindows[0].Blocks) != 1 {
			return runtime.Terminal{}, fmt.Errorf("rex new: unreadable output %q", out)
		}
		session = created.ID
		t = runtime.Terminal{Session: session, Block: created.InitialWindows[0].Blocks[0]}
	} else {
		args := []string{"window", "new", spec.Name, "-s", session, "-c", spec.Dir, "--focus=false", "--json"}
		if spec.KeepOpen {
			args = append(args, "--keep-open")
		}
		out, err := r.run(ctx, append(append(args, "--"), spec.Command...)...)
		if err != nil {
			return runtime.Terminal{}, err
		}
		var created struct {
			Blocks []string `json:"block_ids"`
		}
		if err := json.Unmarshal(out, &created); err != nil || len(created.Blocks) != 1 {
			return runtime.Terminal{}, fmt.Errorf("rex window new: unreadable output %q", out)
		}
		t = runtime.Terminal{Session: session, Block: created.Blocks[0]}
	}
	deadline := time.Now().Add(r.StartWithin)
	foreground := r.foreground
	if spec.Marker != "" {
		foreground = func(ctx context.Context, session, block string) (int, error) {
			return r.launchPID(ctx, session, block, spec.Dir)
		}
	}
	for {
		pid, err := foreground(ctx, session, t.Block)
		if err == nil && pid > 0 {
			t.PID = pid
			return t, nil
		}
		if time.Now().After(deadline) {
			return t, fmt.Errorf("program in %s did not start: %v", t.Block, err)
		}
		select {
		case <-ctx.Done():
			return t, ctx.Err()
		case <-time.After(r.Poll):
		}
	}
}

// Stop closes the window identified by spec in the session labeled by spec.Session.
// It never creates the session and does not care whether the window's program
// is still running: a window left behind by an exited program is closed too.
// When block is not empty, the window is closed only while it still holds that
// block, so a window recreated under the same name is left alone. If closing
// the window leaves the session with no windows, Stop removes the empty session.
func (r *Rex) Stop(ctx context.Context, spec runtime.LaunchSpec, block string) (bool, error) {
	session, err := r.lookupSession(ctx, spec.Session)
	if err != nil {
		return false, err
	}
	if session == "" {
		return false, nil
	}
	w, err := r.findWindow(ctx, session, spec)
	if err != nil {
		return false, err
	}
	if w.Label == "" {
		return false, nil
	}
	if block != "" && w.Block != block {
		return false, fmt.Errorf("window %s now holds %s, not %s", w.Label, w.Block, block)
	}
	target := w.ID
	if target == "" {
		target = w.Label
	}
	if _, err := r.run(ctx, "window", "close", target, "-s", session); err != nil {
		if notFound(err) {
			return false, nil
		}
		return false, err
	}
	if remaining, err := r.listWindows(ctx, session); err == nil && len(remaining) == 0 {
		_, _ = r.run(ctx, "kill", session)
	}
	return true, nil
}
