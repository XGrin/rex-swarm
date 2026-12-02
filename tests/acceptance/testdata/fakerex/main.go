// Command fakerex is a process-level stand-in for the Rex CLI used by the
// acceptance tests. It records sessions, windows and foreground pids in a JSON
// file named by REX_FAKE_STATE, and it never starts a pane's program: tests run
// the real swarm binary while no harness process is launched. The window API
// answers the calls that open and close the sidebar pane.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

type session struct {
	ID    string `json:"session_id"`
	Label string `json:"label"`
	Dir   string `json:"dir"`
}

type window struct {
	ID      string   `json:"window_id,omitempty"`
	Session string   `json:"session"`
	Label   string   `json:"label"`
	Block   string   `json:"block"`
	PID     int      `json:"pid"`
	Command []string `json:"command,omitempty"`
	Marker  string   `json:"marker,omitempty"`
	CWD     string   `json:"cwd,omitempty"`
	State   string   `json:"state"`
	Capture string   `json:"capture,omitempty"`
	// Panes are the blocks a split added to the window beside Block, newest
	// last. Like every program, theirs is never started.
	Panes []pane `json:"panes,omitempty"`
}

// pane is one block that a split added to a window.
type pane struct {
	ID      string   `json:"block_id"`
	Label   string   `json:"label"`
	Command []string `json:"command,omitempty"`
}

type state struct {
	Sessions []session `json:"sessions"`
	Windows  []window  `json:"windows"`
	Next     int       `json:"next"`
}

func statePath() string {
	p := os.Getenv("REX_FAKE_STATE")
	if p == "" {
		fmt.Fprintln(os.Stderr, "REX_FAKE_STATE is not set")
		os.Exit(1)
	}
	return p
}

func load() *state {
	raw, err := os.ReadFile(statePath())
	if err != nil {
		if os.IsNotExist(err) {
			return &state{Next: 1}
		}
		fail("read state: %v", err)
	}
	st := &state{}
	if err := json.Unmarshal(raw, st); err != nil {
		fail("decode state: %v", err)
	}
	if st.Next < 1 {
		st.Next = 1
	}
	return st
}

func save(st *state) {
	raw, err := json.Marshal(st)
	if err != nil {
		fail("encode state: %v", err)
	}
	path := statePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		fail("create state dir: %v", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		fail("write state: %v", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		fail("publish state: %v", err)
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

func emit(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		fail("encode output: %v", err)
	}
	fmt.Println(string(raw))
}

// flagValue returns the value after name and whether it was present.
func flagValue(args []string, name string) (string, bool) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == name {
			return args[i+1], true
		}
	}
	return "", false
}

func tail(args []string) []string {
	for i, a := range args {
		if a == "--" {
			return args[i+1:]
		}
	}
	return nil
}

func (st *state) session(label string) *session {
	for i := range st.Sessions {
		if st.Sessions[i].Label == label {
			return &st.Sessions[i]
		}
	}
	return nil
}

func (st *state) sessionByID(id string) *session {
	for i := range st.Sessions {
		if st.Sessions[i].ID == id {
			return &st.Sessions[i]
		}
	}
	return nil
}

func (st *state) windowByBlock(block string) *window {
	for i := range st.Windows {
		if st.Windows[i].Block == block {
			return &st.Windows[i]
		}
	}
	return nil
}

func (st *state) windowIn(sessionID, label string) *window {
	for i := range st.Windows {
		if st.Windows[i].Session == sessionID && st.Windows[i].Label == label {
			return &st.Windows[i]
		}
	}
	return nil
}

