//go:build !windows

package rex

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

const (
	originBlock  = "block:o1"
	sidebarBlock = "block:sb1"
	sidebarLabel = "Swarm Sidebar s1"

	viewCall     = "api call -s block:o1 session.view"
	closeCall    = "block close block:sb1 -s session:S1"
	closeSidebar = `"block close block:sb1 -s session:S1") ;;`
	refuseClose  = `"block close block:sb1 -s session:S1") echo 'Error: permission denied' >&2; exit 1;;`
	refuseSplit  = `"api call -s session:S1 session.new_split "*) echo 'Error: too many blocks (status=409 code=conflict)' >&2; exit 1;;`
	stallSplit   = `"api call -s session:S1 session.new_split "*) exec /bin/sleep 20;;`
	unexpected   = `*) echo "unexpected args: $*" >&2; exit 2;;`

	// How the records file names a pane.
	paneSB1       = `{"session":"session:S1","block":"block:sb1"}`
	paneSB2       = `{"session":"session:S1","block":"block:sb2"}`
	paneX9        = `{"session":"session:S1","block":"block:x9"}`
	paneGone      = `{"session":"session:S1","block":"block:gone"}`
	paneElsewhere = `{"session":"session:S9","block":"block:sb1"}`

	// The records file with nothing recorded.
	noRecords = `{"panes":[]}` + "\n"
)

// recordsFile is the records file holding panes.
func recordsFile(panes string) string {
	return `{"panes":[` + panes + `]}` + "\n"
}

var sidebarCommand = []string{"/opt/swarm/bin/swarm", "sidebar", "view", "--dir", "/tmp/swarm s1"}

// pane is a block as session.view lists it in a layer.
func pane(id, label string) string {
	return fmt.Sprintf(`{"block_id":%q,"label":%q}`, id, label)
}

// tabView is session.view of session S1. layers belong to the tab of the
// origin panes. The other tab shows a pane with the sidebar's label.
func tabView(layers string) string {
	return `{"revision":7,"session_id":"session:S1","label":"swarm-s1","active_window_id":"window:W1","windows":[` +
		`{"window_id":"window:W1","label":"worker@1","focused_block_id":"block:o1","layers":[` + layers + `]},` +
		`{"window_id":"window:W2","label":"worker@2","focused_block_id":"block:x1","layers":[` +
		`{"layer_id":"layer:T2","kind":"tiled","layout":{"rect":[0,0,1,1],"block_id":"block:x1"},` +
		`"blocks":[` + pane("block:x1", "worker@2") + `,` + pane("block:x9", sidebarLabel) + `]}]}]}`
}

// tiledLayer is the layout that fills the tab, with the blocks it shows.
func tiledLayer(layout string, panes ...string) string {
	return `{"layer_id":"layer:T1","kind":"tiled","bounds":[0,0,1,1],"layout":` + layout +
		`,"blocks":[` + strings.Join(panes, ",") + `]}`
}

// strayPane is a floating layer of the origin's tab whose pane carries the
// sidebar's label and runs a shell.
const strayPane = `{"layer_id":"layer:F1","kind":"floating","bounds":[0.1,0.1,0.5,0.5],` +
	`"layout":{"rect":[0,0,1,1],"block_id":"block:f1"},"blocks":[{"block_id":"block:f1","label":"Swarm Sidebar s1"}]}`

// onePane is the layout of a tab with a single pane.
const onePane = `{"rect":[0,0,1,1],"block_id":"block:o1"}`

// nested is the layout of a tab whose root split holds another split, with the
// origin panes under both.
const nested = `{"rect":[0,0,1,1],"split":{"split_id":"split:root","direction":"vertical","ratio":0.5,` +
	`"before":{"rect":[0,0,1,0.5],"split":{"split_id":"split:inner","direction":"horizontal","ratio":0.5,` +
	`"before":{"rect":[0,0,0.5,0.5],"block_id":"block:o1"},"after":{"rect":[0.5,0,0.5,0.5],"block_id":"block:o2"}}},` +
	`"after":{"rect":[0,0.5,1,0.5],"block_id":"block:o3"}}}`

// besideSidebar is layout as the left 75% of the split that holds the sidebar.
func besideSidebar(layout string) string {
	return `{"rect":[0,0,1,1],"split":{"split_id":"split:new","direction":"horizontal","ratio":0.75,"before":` +
		layout + `,"after":{"rect":[0.75,0,0.25,1],"block_id":"block:sb1"}}}`
}

