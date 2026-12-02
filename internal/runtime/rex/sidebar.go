package rex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/gofrs/flock"
)

const (
	shellFlavor = "com.superlogical.terminal.shell"
	// sidebarShare is the part of the tab its layout keeps. The sidebar takes
	// the rest on its right.
	sidebarShare = 0.75
)

// ToggleSidebar opens the sidebar pane of the tab that holds originBlock, or
// closes it when it is open, and reports whether the pane is open afterwards.
// The pane is labeled sidebarLabel and runs command.
//
// The pane takes the right quarter of the tab at full height: the split
// divides the tab's whole tiled layout, and focus stays where it was.
//
// A pane is the sidebar when r.SidebarRecords holds the record of its creation
// and the tab of originBlock shows it, whatever runs in it. So any pane of the
// tab toggles it, and a same-named pane without a record, here or in another
// tab, is never closed: a sidebar opens beside it. The record goes when the
// pane goes.
//
// A pane is recorded once Rex has answered the request for it. A request that
// fails or whose answer does not arrive returns the error and records nothing.
// A pane that opened but could not be recorded is closed again, and the error
// says so.
//
// Toggles that share the file take turns: one that starts while another runs
// waits up to r.Timeout for it.
func (r *Rex) ToggleSidebar(ctx context.Context, originBlock, sidebarLabel string, command []string) (opened bool, err error) {
	switch {
	case originBlock == "":
		return false, errors.New("sidebar: origin block is empty; it must be the REX_BLOCK of a pane")
	case sidebarLabel == "" || len(command) == 0:
		return false, fmt.Errorf("sidebar: label %q and command %q are both required", sidebarLabel, command)
	case r.SidebarRecords == "":
		return false, errors.New("sidebar: Rex.SidebarRecords is empty; it must name the file that records the opened panes")
	}
	unlock, err := r.lockSidebar(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()

	records, err := readSidebarRecords(r.SidebarRecords)
	if err != nil {
		return false, err
	}
	out, err := r.api(ctx, originBlock, "session.view", nil)
	if err != nil {
		return false, fmt.Errorf("sidebar: viewing the session of %s: %w", originBlock, err)
	}
	var view sessionView
	if err := json.Unmarshal(out, &view); err != nil || view.SessionID == "" {
		return false, fmt.Errorf("rex session.view: unreadable output %q", out)
	}
	tab := view.window(originBlock)
	if tab == nil {
		return false, fmt.Errorf("sidebar: block %s is in no window of %s", originBlock, view.SessionID)
	}

	shown, keep := inTab(records.Panes, view, tab)
	if len(shown) > 0 {
		for _, record := range shown {
			if _, err := r.run(ctx, "block", "close", record.Block, "-s", record.Session); err != nil && !notFound(err) {
				return false, fmt.Errorf("sidebar: closing %s: %w", record.Block, err)
			}
		}
		return false, writeSidebarRecords(r.SidebarRecords, sidebarRecords{Panes: keep})
	}

	var layout viewLayout
	for i := range tab.Layers {
		if tab.Layers[i].Kind == "tiled" {
			layout = tab.Layers[i].Layout
		}
	}
	anchor := layout.anchor()
	if anchor == "" {
		return false, fmt.Errorf("sidebar: tab %s in %s has no layout to split", tab.WindowID, view.SessionID)
	}
	out, err = r.api(ctx, view.SessionID, "session.new_split", splitRequest{
		AnchorID: anchor, Direction: "horizontal", Side: "after", Ratio: sidebarShare,
		Layout: layoutBlock{Block: shellBlock{
			Flavor: shellFlavor, Label: sidebarLabel, Options: shellOptions{Command: command},
		}},
	})
	if err != nil {
		return false, fmt.Errorf("sidebar: splitting %s: %w", anchor, err)
	}
	var created struct {
		BlockIDs []string `json:"block_ids"`
	}
	if err := json.Unmarshal(out, &created); err != nil || len(created.BlockIDs) != 1 {
		return false, fmt.Errorf("rex session.new_split: unreadable output %q", out)
	}
	// Rex answered, so the pane it named is the sidebar's.
	record := sidebarRecord{Session: view.SessionID, Block: created.BlockIDs[0]}
	if err := writeSidebarRecords(r.SidebarRecords, sidebarRecords{Panes: append(keep, record)}); err != nil {
		// Leave no pane behind that no record names.
		if _, closeErr := r.run(ctx, "block", "close", record.Block, "-s", record.Session); closeErr != nil && !notFound(closeErr) {
			return false, fmt.Errorf("%w; closing the pane %s it opened again: %w", err, record.Block, closeErr)
		}
		return false, fmt.Errorf("%w; the pane %s it opened was closed again", err, record.Block)
	}
	return true, nil
}

// lockSidebar lets one toggle of the panes recorded in r.SidebarRecords run at
// a time, in this process and in any other: two that start together would
// read the same records and both open a pane. It waits up to r.Timeout for the
// toggle in progress. The lock ends when the returned function runs or the
// process exits.
func (r *Rex) lockSidebar(ctx context.Context) (func(), error) {
	path := r.SidebarRecords + ".lock"
	fl := flock.New(path, flock.SetPermissions(0o600))
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	ok, err := fl.TryLockContext(ctx, 5*time.Millisecond)
	if ok {
		return func() { _ = fl.Close() }, nil
	}
	_ = fl.Close()
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil, fmt.Errorf("sidebar: waiting for another toggle to release %s: %w", path, err)
	}
	return nil, fmt.Errorf("sidebar: locking %s: %w", path, err)
}