// addWindow creates one window holding one block. Rex.Launch gets its initial
// window from "new --window" and later windows from "window new", so both
// commands create windows through here and report the same shape.
func (st *state) addWindow(sessionID, label string, command []string) window {
	n := st.Next
	st.Next++
	win := window{
		ID:      fmt.Sprintf("w%d", n),
		Session: sessionID,
		Label:   label,
		Block:   fmt.Sprintf("b%d", n),
		PID:     5000 + n,
		Command: command,
		State:   "idle",
	}
	st.Windows = append(st.Windows, win)
	return win
}

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		fail("missing command")
	}
	st := load()
	switch args[0] {
	case "ls":
		var out []map[string]string
		for _, s := range st.Sessions {
			out = append(out, map[string]string{"session_id": s.ID, "label": s.Label})
		}
		emit(map[string]any{"sessions": out})
	case "new":
		if len(args) < 2 {
			fail("new needs a label")
		}
		label := args[1]
		s := st.session(label)
		if s == nil {
			dir, _ := flagValue(args, "-c")
			s = &session{ID: fmt.Sprintf("s%d", st.Next), Label: label, Dir: dir}
			st.Next++
			st.Sessions = append(st.Sessions, *s)
			save(st)
		}
		windowName, hasWindow := flagValue(args, "--window")
		if !hasWindow {
			emit(map[string]string{"session_id": s.ID})
			return
		}
		win := st.windowIn(s.ID, windowName)
		if win == nil {
			created := st.addWindow(s.ID, windowName, tail(args))
			win = &created
			save(st)
		}
		emit(map[string]any{
			"session_id": s.ID,
			"initial_windows": []map[string]any{{
				"window_id": win.ID,
				"block_ids": []string{win.Block},
				"revision":  1,
			}},
		})
	case "window":
		windowCommand(st, args)
	case "block":
		blockCommand(st, args)
	case "api":
		apiCommand(st, args)
	case "capture":
		block, ok := flagValue(args, "-b")
		if !ok {
			fail("capture needs -b")
		}
		w := st.windowByBlock(block)
		if w == nil {
			fail("block %s not found", block)
		}
		fmt.Print(w.Capture)
	case "send":
		block, ok := flagValue(args, "-b")
		if !ok {
			fail("send needs -b")
		}
		w := st.windowByBlock(block)
		if w == nil {
			fail("block %s not found", block)
		}
		w.State = "working"
		save(st)
	case "send-key":
		// The acceptance tests never run a real agent, so Enter is a no-op.
	default:
		fail("unknown command %q", args[0])
	}
}

func windowCommand(st *state, args []string) {
	if len(args) < 2 {
		fail("window needs a subcommand")
	}
	switch args[1] {
	case "ls":
		sessionID, _ := flagValue(args, "-s")
		type w struct {
			Label string `json:"label"`
			Block string `json:"focused_block_id"`
		}
		out := []w{}
		for _, win := range st.Windows {
			if win.Session == sessionID {
				out = append(out, w{Label: win.Label, Block: win.Block})
			}
		}
		emit(map[string]any{"windows": out})
	case "new":
		if len(args) < 3 {
			fail("window new needs a name")
		}
		label := args[2]
		sessionID, ok := flagValue(args, "-s")
		if !ok {
			fail("window new needs -s")
		}
		if st.sessionByID(sessionID) == nil {
			fail("session %s not found", sessionID)
		}
		if st.windowIn(sessionID, label) != nil {
			fail("window %s already exists", label)
		}
		win := st.addWindow(sessionID, label, tail(args))
		save(st)
		emit(map[string]any{
			"window_id": win.ID,
			"block_ids": []string{win.Block},
			"revision":  1,
		})
	case "close":
		if len(args) < 3 {
			fail("window close needs a name")
		}
		label := args[2]
		sessionID, _ := flagValue(args, "-s")
		idx := -1
		for i, win := range st.Windows {
			if win.Session == sessionID && (win.Label == label || win.ID == label) {
				idx = i
				break
			}
		}
		if idx < 0 {
			fail("window %s not found", label)
		}
		st.Windows = append(st.Windows[:idx], st.Windows[idx+1:]...)
		save(st)
	default:
		fail("unknown window subcommand %q", args[1])
	}
}

