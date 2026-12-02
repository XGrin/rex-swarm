package tui

import (
	"strconv"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/uniseg"

	"rex-swarm/internal/board"
)

// Source is the board a panel reads. A view reads it from the goroutine that
// owns the display. sidebar.Reader is one.
type Source interface {
	Refresh() (*board.State, []board.Event, error)
}

// Screen is what a panel draws on and reads its keys from. tcell.Screen and
// tcell.SimulationScreen both satisfy it.
type Screen interface {
	Init() error
	Fini()
	Fill(r rune, style tcell.Style)
	Put(x int, y int, str string, style tcell.Style) (string, int)
	Size() (width, height int)
	PollEvent() tcell.Event
	PostEvent(ev tcell.Event) error
	Show()
	Sync()
	HideCursor()
}

// App is one panel: a view of a board on a screen. It reads the board when
// asked to and keeps its own copy of what the views show, so the board that
// Refresh hands out stays read-only.
type App struct {
	src      Source
	interval time.Duration
	model    Model
	view     View
	// filter is the place in model.Tasks of the task the Board is filtered
	// to, or -1 for every task.
	filter int
	// rows is what the view lists, and counts how many screen lines each takes
	// at the pane's width; starts is where each begins.
	rows   []row
	counts []int
	starts []int
	total  int
	width  int
	// body is the height between header and footer at the last draw.
	body int
	// top is the first screen line of the body. follow is set while the
	// reader watches the end of the Board, or scrolled back to it: the last
	// line then stays in view as the board grows.
	top    int
	follow bool
	// err is the last read that failed; nil once a read succeeds again.
	err error
	// dirty says the screen no longer shows the panel. sync makes the next
	// draw repaint the whole screen.
	dirty, sync bool
}

// New returns a panel on src that starts in view and reads the board every
// interval when it runs.
func New(src Source, interval time.Duration, view View) *App {
	return &App{src: src, interval: interval, view: view, filter: -1, follow: view == Board, dirty: true}
}

// Run shows the panel until a key closes it. It reads the board every
// interval and redraws only after a change. It returns the last read that
// failed, so a panel closed on an unreadable board exits with an error.
func (a *App) Run(screen Screen) error {
	if err := screen.Init(); err != nil {
		return err
	}
	defer screen.Fini()
	screen.HideCursor()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(a.interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				// A full queue drops the wake-up; the next tick wakes the panel.
				_ = screen.PostEvent(tcell.NewEventInterrupt(nil))
			}
		}
	}()
	defer func() {
		close(stop)
		<-stopped
	}()
	a.Poll()
	a.Draw(screen)
	for {
		switch ev := screen.PollEvent().(type) {
		case nil:
			return a.err // the screen was finalized
		case *tcell.EventResize:
			a.Resized()
			a.Draw(screen)
		case *tcell.EventInterrupt:
			a.Poll()
			a.Draw(screen)
		case *tcell.EventKey:
			if a.Key(ev) {
				return a.err
			}
			a.Draw(screen)
		}
	}
}

// Poll reads the board once. New events, or a read error that came or went,
// mark the panel for a redraw; a board without new events changes nothing.
func (a *App) Poll() {
	st, events, err := a.src.Refresh()
	if err != nil {
		if a.err == nil || a.err.Error() != err.Error() {
			a.err, a.dirty = err, true
		}
		return
	}
	if a.err != nil {
		a.err, a.dirty = nil, true
	}
	if len(events) == 0 {
		return
	}
	a.model.Load(st, events)
	a.relayout()
}

// Key handles one key press and reports whether the panel closes: q, Esc and
// Ctrl+C close it. Tab and Shift+Tab move to the next and the previous view.
// The arrow keys scroll by a line, PgUp and PgDn by a page, Home and End to
// the first and the last line. f moves the Board's filter from every task to
// the first, on through the tasks and back.
func (a *App) Key(ev *tcell.EventKey) bool {
	switch ev.Key() {
	case tcell.KeyRune:
		switch ev.Rune() {
		case 'q':
			return true
		case 'f':
			a.filterNext()
		}
	case tcell.KeyCtrlC, tcell.KeyEsc:
		return true
	case tcell.KeyTab:
		a.show(View((int(a.view) + 1) % len(viewNames)))
	case tcell.KeyBacktab:
		a.show(View((int(a.view) + len(viewNames) - 1) % len(viewNames)))
	case tcell.KeyUp:
		a.scrollTo(a.top - 1)
	case tcell.KeyDown:
		a.scrollTo(a.top + 1)
	case tcell.KeyPgUp:
		a.scrollTo(a.top - a.body)
	case tcell.KeyPgDn:
		a.scrollTo(a.top + a.body)
	case tcell.KeyHome:
		a.scrollTo(0)
	case tcell.KeyEnd:
		a.scrollTo(a.maxTop())
	}
	return false
}

