// Package runtime is the thin interface Core and the Monitor use to observe
// and wake agent terminals (§11.1).
package runtime

import "context"

// State is a member's terminal state as the Monitor sees it.
type State string

const (
	Idle              State = "idle"
	Busy              State = "busy"
	WaitingPermission State = "waiting_permission"
	// RateLimited is set by the Monitor after a terminal capture matches an
	// adapter's measured quota-error patterns, not by structured status.
	RateLimited State = "rate_limited"
	Exited      State = "exited"
	Unknown     State = "unknown"
)

// Status is one observation of a block. OwnerPID is the process that set the
// status record; ForegroundPID is the process in front of the terminal.
type Status struct {
	State         State
	OwnerPID      int
	ForegroundPID int
	Detail        string
}

// Wakeable reports whether a pointer may be typed into the terminal of the
// process with pid: it must be at rest, and both the status record and the
// foreground process must belong to that process. The pid check stops input
// from reaching a shell or an exited program that left a stale record.
func (s Status) Wakeable(pid int) bool {
	return s.State == Idle && pid > 0 && s.OwnerPID == pid && s.ForegroundPID == pid
}

type SubmitResult string

const (
	// Sent means the text was submitted and the agent started a turn.
	Sent SubmitResult = "sent"
	// Failed means nothing reached the terminal; retrying is safe.
	Failed SubmitResult = "failed"
	// Uncertain means the text may have reached the terminal.
	Uncertain SubmitResult = "uncertain"
)

type Runtime interface {
	Status(ctx context.Context, session, block string) Status
	Submit(ctx context.Context, session, block, text string) (SubmitResult, string)
	// Capture returns at most limit trailing lines of the block's terminal.
	// It is the auxiliary signal the Monitor uses for rate-limit diagnosis;
	// a failed capture is not a state observation.
	Capture(ctx context.Context, session, block string, limit int) (string, error)
}

// Controller is an optional extension of Runtime for in-session control
// actions (soft interrupt keys and context-reset slash commands) that do not
// start a model turn.
type Controller interface {
	// SendKeys sends key names in order. When "escape" is followed by cleanup
	// keys (such as ctrl+u on Claude Code), the implementation waits briefly
	// for the terminal to return to Idle before sending the remaining keys.
	SendKeys(ctx context.Context, session, block string, keys ...string) error
	// SendCommand submits a slash command (text + Enter) without waiting for
	// a busy turn.
	SendCommand(ctx context.Context, session, block, command string) error
}

// LaunchSpec is a program to start in its own terminal. Session and Name
// identify the terminal, so a second launch of the same member finds the
// first one instead of starting another process.
type LaunchSpec struct {
	Session  string
	Name     string
	Dir      string
	Command  []string
	KeepOpen bool
	// Marker is an opaque pane label set atomically with a member launch.
	// Find with a marker requires the exact pane and its expected worktree.
	Marker string
	// CheckMoved also looks for the marker outside the expected session
	// before allowing an operator to retry or cancel an absent launch.
	CheckMoved bool
	// An earlier label is usable only when its window still holds the
	// member's registered block.
	LegacyName      string
	RegisteredBlock string
}

// Terminal is a launched program: where it runs, its process id and, when
// located from a live block, the foreground program name.
type Terminal struct {
	Session string
	Block   string
	PID     int
	Program string
}

type Launcher interface {
	// Find returns the running terminal named by spec, if any. A terminal
	// whose program has exited is an error, not a match.
	Find(ctx context.Context, spec LaunchSpec) (Terminal, bool, error)
	// Launch starts spec and waits until its program is in front.
	Launch(ctx context.Context, spec LaunchSpec) (Terminal, error)
	// Locate returns the program currently in front of block.
	Locate(ctx context.Context, block string) (Terminal, error)
	// Stop closes the window named by spec, but only while that window still
	// holds block; an empty block matches any. A window whose program already
	// exited is still closed. It reports whether a window was closed;
	// stopping one that is already gone is not an error, and a window that
	// now holds another block is refused with an error.
	Stop(ctx context.Context, spec LaunchSpec, block string) (bool, error)
}