var (
	singlePanes = []string{pane("block:o1", "worker@1")}
	splitPanes  = []string{pane("block:o1", "worker@1"), pane("block:o2", "logs"), pane("block:o3", "build")}
	sb1         = []string{pane(sidebarBlock, sidebarLabel)}

	// closedView and openedView are session.view of session S1 with the tab
	// of the origin pane alone, and with the sidebar pane beside it.
	openedLayers = tiledLayer(besideSidebar(onePane), slices.Concat(singlePanes, sb1)...)
	closedView   = tabView(tiledLayer(onePane, singlePanes...))
	openedView   = tabView(openedLayers)

	// showSingle and showOpen answer session.view with a tab that has no pane
	// with the sidebar's label, and one that has: block:sb1 in the layout and,
	// floating above it, a shell pane that merely carries the label.
	showSingle = showing(originBlock, closedView)
	showOpen   = viewFrom(originBlock, openedLayers+","+strayPane)
)

// showing answers session.view for block with view.
func showing(block, view string) string {
	return `"api call -s ` + block + ` session.view") echo '` + view + `';;`
}

// viewFrom answers session.view for block with the tab of the origin panes
// showing layers.
func viewFrom(block, layers string) string {
	return showing(block, tabView(layers))
}

// splitCall is how the sidebar asks Rex to open its pane beside anchor.
func splitCall(anchor string) string {
	return `api call -s session:S1 session.new_split {"anchor_id":"` + anchor + `","direction":"horizontal",` +
		`"side":"after","ratio":0.75,"focus":false,"layout":{"block":{"flavor":"com.superlogical.terminal.shell",` +
		`"label":"Swarm Sidebar s1","options":{"command":["/opt/swarm/bin/swarm","sidebar","view","--dir","/tmp/swarm s1"]}}}}`
}

// newSplit answers session.new_split with block, the only pane it created.
func newSplit(block string) string {
	return `"api call -s session:S1 session.new_split "*) echo '{"anchor_id":"split:new","block_ids":["` +
		block + `"],"split_ids":["split:new"],"revision":8}';;`
}

// callLog checks the invocations the stubbed rex receives, in order.
type callLog struct {
	t    *testing.T
	path string
	seen int
}

func newCallLog(t *testing.T, path string) *callLog {
	t.Helper()
	return &callLog{t: t, path: path}
}