func blockCommand(st *state, args []string) {
	if len(args) >= 2 && args[1] == "close" {
		if len(args) < 3 {
			fail("block close needs a block")
		}
		if i, w := st.pane(args[2]); w != nil {
			w.Panes = append(w.Panes[:i], w.Panes[i+1:]...)
			save(st)
			return
		}
		fail("block %s not found", args[2])
	}
	if len(args) < 2 || args[1] != "call" {
		fail("block needs the call subcommand")
	}
	block, ok := flagValue(args, "-b")
	if !ok {
		fail("block call needs -b")
	}
	w := st.windowByBlock(block)
	if w == nil {
		fail("block %s not found", block)
	}
	call := tail(args)
	if len(call) == 0 {
		fail("block call needs a method after --")
	}
	switch call[0] {
	case "process":
		emit(map[string]any{"child": map[string]int{"pid": w.PID}, "foreground": map[string]any{"pid": w.PID, "cwd": w.CWD}})
	case "program_status":
		emit(map[string]any{"records": []map[string]any{{
			"id": "", "state": w.State, "owner": map[string]int{"pid": w.PID},
		}}})
	default:
		fail("unknown block method %q", strings.Join(call, " "))
	}
}

// pane returns where a split's block is: its place in the panes of its window,
// or a nil window when no split added it.
func (st *state) pane(block string) (int, *window) {
	for i := range st.Windows {
		for j := range st.Windows[i].Panes {
			if st.Windows[i].Panes[j].ID == block {
				return j, &st.Windows[i]
			}
		}
	}
	return 0, nil
}

// sessionOf resolves the target of an API call: a session, or a block of one.
func (st *state) sessionOf(target string) *session {
	if s := st.sessionByID(target); s != nil {
		return s
	}
	if w := st.windowByBlock(target); w != nil {
		return st.sessionByID(w.Session)
	}
	if _, w := st.pane(target); w != nil {
		return st.sessionByID(w.Session)
	}
	return nil
}

// apiCommand answers "api call -s TARGET METHOD [JSON]" with what Rex answers
// to the calls that toggle the sidebar pane.
func apiCommand(st *state, args []string) {
	if len(args) == 4 && args[1] == "call" && args[2] == "session.create" {
		var req struct {
			Label   string         `json:"label"`
			Windows []markedWindow `json:"initial_windows"`
		}
		if err := json.Unmarshal([]byte(args[3]), &req); err != nil || len(req.Windows) != 1 {
			fail("invalid session.create request")
		}
		s := session{ID: fmt.Sprintf("s%d", st.Next), Label: req.Label}
		st.Next++
		st.Sessions = append(st.Sessions, s)
		win := addMarkedWindow(st, s.ID, req.Windows[0])
		emit(map[string]any{"session_id": s.ID, "initial_windows": []map[string]any{win}})
		return
	}
	target, _ := flagValue(args, "-s")
	if len(args) < 5 || args[1] != "call" || target == "" {
		fail("api call needs -s and a method")
	}
	s := st.sessionOf(target)
	if s == nil {
		fail("session %s not found", target)
	}
	switch args[4] {
	case "session.view":
		emit(st.view(s.ID))
	case "session.new_window":
		var req markedWindow
		if len(args) < 6 || json.Unmarshal([]byte(args[5]), &req) != nil {
			fail("invalid session.new_window request")
		}
		emit(addMarkedWindow(st, s.ID, req))
	case "session.new_split":
		if len(args) < 6 {
			fail("session.new_split needs a request")
		}
		newSplit(st, s.ID, args[5])
	default:
		fail("unknown api method %q", args[4])
	}
}

type markedWindow struct {
	Label  string `json:"window_label"`
	Layout struct {
		Block struct {
			Label   string `json:"label"`
			Options struct {
				Command []string `json:"command"`
				CWD     string   `json:"cwd"`
			} `json:"options"`
		} `json:"block"`
	} `json:"layout"`
}

func addMarkedWindow(st *state, session string, req markedWindow) map[string]any {
	pane := req.Layout.Block
	win := st.addWindow(session, req.Label, pane.Options.Command)
	st.Windows[len(st.Windows)-1].Marker = pane.Label
	st.Windows[len(st.Windows)-1].CWD = pane.Options.CWD
	save(st)
	if os.Getenv("REX_FAKE_INTERRUPT_LAUNCH") == "1" {
		// The Rex call has acted, but the CLI cannot read its reply or register.
		parent := os.Getppid()
		if parent <= 1 {
			fail("starter is already gone")
		}
		if err := syscall.Kill(parent, syscall.SIGKILL); err != nil {
			fail("interrupt starter: %v", err)
		}
	}
	return map[string]any{"window_id": win.ID, "block_ids": []string{win.Block}, "revision": st.Next}
}