// Draw paints the panel on screen if anything changed since the last draw.
func (a *App) Draw(s Screen) {
	if !a.dirty {
		return
	}
	w, h := s.Size()
	if w != a.width {
		a.width = w
		a.relayout() // the first draw, or a resize
	}
	s.Fill(' ', tcell.StyleDefault)
	y := a.header(s, w)
	a.drawBody(s, w, h, y)
	a.footer(s, w, h)
	if a.sync {
		s.Sync()
		a.sync = false
	} else {
		s.Show()
	}
	a.dirty = false
}

// Resized makes the next draw lay the view out for the pane's new width and
// repaint the whole screen.
func (a *App) Resized() { a.dirty, a.sync = true, true }

// relayout lists the view again after the board, the view, the filter or the
// pane's width changed. A view that shows the end of the board keeps showing
// it. One that was scrolled up keeps its first row in place, and shows its
// oldest row once that row is gone.
func (a *App) relayout() {
	key, within := "", 0
	for i := range a.rows {
		if a.starts[i] <= a.top && a.top < a.starts[i]+a.counts[i] {
			key, within = a.rows[i].key, a.top-a.starts[i]
			break
		}
	}
	a.rows = a.model.rows(a.view, a.task())
	a.counts = counts(a.rows, a.width)
	a.starts = make([]int, len(a.rows)+1)
	for i, n := range a.counts {
		a.starts[i+1] = a.starts[i] + n
	}
	a.total = a.starts[len(a.rows)]
	if !a.follow {
		a.top = 0
		for i := range a.rows {
			if a.rows[i].key == key {
				a.top = a.starts[i] + min(within, a.counts[i]-1)
				break
			}
		}
	}
	a.dirty = true
}

func (a *App) show(v View) {
	if v == a.view {
		return
	}
	// The Board is a log and opens at its end. The other views open at their
	// first row: relayout finds none of the rows the reader was at in them.
	a.view, a.follow = v, v == Board
	a.relayout()
}

func (a *App) filterNext() {
	if a.view != Board || len(a.model.Tasks) == 0 {
		return
	}
	if a.filter++; a.filter >= len(a.model.Tasks) {
		a.filter = -1
	}
	a.follow = true
	a.relayout()
}

// task is the task the Board is filtered to, or "" for every task.
func (a *App) task() string {
	if a.filter < 0 {
		return ""
	}
	return a.model.Tasks[a.filter].ID
}

// maxTop is the first screen line of the view's last page.
func (a *App) maxTop() int { return max(a.total-a.body, 0) }

func (a *App) scrollTo(top int) {
	top = max(min(top, a.maxTop()), 0)
	if top == a.top {
		return
	}
	a.top, a.follow, a.dirty = top, top == a.maxTop(), true
}

// header draws the view tabs, the swarm, the view's title and, when the last
// read failed, the error. It returns the row where the body starts.
func (a *App) header(s Screen, w int) int {
	x := 0
	for i, name := range viewNames {
		style := styleDim
		if View(i) == a.view {
			style = styleMark
		}
		x = write(s, 0, x, w, []span{{"  ", stylePlain}, {name, style}})
	}
	if a.model.Loaded {
		info := a.model.Swarm + " · " + a.model.Phase + " · Event " + strconv.FormatInt(a.model.Last, 10)
		if x+2+width(info) <= w {
			write(s, 0, w-width(info), w, []span{{info, styleDim}})
		}
	}

	title := viewTitles[a.view]
	if a.view == Board && a.filter >= 0 {
		title = "Recent events · Task " + a.task()
	}
	write(s, 1, 0, w, []span{{title, styleBold}})
	y := 2
	if a.err != nil {
		write(s, y, 0, w, []span{{"Board read failed: ", styleMark}, {a.err.Error(), stylePlain}})
		y++
	}
	return y
}

// drawBody paints the screen lines of the view from the first one in view to
// the bottom of the body.
func (a *App) drawBody(s Screen, w, h, y int) {
	a.body = max(h-1-y, 0)
	top := min(a.top, a.maxTop())
	if a.follow {
		top = a.maxTop()
	}
	a.top = top
	for i := range a.rows {
		if a.starts[i]+a.counts[i] <= top {
			continue
		}
		if a.starts[i] >= top+a.body {
			break
		}
		first := a.starts[i]
		wrap(a.rows[i], w, func(l line) {
			if at := y + first - top; at >= y && at < y+a.body {
				paint(s, at, l)
			}
			first++
		})
	}
}

func (a *App) footer(s Screen, w, h int) {
	hint := "q Quit · Tab Change view · ↑↓ Scroll"
	if a.view == Board {
		hint = "q Quit · Tab Change view · f Filter task · ↑↓ Scroll"
	}
	write(s, h-1, 0, w, []span{{hint, styleDim}})
}

// write draws spans on row y from column x and returns the column after them.
func write(s Screen, y, x, w int, spans []span) int {
	for _, sp := range spans {
		each(sp.text, sp.style, func(c cell) bool {
			if x+c.width > w {
				return false
			}
			s.Put(x, y, c.text, c.style)
			x += c.width
			return true
		})
	}
	return x
}

// width is how many cells text takes once it is plain.
func width(text string) int { return uniseg.StringWidth(Plain(text)) }

var viewTitles = [...]string{"Recent events", "Members", "Graph · A ▶ B means B depends on A"}