// want fails unless the calls since the last check are exactly want.
func (c *callLog) want(want ...string) {
	c.t.Helper()
	raw, err := os.ReadFile(c.path)
	if err != nil && !os.IsNotExist(err) {
		c.t.Fatal(err)
	}
	var lines []string
	if len(raw) > 0 {
		lines = strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	}
	got := lines[min(c.seen, len(lines)):]
	c.seen = len(lines)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		c.t.Fatalf("rex calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// wantRecords fails unless the records file holds exactly content, which is
// empty when the file is absent.
func wantRecords(t *testing.T, records, content string) {
	t.Helper()
	raw, err := os.ReadFile(records)
	if content == "" {
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("records file = %q, %v, want it absent", raw, err)
		}
		return
	}
	if err != nil || string(raw) != content {
		t.Fatalf("records file = %q, %v, want %q", raw, err, content)
	}
}

// layoutCases are the tabs the stateful stubs start from: a single pane, and a
// tab whose root split holds another split.
var layoutCases = []struct {
	name, closed, open, anchor string
	panes                      []string
}{
	{"single pane", onePane, besideSidebar(onePane), "block:o1", singlePanes},
	{"split tab", nested, besideSidebar(nested), "split:root", splitPanes},
}

func TestToggleSidebarTogglesThePaneOfItsOwnTab(t *testing.T) {
	ctx := context.Background()
	for _, tc := range layoutCases {
		t.Run(tc.name, func(t *testing.T) {
			dir, state := t.TempDir(), t.TempDir()
			records := filepath.Join(dir, "panes.json")
			views := map[string]string{
				"base": tabView(tiledLayer(tc.closed, tc.panes...) + "," + strayPane),
				"open": tabView(tiledLayer(tc.open, slices.Concat(tc.panes, sb1)...) + "," + strayPane),
			}
			for name, view := range views {
				if err := os.WriteFile(filepath.Join(state, name+".json"), []byte(view), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// The stub is a Rex whose tab has the sidebar pane while the file
			// "open" exists. It refuses to split while a pane is on record, as
			// no pane is recorded before Rex answers.
			r, log := stub(t, `case "$*" in
"api call -s block:o1 session.view")
  if [ -f "`+state+`/open" ]; then cat "`+state+`/open.json"; else cat "`+state+`/base.json"; fi;;
"api call -s session:S1 session.new_split "*)
  if grep -q block: "`+records+`" 2>/dev/null; then echo 'a pane was on record before Rex answered' >&2; exit 1; fi
  touch "`+state+`/open"
  echo '{"anchor_id":"split:new","block_ids":["block:sb1"],"split_ids":["split:new"],"revision":8}';;
"block close block:sb1 -s session:S1") rm -f "`+state+`/open";;
`+unexpected+`
esac`)
			r.SidebarRecords = records
			calls := newCallLog(t, log)

			// Open: the pane splits the whole tab beside its root, and the
			// block of Rex's answer goes into the records. The same-named
			// panes, floating here and in the other tab, are neither closed nor
			// a reason to hold back.
			if opened, err := r.ToggleSidebar(ctx, originBlock, sidebarLabel, sidebarCommand); err != nil || !opened {
				t.Fatalf("open = %v, %v", opened, err)
			}
			calls.want(viewCall, splitCall(tc.anchor))
			wantRecords(t, records, recordsFile(paneSB1))

			// Close: the recorded pane goes, and so does its record.
			if opened, err := r.ToggleSidebar(ctx, originBlock, sidebarLabel, sidebarCommand); err != nil || opened {
				t.Fatalf("close = %v, %v", opened, err)
			}
			calls.want(viewCall, closeCall)
			wantRecords(t, records, noRecords)

			// The tab is as it was, so the next call opens the pane again.
			if opened, err := r.ToggleSidebar(ctx, originBlock, sidebarLabel, sidebarCommand); err != nil || !opened {
				t.Fatalf("reopen = %v, %v", opened, err)
			}
			calls.want(viewCall, splitCall(tc.anchor))
			wantRecords(t, records, recordsFile(paneSB1))

			// The adapter puts the records file and its lock in the directory
			// it was given, and nothing else.
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			var files []string
			for _, entry := range entries {
				files = append(files, entry.Name())
			}
			if want := []string{"panes.json", "panes.json.lock"}; !slices.Equal(files, want) {
				t.Fatalf("%s holds %v, want %v", dir, files, want)
			}
		})
	}
}

// toggleCase is one stubbed Rex, given as the arms of a case over its
// arguments, and what ToggleSidebar must do with it. records is the content of
// the records file before the call and after what it must hold afterwards;
// either is empty when the file is absent. wantErr is empty on success.
type toggleCase struct {
	name      string
	origin    string
	records   string
	body      string
	opened    bool
	wantErr   string
	wantCalls []string
	after     string
}

func runToggleCases(t *testing.T, cases []toggleCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			records := filepath.Join(t.TempDir(), "panes.json")
			if tc.records != "" {
				if err := os.WriteFile(records, []byte(tc.records), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r, log := stub(t, "case \"$*\" in\n"+tc.body+"\nesac")
			r.SidebarRecords = records
			origin, calls := tc.origin, newCallLog(t, log)
			if origin == "" {
				origin = originBlock
			}
			opened, err := r.ToggleSidebar(context.Background(), origin, sidebarLabel, sidebarCommand)
			if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("ToggleSidebar error = %v, want one mentioning %q", err, tc.wantErr)
			}
			if opened != tc.opened {
				t.Fatalf("ToggleSidebar opened = %v (err %v), want %v", opened, err, tc.opened)
			}
			calls.want(tc.wantCalls...)
			wantRecords(t, records, tc.after)
		})
	}
}

func TestToggleSidebarClosesPanesByTheirRecord(t *testing.T) {
	showFromLogs := viewFrom("block:o2", tiledLayer(besideSidebar(nested), slices.Concat(splitPanes, sb1)...)+","+strayPane)
	showFromOtherTab := viewFrom("block:x1", tiledLayer(onePane, singlePanes...))
	runToggleCases(t, []toggleCase{
		{
			// The record is all the toggle needs: nothing else is asked.
			name:      "with nothing else in the tab",
			records:   recordsFile(paneSB1),
			body:      showing(originBlock, openedView) + "\n" + closeSidebar + "\n" + unexpected,
			wantCalls: []string{viewCall, closeCall},
			after:     noRecords,
		},
		{
			name:      "another Rex closes the pane the first one opened",
			records:   recordsFile(paneSB1),
			body:      showOpen + "\n" + closeSidebar + "\n" + unexpected,
			wantCalls: []string{viewCall, closeCall},
			after:     noRecords,
		},
		{
			name:      "any pane of the tab toggles it",
			origin:    "block:o2",
			records:   recordsFile(paneSB1),
			body:      showFromLogs + "\n" + closeSidebar + "\n" + unexpected,
			wantCalls: []string{"api call -s block:o2 session.view", closeCall},
			after:     noRecords,
		},
		{
			// The view puts block:x9 in the other tab, so the record stays.
			name:      "a recorded pane of another tab stays that tab's",
			records:   recordsFile(paneX9),
			body:      showSingle + "\n" + newSplit(sidebarBlock) + "\n" + unexpected,
			opened:    true,
			wantCalls: []string{viewCall, splitCall("block:o1")},
			after:     recordsFile(paneX9 + "," + paneSB1),
		},
		{
			name:      "and is toggled from there",
			origin:    "block:x1",
			records:   recordsFile(paneX9),
			body:      showFromOtherTab + "\n" + `"block close block:x9 -s session:S1") ;;` + "\n" + unexpected,
			wantCalls: []string{"api call -s block:x1 session.view", "block close block:x9 -s session:S1"},
			after:     noRecords,
		},
		{
			name:      "a Rex with records elsewhere opens a pane beside it",
			records:   recordsFile(paneElsewhere),
			body:      showOpen + "\n" + newSplit("block:sb2") + "\n" + unexpected,
			opened:    true,
			wantCalls: []string{viewCall, splitCall("split:new")},
			after:     recordsFile(paneElsewhere + "," + paneSB2),
		},
		{
			// Someone closed the pane between the view and the close:
			// nothing is left to do, and the record goes with the pane.
			name:      "a pane closed meanwhile",
			records:   recordsFile(paneSB1),
			body:      showOpen + "\n" + `"block close block:sb1 -s session:S1") echo 'Error: block target "block:sb1" not found' >&2; exit 3;;`,
			wantCalls: []string{viewCall, closeCall},
			after:     noRecords,
		},
	})
}

func TestToggleSidebarLeavesSameNamedPanesThatNoRecordNames(t *testing.T) {
	// The tab holds block:sb1 with the sidebar's label and no record, and the
	// stub has an answer for what runs in it. That answer is never asked for:
	// the pane is not the sidebar's, so a new one opens beside it.
	for _, tc := range []struct{ name, process string }{
		{"kept open after a program exited", `{"last_exit":{"exit_code":1},"foreground":null}`},
		{"running another executable named swarm",
			`{"last_exit":null,"foreground":{"pid":9,"invoked_path":"/usr/local/other/bin/swarm","argv0":"swarm","name":"swarm"}}`},
		{"running another subcommand of the swarm executable",
			`{"last_exit":null,"foreground":{"pid":9,"invoked_path":"/opt/swarm/bin/swarm","argv0":"swarm","name":"swarm"}}`},
	} {
		runToggleCases(t, []toggleCase{{
			name: tc.name,
			body: showOpen + "\n" +
				`"block call -s session:S1 -b block:sb1 -- process") echo '` + tc.process + `';;` + "\n" +
				newSplit("block:sb2") + "\n" + unexpected,
			opened:    true,
			wantCalls: []string{viewCall, splitCall("split:new")},
			after:     recordsFile(paneSB2),
		}})
	}
}

func TestToggleSidebarDropsRecordsOfPanesThatAreGone(t *testing.T) {
	runToggleCases(t, []toggleCase{
		{
			name:      "when a pane opens in their place",
			records:   recordsFile(paneGone),
			body:      showSingle + "\n" + newSplit(sidebarBlock) + "\n" + unexpected,
			opened:    true,
			wantCalls: []string{viewCall, splitCall("block:o1")},
			after:     recordsFile(paneSB1),
		},
		{
			name:      "while another session's records stay",
			records:   recordsFile(paneElsewhere + "," + paneGone),
			body:      showSingle + "\n" + newSplit(sidebarBlock) + "\n" + unexpected,
			opened:    true,
			wantCalls: []string{viewCall, splitCall("block:o1")},
			after:     recordsFile(paneElsewhere + "," + paneSB1),
		},
		{
			name:      "when the pane beside them closes",
			records:   recordsFile(paneGone + "," + paneSB1),
			body:      showOpen + "\n" + closeSidebar + "\n" + unexpected,
			wantCalls: []string{viewCall, closeCall},
			after:     noRecords,
		},
		{
			name:      "but not while the call fails",
			records:   recordsFile(paneGone),
			body:      showSingle + "\n" + refuseSplit + "\n" + unexpected,
			wantErr:   "splitting block:o1",
			wantCalls: []string{viewCall, splitCall("block:o1")},
			after:     recordsFile(paneGone),
		},
	})
}

func TestToggleSidebarReportsWhatWentWrong(t *testing.T) {
	ctx := context.Background()
	// Nothing reaches Rex or the disk when the request or the Rex is incomplete.
	r, log := stub(t, "case \"$*\" in\n"+unexpected+"\nesac")
	calls := newCallLog(t, log)
	for _, bad := range []struct {
		block, records string
		command        []string
		wantErr        string
	}{
		{"", "panes.json", sidebarCommand, "origin block is empty"},
		{originBlock, "panes.json", nil, "are both required"},
		{originBlock, "", sidebarCommand, "Rex.SidebarRecords is empty"},
	} {
		r.SidebarRecords = bad.records
		if opened, err := r.ToggleSidebar(ctx, bad.block, sidebarLabel, bad.command); opened ||
			err == nil || !strings.Contains(err.Error(), bad.wantErr) {
			t.Fatalf("ToggleSidebar(%q, %q, %q) = %v, %v, want an error mentioning %q",
				bad.block, bad.records, bad.command, opened, err, bad.wantErr)
		}
	}
	calls.want()

	// The origin pane floats and the tab's tiled layout is empty.
	floated := `{"layer_id":"layer:T1","kind":"tiled","layout":null,"blocks":[]},` +
		`{"layer_id":"layer:F1","kind":"floating","layout":{"rect":[0,0,1,1],"block_id":"block:o1"},` +
		`"blocks":[` + pane("block:o1", "worker@1") + `]}`
	runToggleCases(t, []toggleCase{
		{
			name:      "origin block is gone",
			body:      `*) echo 'Error: session target "block:o1" not found' >&2; exit 3;;`,
			wantErr:   "block not found",
			wantCalls: []string{viewCall},
		},
		{
			name:      "view is unreadable",
			body:      `*) echo 'not json';;`,
			wantErr:   "session.view: unreadable output",
			wantCalls: []string{viewCall},
		},
		{
			name:      "origin block is in no window",
			body:      viewFrom(originBlock, tiledLayer(onePane, pane("block:x5", "worker@1"))) + "\n" + unexpected,
			wantErr:   "block:o1 is in no window of session:S1",
			wantCalls: []string{viewCall},
		},
		{
			name:      "tab has no layout to split",
			body:      viewFrom(originBlock, floated) + "\n" + unexpected,
			wantErr:   "tab window:W1 in session:S1 has no layout to split",
			wantCalls: []string{viewCall},
		},
		{
			// Nothing is recorded, as Rex said that it opened no pane.
			name:      "split is refused",
			body:      showSingle + "\n" + refuseSplit + "\n" + unexpected,
			wantErr:   "splitting block:o1",
			wantCalls: []string{viewCall, splitCall("block:o1")},
		},
		{
			// Nothing is recorded: the answer that would name the pane did
			// not arrive.
			name:      "split runs out of time",
			body:      showSingle + "\n" + stallSplit + "\n" + unexpected,
			wantErr:   "splitting block:o1: rex api: context deadline exceeded",
			wantCalls: []string{viewCall, splitCall("block:o1")},
		},
		{
			name:      "split output is unreadable",
			body:      showSingle + "\n" + `"api call -s session:S1 session.new_split "*) echo '{}';;` + "\n" + unexpected,
			wantErr:   "session.new_split: unreadable output",
			wantCalls: []string{viewCall, splitCall("block:o1")},
		},
		{
			name:      "close is refused",
			records:   recordsFile(paneSB1),
			body:      showOpen + "\n" + refuseClose + "\n" + unexpected,
			wantErr:   "closing block:sb1",
			wantCalls: []string{viewCall, closeCall},
			after:     recordsFile(paneSB1),
		},
		{
			name:    "records are an array",
			records: `[{"session":"session:S1","block":"block:sb1"}]`,
			body:    unexpected,
			wantErr: "pane records",
			after:   `[{"session":"session:S1","block":"block:sb1"}]`,
		},
		{
			name:    "records are cut short",
			records: `{"panes":[{"session":`,
			body:    unexpected,
			wantErr: "pane records",
			after:   `{"panes":[{"session":`,
		},
	})

	dir := t.TempDir()
	asDirectory := filepath.Join(dir, "panes.json")
	if err := os.Mkdir(asDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, records, wantErr string
	}{
		{"records cannot be read", asDirectory, "reading pane records " + asDirectory},
		{"the lock file cannot be created", filepath.Join(dir, "missing", "panes.json"),
			"locking " + dir + "/missing/panes.json.lock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, log := stub(t, "case \"$*\" in\n"+unexpected+"\nesac")
			r.SidebarRecords = tc.records
			opened, err := r.ToggleSidebar(context.Background(), originBlock, sidebarLabel, sidebarCommand)
			if opened || err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ToggleSidebar = %v, %v, want an error mentioning %q", opened, err, tc.wantErr)
			}
			newCallLog(t, log).want()
		})
	}
}

