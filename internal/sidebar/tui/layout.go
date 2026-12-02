package tui

import (
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/uniseg"
)

// span is one styled run of a row. Its text may hold anything an agent wrote:
// none of it reaches the screen before each has made it plain.
type span struct {
	text  string
	style tcell.Style
}

// row is one line of a view as the reader reads it: a head line, a detail line
// or an edge. In a narrow pane it wraps into as many screen lines as it takes,
// all starting at indent. key says what the row is about, so the view keeps
// its place when the board changes under it.
type row struct {
	key    string
	indent int
	spans  []span
}

// add appends a span; empty text adds nothing.
func (r *row) add(text string, style tcell.Style) {
	if text != "" {
		r.spans = append(r.spans, span{text, style})
	}
}

// line is one screen line: plain cells that fit the pane, starting at x.
type line struct {
	x     int
	cells []cell
}

// cell is one grapheme and the columns it takes.
type cell struct {
	text  string
	style tcell.Style
	width int
}

// each passes the cells of text to next in order and stops early when next
// returns false. The text is made plain first, and a character that takes no
// cell, such as a stray combining mark, joins the cell before it.
func each(text string, style tcell.Style, next func(cell) bool) {
	text, state := Plain(text), -1
	var pending cell
	waiting := false
	for text != "" {
		var cluster string
		var width int
		cluster, text, width, state = uniseg.FirstGraphemeClusterInString(text, state)
		switch {
		case width == 0 && waiting:
			pending.text += cluster
		case width == 0:
			// Nothing before it in this text to modify.
		case waiting:
			if !next(pending) {
				return
			}
			pending = cell{cluster, style, width}
		default:
			pending, waiting = cell{cluster, style, width}, true
		}
	}
	if waiting {
		next(pending)
	}
}

// wrap breaks row into screen lines of at most width cells and passes each to
// emit, from the top. It returns how many lines the row takes; with a nil
// emit it only counts. A line never splits a two-cell character, and one that
// wraps does not begin with the space it broke at.
func wrap(r row, width int, emit func(line)) int {
	var cells []cell
	lines, x := 1, margin(r.indent, width)
	col := x
	for _, sp := range r.spans {
		each(sp.text, sp.style, func(c cell) bool {
			if col+c.width > width && col > x {
				if c.text == " " {
					return true
				}
				if emit != nil {
					emit(line{x, cells})
					cells = nil
				}
				lines++
				col = x
			}
			if emit != nil {
				cells = append(cells, c)
			}
			col += c.width
			return true
		})
	}
	if emit != nil && len(cells) > 0 {
		emit(line{x, cells})
	}
	return lines
}

// margin is the column a row with indent starts at in a pane width cells
// wide. The indent gives way to a two-cell character: a detail line that
// cannot keep its margin is still readable.
func margin(indent, width int) int { return max(min(indent, width-2), 0) }

// counts returns how many screen lines each row takes at width.
func counts(rows []row, width int) []int {
	out := make([]int, len(rows))
	for i := range rows {
		out[i] = wrap(rows[i], width, nil)
	}
	return out
}

// paint writes a screen line at row y.
func paint(s Screen, y int, l line) {
	x := l.x
	for _, c := range l.cells {
		s.Put(x, y, c.text, c.style)
		x += c.width
	}
}
