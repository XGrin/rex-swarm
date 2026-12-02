// Package sidebar reads a swarm directory for display. It is a thin,
// read-only layer over board: Open validates the directory once, the first
// Refresh loads the snapshot and history, and later refreshes apply only
// newly committed events to the cached snapshot.
//
// Refresh hands out a read-only view. A view filters, sorts and renders into
// its own data instead of editing the returned state or events.
package sidebar

import (
	"fmt"

	"rex-swarm/internal/board"
)

// Reader polls one swarm directory. It is not safe for concurrent use; a view
// calls Refresh from the goroutine that owns the display.
type Reader struct {
	dir string
	// store is the board handle; Refresh only calls its read methods.
	store  *board.Store
	cursor board.Cursor
	// state is the private replay baseline. It is never handed out, so event
	// application does not depend on what the caller does with its view.
	state *board.State
	// last is the read-only view handed to the caller and returned again while
	// the board is idle.
	last *board.State
}

// Open opens the swarm directory at dir for reading. Errors are reportable as
// they are; nothing is cached until the first Refresh.
func Open(dir string) (*Reader, error) {
	store, err := board.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("sidebar: open %s: %w", dir, err)
	}
	return &Reader{dir: dir, store: store}, nil
}

// Refresh returns the current board state and the committed events since the
// previous call. The first call loads the snapshot and the whole history;
// later calls apply only newly committed events to the private replay state,
// in order and without duplicates. An empty delta returns the previous view
// and is not an error. On failure the cursor and replay state stay put, so the
// next call retries the same range.
//
// The returned state and its nested maps and slices are a read-only view.
// Callers must not modify them: filter, sort and render into their own data
// structures instead. An idle call may return the same view as the previous
// call, while the replay state stays private so later increments apply to the
// correct snapshot.
func (r *Reader) Refresh() (*board.State, []board.Event, error) {
	if r.state == nil {
		st, events, next, err := r.store.StateSince(board.Cursor{})
		if err != nil {
			return nil, nil, r.fail(err)
		}
		r.state, r.last, r.cursor = st, st.Clone(), next
		return r.last, events, nil
	}

	events, next, err := r.store.EventsSince(r.cursor)
	if err != nil {
		return nil, nil, r.fail(err)
	}
	if len(events) == 0 {
		return r.last, nil, nil
	}
	st := r.state.Clone()
	if err := board.ApplySince(st, events, next); err != nil {
		return nil, nil, r.fail(err)
	}
	r.state, r.last, r.cursor = st, st.Clone(), next
	return r.last, events, nil
}

func (r *Reader) fail(err error) error {
	return fmt.Errorf("sidebar: refresh %s: %w", r.dir, err)
}