func TestToggleSidebarClosesThePaneItCannotRecord(t *testing.T) {
	// A directory in the way of the records file's temporary copy keeps the
	// new pane from being recorded. A pane that no record names must not stay
	// open, so the toggle closes it again and says so. The directory is not
	// the toggle's to remove.
	for _, tc := range []struct {
		name, closeArm, wantErr string
	}{
		{"and says that it did", closeSidebar, "; the pane block:sb1 it opened was closed again"},
		{"and says when that fails too", refuseClose, "; closing the pane block:sb1 it opened again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			records := filepath.Join(dir, "panes.json")
			if err := os.Mkdir(records+".tmp", 0o700); err != nil {
				t.Fatal(err)
			}
			r, log := stub(t, "case \"$*\" in\n"+showSingle+"\n"+newSplit(sidebarBlock)+"\n"+tc.closeArm+"\n"+unexpected+"\nesac")
			r.SidebarRecords = records
			opened, err := r.ToggleSidebar(context.Background(), originBlock, sidebarLabel, sidebarCommand)
			if opened || err == nil || !strings.Contains(err.Error(), "writing pane records "+records) ||
				!strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ToggleSidebar = %v, %v, want an error mentioning %q", opened, err, tc.wantErr)
			}
			newCallLog(t, log).want(viewCall, splitCall("block:o1"), closeCall)
			wantRecords(t, records, "")
			if info, err := os.Stat(records + ".tmp"); err != nil || !info.IsDir() {
				t.Fatalf("the directory in the way of %s.tmp = %v, %v, want it left as it was", records, info, err)
			}
		})
	}
}

