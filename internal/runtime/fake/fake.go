// Package fake is an in-memory Runtime for tests.
package fake

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"rex-swarm/internal/runtime"
)

type Submission struct {
	Block, Text string
}

type KeySend struct {
	Block string
	Keys  []string
}

type Runtime struct {
	mu       sync.Mutex
	statuses map[string]runtime.Status
	results  []runtime.SubmitResult
	// AfterSubmit, if set, replaces the block's status after a submit, the way
	// an agent starts working once it reads the pointer.
	AfterSubmit *runtime.Status
	// DuringSubmit, if set, runs inside Submit, e.g. to change the board
	// while the Monitor waits for the terminal.
	DuringSubmit func()
	Submitted    []Submission
	KeysSent     []KeySend
	CommandsSent []Submission
	Queries      int
	// Launched records every Launch call. Launched programs get pids from
	// 1000 upward and start idle.
	Launched []runtime.LaunchSpec
	// Stopped records every Stop call, in order.
	Stopped []runtime.LaunchSpec
	// Captured records the block of every Capture call, in order.
	Captured []string
	running  map[string]runtime.Terminal
	launches map[string]runtime.LaunchSpec
	captures map[string]string
	programs map[string]string
}

func New() *Runtime {
	return &Runtime{statuses: map[string]runtime.Status{}, running: map[string]runtime.Terminal{}, launches: map[string]runtime.LaunchSpec{}}
}

func (f *Runtime) Find(_ context.Context, spec runtime.LaunchSpec) (runtime.Terminal, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := spec.Session + "/" + f.windowName(spec)
	t, ok := f.running[key]
	if ok && spec.Marker != "" {
		if launched := f.launches[key]; launched.Marker != spec.Marker || launched.Dir != spec.Dir ||
			f.statuses[t.Block].ForegroundPID != t.PID {
			return runtime.Terminal{}, false, fmt.Errorf("window %s does not match its launch", spec.Name)
		}
	}
	return t, ok, nil
}

func (f *Runtime) windowName(spec runtime.LaunchSpec) string {
	if spec.RegisteredBlock != "" && f.running[spec.Session+"/"+spec.LegacyName].Block == spec.RegisteredBlock {
		return spec.LegacyName
	}
	return spec.Name
}

func (f *Runtime) Locate(_ context.Context, block string) (runtime.Terminal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.statuses[block]
	if !ok || st.ForegroundPID == 0 {
		return runtime.Terminal{}, fmt.Errorf("no program is running in %s", block)
	}
	return runtime.Terminal{Block: block, PID: st.ForegroundPID, Program: f.programs[block]}, nil
}

// SetProgram records the foreground program name returned by Locate for block.
func (f *Runtime) SetProgram(block, program string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.programs == nil {
		f.programs = map[string]string{}
	}
	f.programs[block] = program
}

func (f *Runtime) Launch(_ context.Context, spec runtime.LaunchSpec) (runtime.Terminal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Launched = append(f.Launched, spec)
	t := runtime.Terminal{Session: spec.Session, Block: "block:" + spec.Name, PID: 999 + len(f.Launched)}
	key := spec.Session + "/" + spec.Name
	f.running[key] = t
	f.launches[key] = spec
	f.statuses[t.Block] = runtime.Status{State: runtime.Idle, OwnerPID: t.PID, ForegroundPID: t.PID}
	return t, nil
}

func (f *Runtime) Stop(_ context.Context, spec runtime.LaunchSpec, block string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Stopped = append(f.Stopped, spec)
	name := f.windowName(spec)
	key := spec.Session + "/" + name
	t, ok := f.running[key]
	if !ok {
		return false, nil
	}
	if block != "" && t.Block != block {
		return false, fmt.Errorf("window %s now holds %s, not %s", name, t.Block, block)
	}
	delete(f.running, key)
	delete(f.launches, key)
	delete(f.statuses, t.Block)
	return true, nil
}

// RebindWindow makes the window session/name hold term, e.g. to simulate a
// window recreated under the same name after the original one was closed.
func (f *Runtime) RebindWindow(session, name string, term runtime.Terminal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running[session+"/"+name] = term
	delete(f.launches, session+"/"+name)
	f.statuses[term.Block] = runtime.Status{State: runtime.Idle, OwnerPID: term.PID, ForegroundPID: term.PID}
}

func (f *Runtime) Set(block string, st runtime.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses[block] = st
}

// SetCapture makes Capture return text for block, e.g. a quota error the
// Monitor should recognize.
func (f *Runtime) SetCapture(block, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.captures == nil {
		f.captures = map[string]string{}
	}
	f.captures[block] = text
}

// Capture returns at most limit trailing lines of block's scripted text.
func (f *Runtime) Capture(_ context.Context, _, block string, limit int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Captured = append(f.Captured, block)
	text := f.captures[block]
	if limit > 0 {
		lines := strings.Split(text, "\n")
		if len(lines) > limit {
			lines = lines[len(lines)-limit:]
		}
		text = strings.Join(lines, "\n")
	}
	return text, nil
}

// Idle marks block as an idle terminal owned and fronted by pid.
func (f *Runtime) Idle(block string, pid int) {
	f.Set(block, runtime.Status{State: runtime.Idle, OwnerPID: pid, ForegroundPID: pid})
}

// NextResults queues results for the following Submit calls; Sent is the default.
func (f *Runtime) NextResults(r ...runtime.SubmitResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results = append(f.results, r...)
}

func (f *Runtime) Status(_ context.Context, _, block string) runtime.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Queries++
	st, ok := f.statuses[block]
	if !ok {
		return runtime.Status{State: runtime.Unknown, Detail: "no such block"}
	}
	return st
}

func (f *Runtime) Submit(_ context.Context, _, block, text string) (runtime.SubmitResult, string) {
	if f.DuringSubmit != nil {
		f.DuringSubmit()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	res := runtime.Sent
	if len(f.results) > 0 {
		res, f.results = f.results[0], f.results[1:]
	}
	if res != runtime.Failed {
		f.Submitted = append(f.Submitted, Submission{block, text})
		if f.AfterSubmit != nil {
			f.statuses[block] = *f.AfterSubmit
		}
	}
	return res, ""
}

func (f *Runtime) SendKeys(_ context.Context, _, block string, keys ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.KeysSent = append(f.KeysSent, KeySend{Block: block, Keys: slices.Clone(keys)})
	if slices.Contains(keys, "escape") {
		if st, ok := f.statuses[block]; ok && st.State == runtime.Busy {
			st.State = runtime.Idle
			f.statuses[block] = st
		}
	}
	return nil
}

func (f *Runtime) SendCommand(_ context.Context, _, block, command string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.CommandsSent = append(f.CommandsSent, Submission{Block: block, Text: command})
	return nil
}