// newSplit adds a pane to the window whose layout the anchor names, as Rex
// adds a block for the layout of a session.new_split request.
func newSplit(st *state, session, request string) {
	var req struct {
		AnchorID string `json:"anchor_id"`
		Layout   struct {
			Block struct {
				Label   string `json:"label"`
				Options struct {
					Command []string `json:"command"`
				} `json:"options"`
			} `json:"block"`
		} `json:"layout"`
	}
	if err := json.Unmarshal([]byte(request), &req); err != nil {
		fail("decode session.new_split: %v", err)
	}
	var win *window
	for i := range st.Windows {
		if st.Windows[i].Session == session && (st.Windows[i].Block == req.AnchorID || splitID(&st.Windows[i]) == req.AnchorID) {
			win = &st.Windows[i]
		}
	}
	if win == nil {
		fail("anchor %s not found in %s", req.AnchorID, session)
	}
	n := st.Next
	st.Next++
	added := pane{ID: fmt.Sprintf("b%d", n), Label: req.Layout.Block.Label, Command: req.Layout.Block.Options.Command}
	win.Panes = append(win.Panes, added)
	save(st)
	emit(map[string]any{
		"anchor_id": req.AnchorID, "block_ids": []string{added.ID}, "split_ids": []string{splitID(win)}, "revision": n,
	})
}

// viewBlock is one block of a layer.
type viewBlock struct {
	BlockID string `json:"block_id"`
	Label   string `json:"label"`
}

// viewLayout is a node of a layer's layout: a block, or a split of two.
type viewLayout struct {
	Rect    [4]float64 `json:"rect"`
	BlockID string     `json:"block_id,omitempty"`
	Split   *viewSplit `json:"split,omitempty"`
}

type viewSplit struct {
	SplitID   string     `json:"split_id"`
	Direction string     `json:"direction"`
	Ratio     float64    `json:"ratio"`
	Before    viewLayout `json:"before"`
	After     viewLayout `json:"after"`
}

// view is session.view for one session: its windows, each as one tiled layer
// that holds the window's block and, to its right, the panes its splits added.
func (st *state) view(session string) map[string]any {
	var windows []map[string]any
	for _, win := range st.Windows {
		if win.Session != session {
			continue
		}
		layout := viewLayout{Rect: [4]float64{0, 0, 1, 1}, BlockID: win.Block}
		label := win.Label
		if win.Marker != "" {
			label = win.Marker
		}
		blocks := []viewBlock{{win.Block, label}}
		// Each split takes a quarter of the layout it divides.
		for i, p := range win.Panes {
			blocks = append(blocks, viewBlock{p.ID, p.Label})
			layout = viewLayout{
				Rect: layout.Rect,
				Split: &viewSplit{
					SplitID: splitName(win.ID, i+1), Direction: "horizontal", Ratio: 0.75,
					Before: layout,
					After:  viewLayout{Rect: [4]float64{layout.Rect[0] + 0.75*layout.Rect[2], 0, 0.25 * layout.Rect[2], 1}, BlockID: p.ID},
				},
			}
		}
		windows = append(windows, map[string]any{
			"window_id": win.ID, "label": win.Label, "focused_block_id": win.Block,
			"layers": []map[string]any{{
				"layer_id": "layer-" + win.ID, "kind": "tiled", "bounds": [4]float64{0, 0, 1, 1},
				"layout": layout, "blocks": blocks,
			}},
		})
	}
	return map[string]any{"session_id": session, "windows": windows}
}

// splitName is the id of the n-th split of a window.
func splitName(window string, n int) string { return fmt.Sprintf("sp-%s-%d", window, n) }

// splitID is the id of the root split of a window's layout, which its panes
// all hang under and so the anchor that divides the whole window.
func splitID(w *window) string { return splitName(w.ID, len(w.Panes)) }