// sidebarRecords is the content of the records file.
type sidebarRecords struct {
	Panes []sidebarRecord `json:"panes"`
}

// sidebarRecord names a pane ToggleSidebar opened: the session that holds it
// and its block.
type sidebarRecord struct {
	Session string `json:"session"`
	Block   string `json:"block"`
}

// inTab splits the records of the session in view. shown are those whose pane
// the tab holds, which are the tab's sidebar panes. keep holds the records to
// keep afterwards: those of other sessions, and those whose pane is in another
// tab of this session. A record whose pane is gone is in neither.
func inTab(records []sidebarRecord, view sessionView, tab *viewWindow) (shown, keep []sidebarRecord) {
	for _, record := range records {
		if record.Session == view.SessionID {
			if tab.has(record.Block) {
				shown = append(shown, record)
				continue
			}
			if view.window(record.Block) == nil {
				continue // The pane is gone, and so is its record.
			}
		}
		// Another session's pane, or one that another tab of this session shows.
		keep = append(keep, record)
	}
	return shown, keep
}

// readSidebarRecords reads the records in path. No file yet means that nothing
// has been recorded.
func readSidebarRecords(path string) (sidebarRecords, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return sidebarRecords{}, nil
	}
	if err != nil {
		return sidebarRecords{}, fmt.Errorf("sidebar: reading pane records %s: %w", path, err)
	}
	var records sidebarRecords
	if err := json.Unmarshal(raw, &records); err != nil {
		return sidebarRecords{}, fmt.Errorf("sidebar: pane records %s: %w", path, err)
	}
	return records, nil
}

// writeSidebarRecords replaces the records in path with records, the panes as
// a list even when there are none. It writes the file beside path and renames
// it over, so a toggle never reads a half-written list. The file it wrote is
// removed when the rename fails.
func writeSidebarRecords(path string, records sidebarRecords) error {
	if records.Panes == nil {
		records.Panes = []sidebarRecord{}
	}
	raw, err := json.Marshal(records)
	if err != nil {
		return fmt.Errorf("sidebar: pane records %s: %w", path, err)
	}
	tmp := path + ".tmp"
	err = os.WriteFile(tmp, append(raw, '\n'), 0o600)
	if err == nil {
		if err = os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
		}
	}
	if err != nil {
		return fmt.Errorf("sidebar: writing pane records %s: %w", path, err)
	}
	return nil
}

// sessionView is the result of session.view down to the panes.
type sessionView struct {
	SessionID string       `json:"session_id"`
	Windows   []viewWindow `json:"windows"`
}

type viewWindow struct {
	WindowID string      `json:"window_id"`
	Label    string      `json:"label"`
	Layers   []viewLayer `json:"layers"`
}

// has reports whether the window shows block in any of its layers.
func (w *viewWindow) has(block string) bool {
	for _, layer := range w.Layers {
		for _, pane := range layer.Blocks {
			if pane.BlockID == block {
				return true
			}
		}
	}
	return false
}

// viewLayer is one layer of a window. The layer of kind "tiled" holds the
// window's layout and fills the window; the others float above it.
type viewLayer struct {
	Kind   string      `json:"kind"`
	Layout viewLayout  `json:"layout"`
	Blocks []viewBlock `json:"blocks"`
}

type viewBlock struct {
	BlockID string `json:"block_id"`
	Label   string `json:"label"`
}

// viewLayout is the root of a layer's layout tree: one block, or a split that
// holds everything under it.
type viewLayout struct {
	BlockID string `json:"block_id"`
	Split   *struct {
		SplitID string `json:"split_id"`
	} `json:"split"`
}

// anchor is what session.new_split divides to span the whole layer: the top
// split, or the only block of a layer that has no split.
func (l viewLayout) anchor() string {
	if l.Split != nil {
		return l.Split.SplitID
	}
	return l.BlockID
}

// window returns the window that shows block in any of its layers.
func (v sessionView) window(block string) *viewWindow {
	for i := range v.Windows {
		if v.Windows[i].has(block) {
			return &v.Windows[i]
		}
	}
	return nil
}

// splitRequest is the session.new_split request that opens the sidebar. The
// anchor keeps sidebarShare of the tab, the new pane takes the rest on its
// right, and focus stays where it was.
type splitRequest struct {
	AnchorID  string      `json:"anchor_id"`
	Direction string      `json:"direction"`
	Side      string      `json:"side"`
	Ratio     float64     `json:"ratio"`
	Focus     bool        `json:"focus"`
	Layout    layoutBlock `json:"layout"`
}

type layoutBlock struct {
	Block shellBlock `json:"block"`
}

// shellBlock is one new terminal: its label and the command it runs.
type shellBlock struct {
	Flavor  string       `json:"flavor"`
	Label   string       `json:"label"`
	Options shellOptions `json:"options"`
}

type shellOptions struct {
	Command []string   `json:"command"`
	Shell   string     `json:"shell,omitempty"`
	Login   *bool      `json:"login,omitempty"`
	CWD     string     `json:"cwd,omitempty"`
	Exit    *shellExit `json:"exit,omitempty"`
}

type shellExit struct {
	OnCompletion bool `json:"on_completion"`
}
