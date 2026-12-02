// Package rex implements runtime.Runtime with the Rex CLI, using the
// behavior measured in P0: OSC 7501 program status for state, the process
// list for ownership, and a separate send and Enter for input.
package rex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"rex-swarm/internal/runtime"
)

type Rex struct {
	Bin string
	// Timeout bounds each rex call, and how long ToggleSidebar waits for a
	// toggle of the same records that is in progress.
	Timeout time.Duration
	// ConfirmWithin is how long Submit waits for the agent to start a turn.
	ConfirmWithin time.Duration
	// StartWithin is how long Launch waits for the program to come up.
	StartWithin time.Duration
	// EnterDelay separates the text from Enter. codex treats input that
	// arrives in one burst as a paste and drops an Enter that follows at once.
	EnterDelay time.Duration
	Poll       time.Duration
	// SidebarRecords is the file where ToggleSidebar records the panes it
	// opens, so that a later toggle can tell them from other panes. Every Rex
	// that toggles the panes of one swarm must name the same file.
	SidebarRecords string
}

func New(bin string) *Rex {
	if bin == "" {
		bin = "rex"
	}
	return &Rex{Bin: bin, Timeout: 5 * time.Second, ConfirmWithin: 5 * time.Second, StartWithin: 20 * time.Second, EnterDelay: time.Second, Poll: 300 * time.Millisecond}
}

// errGone marks a rex call that ran and reported its block as missing.
var errGone = errors.New("block not found")

// call runs "rex CMD... [-s SESSION] -b BLOCK -- TAIL...", where "--"
// keeps TAIL from being read as flags. When session is empty and block is a
// full Rex block ID ("block:..."), pass it as -s so Rex resolves the session
// owning that block even when invoked from another Rex session.
func (r *Rex) call(ctx context.Context, cmd []string, session, block string, tail ...string) ([]byte, error) {
	args := append([]string{}, cmd...)
	if session == "" && strings.HasPrefix(block, "block:") {
		session = block
	}
	if session != "" {
		args = append(args, "-s", session)
	}
	return r.run(ctx, append(append(args, "-b", block, "--"), tail...)...)
}

// run executes rex with an argument list, never through a shell. It returns
// stdout only; stderr goes into the error.
func (r *Rex) run(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	c := exec.CommandContext(ctx, r.Bin, args...)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err == nil {
		return out, nil
	}
	msg := strings.TrimSpace(stderr.String())
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		// The process was killed mid-call: it may already have acted.
		err = ctx.Err()
	case errors.As(err, &exit) && strings.Contains(msg, "not found"):
		err = errGone
	}
	return out, fmt.Errorf("rex %s: %w: %s", args[0], err, msg)
}

// api calls the server API method on session, which may be a block ID naming
// the session that holds it. args is the method's JSON object; Rex adds
// session_id to the request.
func (r *Rex) api(ctx context.Context, session, method string, args any) ([]byte, error) {
	argv := []string{"api", "call"}
	if session != "" {
		argv = append(argv, "-s", session)
	}
	argv = append(argv, method)
	if args != nil {
		raw, err := json.Marshal(args)
		if err != nil {
			return nil, fmt.Errorf("rex api call %s: %w", method, err)
		}
		argv = append(argv, string(raw))
	}
	return r.run(ctx, argv...)
}

var blockCall = []string{"block", "call"}

type statusRecord struct {
	ID    string `json:"id"`
	State string `json:"state"`
	Owner struct {
		PID int `json:"pid"`
	} `json:"owner"`
}

type process struct {
	PID         int    `json:"pid"`
	Name        string `json:"name"`
	InvokedPath string `json:"invoked_path"`
	Argv0       string `json:"argv0"`
	CWD         string `json:"cwd"`
}

type processInfo struct {
	LastExit   json.RawMessage `json:"last_exit"`
	Child      *process        `json:"child"`
	Foreground *process        `json:"foreground"`
	Ancestors  []process       `json:"ancestors"`
}

func notFound(err error) bool { return errors.Is(err, errGone) }