func TestToggleSidebarReportsACloseItCannotRecord(t *testing.T) {
	// The pane closes, but a directory in the way of the records file's
	// temporary copy keeps its record from going with it. The records file is
	// as it was, and the error says why.
	dir := t.TempDir()
	records := filepath.Join(dir, "panes.json")
	if err := os.WriteFile(records, []byte(recordsFile(paneSB1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(records+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	r, log := stub(t, "case \"$*\" in\n"+showOpen+"\n"+closeSidebar+"\n"+unexpected+"\nesac")
	r.SidebarRecords = records

	opened, err := r.ToggleSidebar(context.Background(), originBlock, sidebarLabel, sidebarCommand)
	if opened || err == nil || !strings.Contains(err.Error(), "writing pane records "+records) {
		t.Fatalf("ToggleSidebar = %v, %v, want an error mentioning the records file", opened, err)
	}
	newCallLog(t, log).want(viewCall, closeCall)
	wantRecords(t, records, recordsFile(paneSB1))
}

func TestToggleSidebarWaitsForTheToggleInProgress(t *testing.T) {
	// hold takes the lock of records until the returned function runs.
	hold := func(t *testing.T, records string) func() {
		t.Helper()
		held := flock.New(records+".lock", flock.SetPermissions(0o600))
		if ok, err := held.TryLock(); !ok || err != nil {
			t.Fatalf("holding the lock = %v, %v", ok, err)
		}
		return func() { _ = held.Close() }
	}
	records := filepath.Join(t.TempDir(), "panes.json")
	r, log := stub(t, "case \"$*\" in\n"+showSingle+"\n"+newSplit(sidebarBlock)+"\n"+unexpected+"\nesac")
	r.SidebarRecords = records
	calls := newCallLog(t, log)

	// Another toggle holds the lock: this one makes no call until it ends.
	release := hold(t, records)
	done := make(chan error, 1)
	go func() {
		_, err := r.ToggleSidebar(context.Background(), originBlock, sidebarLabel, sidebarCommand)
		done <- err
	}()
	time.Sleep(60 * time.Millisecond)
	calls.want()
	wantRecords(t, records, "")
	release()
	if err := <-done; err != nil {
		t.Fatalf("ToggleSidebar after the other toggle ended: %v", err)
	}
	calls.want(viewCall, splitCall("block:o1"))
	wantRecords(t, records, recordsFile(paneSB1))

	// A toggle that holds the lock for longer than Timeout, or a caller that
	// gives up first, gets an error and changes nothing.
	r.Timeout = 80 * time.Millisecond
	release = hold(t, records)
	defer release()
	if opened, err := r.ToggleSidebar(context.Background(), originBlock, sidebarLabel, sidebarCommand); opened ||
		!strings.Contains(err.Error(), "waiting for another toggle to release "+records+".lock") ||
		!strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("ToggleSidebar behind a stuck toggle = %v, %v", opened, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_, err := r.ToggleSidebar(ctx, originBlock, sidebarLabel, sidebarCommand)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-done; !strings.Contains(fmt.Sprint(err), "context canceled") {
		t.Fatalf("ToggleSidebar canceled while waiting = %v", err)
	}
	calls.want()
	wantRecords(t, records, recordsFile(paneSB1))
}

func TestToggleSidebarRunsTogglesThatStartTogetherOneAtATime(t *testing.T) {
	// The stub is a Rex whose tab holds as many sidebar panes as its count
	// file says. Its view is slow, so toggles that start together read the
	// same tab unless one waits for the other.
	const toggles = 8
	dir := t.TempDir()
	r, log := stub(t, `COUNT="`+dir+`/count"
case "$*" in
"api call -s block:o1 session.view")
  sleep 0.02
  n=$(cat "$COUNT" 2>/dev/null || echo 0)
  panes=""
  i=0
  while [ "$i" -lt "$n" ]; do i=$((i+1)); panes="$panes,{\"block_id\":\"block:sb$i\",\"label\":\"Swarm Sidebar s1\"}"; done
  echo '{"session_id":"session:S1","windows":[{"window_id":"window:W1","layers":[{"kind":"tiled","layout":{"split":{"split_id":"split:root"}},"blocks":[{"block_id":"block:o1","label":"worker@1"}'"$panes"']}]}]}';;
"api call -s session:S1 session.new_split "*)
  n=$(($(cat "$COUNT" 2>/dev/null || echo 0)+1)); echo "$n" > "$COUNT"
  echo '{"anchor_id":"split:root","block_ids":["block:sb'$n'"],"split_ids":["split:new"],"revision":8}';;
"block close block:sb"*" -s session:S1")
  n=$(($(cat "$COUNT" 2>/dev/null || echo 0)-1)); echo "$n" > "$COUNT";;
`+unexpected+`
esac`)
	r.SidebarRecords = filepath.Join(dir, "panes.json")

	// Each of the toggles turns the tab once, so the tab ends as it began.
	start := make(chan struct{})
	errs := make(chan error, toggles)
	for range toggles {
		go func() {
			<-start
			_, err := r.ToggleSidebar(context.Background(), originBlock, sidebarLabel, sidebarCommand)
			errs <- err
		}()
	}
	close(start)
	for range toggles {
		if err := <-errs; err != nil {
			t.Fatalf("ToggleSidebar: %v", err)
		}
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var opens, closes int
	for _, call := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		switch {
		case strings.HasPrefix(call, "api call -s session:S1 session.new_split "):
			opens++
		case strings.HasPrefix(call, "block close "):
			closes++
		}
	}
	if count, _ := os.ReadFile(filepath.Join(dir, "count")); opens != toggles/2 || closes != toggles/2 ||
		string(count) != "0\n" {
		t.Fatalf("%d panes opened and %d closed, the tab holds %q: want %d and %d around an empty tab",
			opens, closes, count, toggles/2, toggles/2)
	}
	wantRecords(t, filepath.Join(dir, "panes.json"), noRecords)
}
