package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gdamore/tcell/v2"

	"rex-swarm/internal/board"
	"rex-swarm/internal/runtime/rex"
	"rex-swarm/internal/sidebar"
	"rex-swarm/internal/sidebar/tui"
)

// sidebarRecords is the file in the swarm directory that records the panes
// swarm sidebar opened. Every toggle of one swarm derives it from the same
// directory, so each one finds the pane the others opened. The file serves
// only to tell the sidebar panes from the others: the board stays read-only.
const sidebarRecords = "sidebar-panes.json"

// newSidebarRex is the Rex that toggles the sidebar pane. Tests replace it.
var newSidebarRex = func(bin string) *rex.Rex { return rex.New(bin) }

// newScreen is the terminal the sidebar panel draws on. Tests replace it.
var newScreen = func() (tui.Screen, error) { return tcell.NewScreen() }

// cmdSidebar opens the sidebar pane beside the layout of the tab that holds
// the caller's pane, or closes it when it is open. The pane runs this
// executable's "sidebar view", told the swarm directory by its absolute path.
func cmdSidebar(c *cli, fs *flag.FlagSet, args []string) error {
	if err := parse(fs, args); err != nil {
		return err
	}
	_, s, err := c.state()
	if err != nil {
		return err
	}
	if s.Swarm == nil {
		return conflict("swarm is not initialized")
	}
	block := c.getenv("REX_BLOCK")
	if block == "" {
		return usageErr("REX_BLOCK is not set; run this inside a Rex terminal")
	}
	dir, err := sidebarDir(c)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	rx := newSidebarRex(c.getenv("SWARM_REX_BIN"))
	rx.SidebarRecords = filepath.Join(dir, sidebarRecords)
	opened, err := rx.ToggleSidebar(context.Background(), block, "Swarm Sidebar "+s.Swarm.ID,
		[]string{exe, "--swarm", dir, "sidebar", "view"})
	if err != nil {
		return &board.Error{Code: board.IOError, Msg: err.Error()}
	}
	if c.json {
		c.print(map[string]any{"ok": true, "open": opened})
		return nil
	}
	if opened {
		fmt.Fprintln(c.out, "sidebar opened; press q in it to close the panel")
		return nil
	}
	fmt.Fprintln(c.out, "sidebar closed")
	return nil
}

// sidebarDir is the swarm directory as an absolute path without symbolic
// links. The pane is told that path, and the pane records are kept beside the
// board in it.
func sidebarDir(c *cli) (string, error) {
	dir, err := filepath.Abs(c.dir)
	if err != nil {
		return "", err
	}
	return resolveDir(dir), nil
}

// cmdSidebarView shows the sidebar panel: a read-only view of the swarm's
// board with its recent events, its members and the graph of its tasks. It is
// what the pane of swarm sidebar runs, and it runs in any terminal.
func cmdSidebarView(c *cli, fs *flag.FlagSet, args []string) error {
	view := fs.String("view", tui.Board.String(), "")
	if err := parse(fs, args); err != nil {
		return err
	}
	start, err := tui.ParseView(*view)
	if err != nil {
		return usageErr("%v", err)
	}
	if c.dir == "" {
		return usageErr("no swarm selected; pass --swarm DIR or set SWARM_DIR")
	}
	reader, err := sidebar.Open(c.dir)
	if err != nil {
		return err
	}
	screen, err := newScreen()
	if err != nil {
		return err
	}
	return tui.New(reader, time.Second, start).Run(screen)
}