func (r *Rex) Status(ctx context.Context, session, block string) runtime.Status {
	out, err := r.call(ctx, blockCall, session, block, "program_status")
	if notFound(err) {
		return runtime.Status{State: runtime.Exited, Detail: "block is gone"}
	}
	if err != nil {
		return runtime.Status{State: runtime.Unknown, Detail: err.Error()}
	}
	records, err := decodeProgramStatus(out)
	if err != nil {
		return runtime.Status{State: runtime.Unknown, Detail: "unreadable program_status: " + err.Error()}
	}
	st := runtime.Status{State: runtime.Unknown, Detail: "no root status record"}
	for _, rec := range records {
		if rec.ID != "" {
			continue
		}
		st.OwnerPID, st.Detail = rec.Owner.PID, "osc7501 "+rec.State
		switch rec.State {
		case "idle", "done":
			st.State = runtime.Idle
		case "working":
			st.State = runtime.Busy
		case "blocked":
			st.State = runtime.WaitingPermission
		default:
			st.State = runtime.Unknown
		}
	}

	out, err = r.call(ctx, blockCall, session, block, "process")
	if notFound(err) {
		return runtime.Status{State: runtime.Exited, Detail: "block is gone"}
	}
	if err != nil {
		return runtime.Status{State: runtime.Unknown, Detail: err.Error()}
	}
	var proc processInfo
	if err := json.Unmarshal(out, &proc); err != nil {
		return runtime.Status{State: runtime.Unknown, Detail: "unreadable process: " + err.Error()}
	}
	if proc.Foreground != nil {
		st.ForegroundPID = proc.Foreground.PID
	} else if len(proc.LastExit) > 0 && string(proc.LastExit) != "null" {
		// A pane kept open after its program exited still shows the last record.
		return runtime.Status{State: runtime.Exited, OwnerPID: st.OwnerPID, Detail: "program exited: " + string(proc.LastExit)}
	}
	return st
}

func decodeProgramStatus(out []byte) ([]statusRecord, error) {
	var ps struct {
		Records []statusRecord `json:"records"`
	}
	err := json.Unmarshal(out, &ps)
	return ps.Records, err
}

func (r *Rex) Submit(ctx context.Context, session, block, text string) (runtime.SubmitResult, string) {
	if _, err := r.call(ctx, []string{"send"}, session, block, text); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return runtime.Uncertain, "send was interrupted: " + err.Error()
		}
		return runtime.Failed, err.Error()
	}
	select {
	case <-ctx.Done():
		return runtime.Uncertain, "text typed but not submitted: " + ctx.Err().Error()
	case <-time.After(r.EnterDelay):
	}
	if _, err := r.call(ctx, []string{"send-key"}, session, block, "enter"); err != nil {
		return runtime.Uncertain, "text typed but Enter failed: " + err.Error()
	}
	deadline := time.Now().Add(r.ConfirmWithin)
	for time.Now().Before(deadline) {
		st := r.Status(ctx, session, block)
		if st.State == runtime.Busy || st.State == runtime.WaitingPermission {
			return runtime.Sent, ""
		}
		select {
		case <-ctx.Done():
			return runtime.Uncertain, ctx.Err().Error()
		case <-time.After(r.Poll):
		}
	}
	return runtime.Uncertain, "no turn started within " + r.ConfirmWithin.String()
}

// SendKeys sends control keys in order. When "escape" is followed by prompt
// cleanup keys (such as ctrl+u for Claude Code), it waits up to ConfirmWithin
// for the harness to settle back to Idle so restored draft text is cleared
// cleanly instead of racing cancellation.
func (r *Rex) SendKeys(ctx context.Context, session, block string, keys ...string) error {
	for i, key := range keys {
		if _, err := r.call(ctx, []string{"send-key"}, session, block, key); err != nil {
			return err
		}
		if i == len(keys)-1 {
			break
		}
		if key == "escape" {
			deadline := time.Now().Add(r.ConfirmWithin)
			for time.Now().Before(deadline) {
				if r.Status(ctx, session, block).State == runtime.Idle {
					break
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(r.Poll):
				}
			}
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.Poll):
		}
	}
	return nil
}

// SendCommand submits a slash command (for example /clear or /new) using the
// measured two-step send + Enter sequence without waiting for a busy turn.
func (r *Rex) SendCommand(ctx context.Context, session, block, command string) error {
	if _, err := r.call(ctx, []string{"send"}, session, block, command); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(r.EnterDelay):
	}
	if _, err := r.call(ctx, []string{"send-key"}, session, block, "enter"); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(r.Poll):
	}
	return nil
}
