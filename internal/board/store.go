package board

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

const (
	lockFile     = ".lock"
	logFile      = "board.jsonl"
	snapshotFile = "state.json"
)

// Store is the only writer of a swarm directory. Every operation takes the
// shared OS lock on .lock, so separate processes serialize correctly.
type Store struct {
	dir         string
	LockTimeout time.Duration
	Now         func() time.Time

	mu sync.Mutex
	// afterAppend runs after the event is durable and before the snapshot is
	// written; tests use it to simulate a crash between the two.
	afterAppend func() error
}

// Result describes a committed (or already committed) request.
type Result struct {
	EventID       int64 `json:"event_id"`
	Duplicate     bool  `json:"duplicate"`
	SnapshotStale bool  `json:"snapshot_stale"`
}

// Create makes a new swarm directory. It fails if one already exists.
func Create(dir string) (*Store, error) {
	if _, err := os.Stat(filepath.Join(dir, logFile)); err == nil {
		return nil, errf(StateConflict, "swarm directory %s already exists", dir)
	}
	for _, sub := range []string{"", "logs", "artifacts"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return nil, errf(IOError, "create %s: %v", dir, err)
		}
	}
	f, err := os.OpenFile(filepath.Join(dir, logFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, errf(IOError, "create board: %v", err)
	}
	f.Close()
	if err := syncDir(dir); err != nil {
		return nil, err
	}
	return newStore(dir), nil
}

// Open opens an existing swarm directory.
func Open(dir string) (*Store, error) {
	if _, err := os.Stat(filepath.Join(dir, logFile)); err != nil {
		return nil, errf(InvalidArgument, "no swarm at %s", dir)
	}
	return newStore(dir), nil
}

func newStore(dir string) *Store {
	return &Store{dir: dir, LockTimeout: 10 * time.Second, Now: time.Now}
}

func (s *Store) Dir() string { return s.dir }

func (s *Store) path(name string) string { return filepath.Join(s.dir, name) }

// lock takes the OS lock with a bounded wait. A new Flock per call gives each
// operation its own file description, so goroutines in one process exclude
// each other the same way separate processes do.
func (s *Store) lock(exclusive bool) (func(), error) {
	s.mu.Lock()
	fl := flock.New(s.path(lockFile), flock.SetPermissions(0o600))
	ctx, cancel := context.WithTimeout(context.Background(), s.LockTimeout)
	defer cancel()
	var ok bool
	var err error
	if exclusive {
		ok, err = fl.TryLockContext(ctx, 5*time.Millisecond)
	} else {
		ok, err = fl.TryRLockContext(ctx, 5*time.Millisecond)
	}
	if err != nil || !ok {
		fl.Close()
		s.mu.Unlock()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return nil, errf(IOError, "lock %s: %v", s.dir, err)
		}
		return nil, errf(LockTimeout, "timed out waiting for the board lock")
	}
	return func() {
		fl.Unlock()
		fl.Close()
		s.mu.Unlock()
	}, nil
}

// Append validates req against the current state and commits it as one event.
func (s *Store) Append(req Request) (Result, error) {
	if req.RequestID == "" {
		return Result{}, errf(InvalidArgument, "request_id is required")
	}
	data, err := compactData(req.Data)
	if err != nil {
		return Result{}, err
	}
	unlock, err := s.lock(true)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	st, err := s.load(true)
	if err != nil {
		return Result{}, err
	}
	ev := Event{
		V: EventVersion, ID: st.LastEventID + 1, TS: s.Now().Format(time.RFC3339),
		RequestID: req.RequestID, From: req.From, To: req.To, Type: req.Type,
		Task: req.Task, Attempt: req.Attempt, Refs: req.Refs, Body: req.Body, Data: data,
	}
	if rec, ok := st.Requests[req.RequestID]; ok {
		if rec.Hash != ev.hash() {
			return Result{}, errf(InvalidArgument, "request_id %s was already used for different content", req.RequestID)
		}
		return Result{EventID: rec.EventID, Duplicate: true}, nil
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return Result{}, errf(InvalidArgument, "encode event: %v", err)
	}
	line = append(line, '\n')
	next := st.Clone()
	if err := applyCommitted(next, &ev, st.LastOffset+int64(len(line))); err != nil {
		return Result{}, err
	}
	if err := s.appendLine(line); err != nil {
		return Result{}, err
	}
	res := Result{EventID: ev.ID}
	if s.afterAppend != nil {
		if err := s.afterAppend(); err != nil {
			res.SnapshotStale = true
			return res, nil
		}
	}
	if err := s.writeSnapshot(next); err != nil {
		res.SnapshotStale = true
	}
	return res, nil
}

func applyCommitted(st *State, ev *Event, offsetAfter int64) error {
	if err := Apply(st, ev); err != nil {
		return err
	}
	st.LastEventID = ev.ID
	st.LastOffset = offsetAfter
	st.Requests[ev.RequestID] = RequestRecord{EventID: ev.ID, Hash: ev.hash()}
	return nil
}

func (s *Store) appendLine(line []byte) error {
	f, err := os.OpenFile(s.path(logFile), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return errf(IOError, "open board: %v", err)
	}
	defer f.Close()
	if _, err := f.Write(line); err != nil {
		return errf(IOError, "append event: %v", err)
	}
	if err := f.Sync(); err != nil {
		return errf(IOError, "sync board: %v", err)
	}
	return nil
}

// State returns a consistent snapshot under the shared lock.
func (s *Store) State() (*State, error) {
	unlock, err := s.lock(false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.load(false)
}

// Events returns committed events with id > after.
func (s *Store) Events(after int64) ([]Event, error) {
	unlock, err := s.lock(false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	data, err := s.readLog(false)
	if err != nil {
		return nil, err
	}
	var out []Event
	err = scanEvents(data, 0, 0, func(ev *Event, _ int64) error {
		if ev.ID > after {
			out = append(out, *ev)
		}
		return nil
	})
	return out, err
}

// Cursor marks how far a reader got in board.jsonl: the byte offset just
// after event ID.
type Cursor struct {
	Offset int64
	ID     int64
}

// EventsSince returns the events committed after c and the cursor past them.
// The log only grows, so a reader that keeps its cursor reads only the new
// bytes instead of decoding the whole log again.
func (s *Store) EventsSince(c Cursor) ([]Event, Cursor, error) {
	unlock, err := s.lock(false)
	if err != nil {
		return nil, c, err
	}
	defer unlock()
	return s.eventsAfter(c)
}

// eventsAfter reads the log from c to its committed end. The caller holds the
// lock.
func (s *Store) eventsAfter(c Cursor) ([]Event, Cursor, error) {
	f, err := os.Open(s.path(logFile))
	if err != nil {
		return nil, c, errf(IOError, "read board: %v", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, c, errf(IOError, "read board: %v", err)
	}
	if c.Offset > info.Size() {
		return nil, c, errf(BoardCorrupt, "cursor at byte %d is past the log end %d; manual recovery required", c.Offset, info.Size())
	}
	if _, err := f.Seek(c.Offset, io.SeekStart); err != nil {
		return nil, c, errf(IOError, "read board: %v", err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, c, errf(IOError, "read board: %v", err)
	}
	// An unterminated tail is an append in progress or a torn write.
	data = data[:bytes.LastIndexByte(data, '\n')+1]
	var out []Event
	err = scanEvents(data, 0, c.ID, func(ev *Event, _ int64) error {
		out = append(out, *ev)
		return nil
	})
	if err != nil {
		return nil, c, err
	}
	if len(out) > 0 {
		c = Cursor{Offset: c.Offset + int64(len(data)), ID: out[len(out)-1].ID}
	}
	return out, c, nil
}

// StateSince returns the state at the committed end of the log together with
// the events committed after c. Both are read under one shared lock, so the
// snapshot's LastEventID is exactly the ID of the last returned event (or c's
// when nothing was committed). It never writes, so readers can poll a live
// board without disturbing writers.
//
// A first call with the zero Cursor returns the whole history. Passing the
// returned cursor afterwards reads only bytes appended since that call; when
// the log has not grown, no event data is read at all.
func (s *Store) StateSince(c Cursor) (*State, []Event, Cursor, error) {
	unlock, err := s.lock(false)
	if err != nil {
		return nil, nil, c, err
	}
	defer unlock()
	st, err := s.loadLatest()
	if err != nil {
		return nil, nil, c, err
	}
	end := Cursor{Offset: st.LastOffset, ID: st.LastEventID}
	events, next, err := s.eventsAfter(c)
	if err != nil {
		return nil, nil, c, err
	}
	if next != end {
		return nil, nil, c, errf(BoardCorrupt, "events after byte %d end at %+v, want %+v", c.Offset, next, end)
	}
	return st, events, end, nil
}

// ApplySince folds the committed events returned by EventsSince into st and
// moves its boundary to cursor. It lets a reader keep a snapshot instead of
// rereading state.json or replaying the log. Apply may leave st partially
// updated on error, so callers that must keep st pass a clone.
func ApplySince(st *State, events []Event, cursor Cursor) error {
	for i := range events {
		ev := &events[i]
		if ev.ID != st.LastEventID+1 {
			return errf(BoardCorrupt, "event %d follows %d; manual recovery required", ev.ID, st.LastEventID)
		}
		if err := Apply(st, ev); err != nil {
			return err
		}
		st.LastEventID = ev.ID
		st.Requests[ev.RequestID] = RequestRecord{EventID: ev.ID, Hash: ev.hash()}
	}
	if st.LastEventID != cursor.ID {
		return errf(BoardCorrupt, "events end at %d but cursor is at %d", st.LastEventID, cursor.ID)
	}
	if cursor.Offset < st.LastOffset {
		return errf(BoardCorrupt, "cursor at byte %d is before state offset %d", cursor.Offset, st.LastOffset)
	}
	st.LastOffset = cursor.Offset
	return nil
}

// readFileRange returns bytes [from, to) of path.
func readFileRange(path string, from, to int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errf(IOError, "read board: %v", err)
	}
	defer f.Close()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return nil, errf(IOError, "read board: %v", err)
	}
	data, err := io.ReadAll(io.LimitReader(f, to-from))
	if err != nil {
		return nil, errf(IOError, "read board: %v", err)
	}
	if int64(len(data)) != to-from {
		return nil, errf(IOError, "read board: got %d of %d bytes", len(data), to-from)
	}
	return data, nil
}

// readLog returns the committed part of board.jsonl. An unterminated tail is
// an interrupted append: with repair it is backed up and truncated, without
// it is ignored.
func (s *Store) readLog(repair bool) ([]byte, error) {
	data, err := os.ReadFile(s.path(logFile))
	if err != nil {
		return nil, errf(IOError, "read board: %v", err)
	}
	if len(data) == 0 || data[len(data)-1] == '\n' {
		return data, nil
	}
	keep := bytes.LastIndexByte(data, '\n') + 1
	if repair {
		backup := s.path(filepath.Join("artifacts", fmt.Sprintf("torn-tail-%d.bin", s.Now().UnixNano())))
		if err := os.WriteFile(backup, data[keep:], 0o600); err != nil {
			return nil, errf(IOError, "back up torn tail: %v", err)
		}
		if err := os.Truncate(s.path(logFile), int64(keep)); err != nil {
			return nil, errf(IOError, "truncate torn tail: %v", err)
		}
	}
	return data[:keep], nil
}

// scanEvents parses complete lines starting at offset and checks that ids
// continue from lastID without gaps.
func scanEvents(data []byte, offset, lastID int64, fn func(*Event, int64) error) error {
	pos := offset
	for pos < int64(len(data)) {
		end := int64(bytes.IndexByte(data[pos:], '\n'))
		line := data[pos : pos+end]
		next := pos + end + 1
		var ev Event
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&ev); err != nil || dec.More() {
			return errf(BoardCorrupt, "line at byte %d is not a valid event; manual recovery required", pos)
		}
		if ev.ID != lastID+1 {
			return errf(BoardCorrupt, "event id %d follows %d; manual recovery required", ev.ID, lastID)
		}
		lastID = ev.ID
		if err := fn(&ev, next); err != nil {
			return err
		}
		pos = next
	}
	return nil
}

// replay applies the complete event lines in data, which start at log byte
// base, to st and reports whether anything was replayed.
func replay(st *State, data []byte, base int64) (bool, error) {
	replayed := false
	err := scanEvents(data, 0, st.LastEventID, func(ev *Event, next int64) error {
		replayed = true
		if err := applyCommitted(st, ev, base+next); err != nil {
			return errf(BoardCorrupt, "event %d is rejected on replay (%v); manual recovery required", ev.ID, err)
		}
		return nil
	})
	return replayed, err
}

// load returns the state at the end of the committed log, using state.json
// when it is consistent with the log and replaying from scratch otherwise.
func (s *Store) load(repair bool) (*State, error) {
	data, err := s.readLog(repair)
	if err != nil {
		return nil, err
	}
	st := s.readSnapshot(data)
	replayed, err := replay(st, data[st.LastOffset:], st.LastOffset)
	if err != nil {
		return nil, err
	}
	if repair && replayed {
		// The snapshot is only a cache; a failure here is repaired next time.
		_ = s.writeSnapshot(st)
	}
	return st, nil
}

// loadLatest returns the state at the committed end of the log. When state.json
// is trustworthy it reads only the bytes appended after it, so an idle reader
// does not reread a long history.
func (s *Store) loadLatest() (*State, error) {
	info, err := os.Stat(s.path(logFile))
	if err != nil {
		return nil, errf(IOError, "read board: %v", err)
	}
	st := s.snapshotAt(info.Size())
	if st == nil {
		return s.load(false)
	}
	if st.LastOffset == info.Size() {
		return st, nil
	}
	data, err := readFileRange(s.path(logFile), st.LastOffset, info.Size())
	if err != nil {
		return nil, err
	}
	// An unterminated tail is an append in progress or a torn write.
	data = data[:bytes.LastIndexByte(data, '\n')+1]
	if _, err := replay(st, data, st.LastOffset); err != nil {
		return nil, err
	}
	return st, nil
}

// snapshotAt returns state.json when its boundary is the end of a committed
// line in a log of the given size. Only the last line is read; nil means the
// snapshot cannot be trusted and the log must be replayed.
func (s *Store) snapshotAt(size int64) *State {
	raw, err := os.ReadFile(s.path(snapshotFile))
	if err != nil {
		return nil
	}
	st := NewState()
	if json.Unmarshal(raw, st) != nil || st.SchemaVersion != SchemaVersion ||
		st.LastOffset < 0 || st.LastOffset > size {
		return nil
	}
	if st.LastOffset == 0 {
		if st.LastEventID != 0 {
			return nil
		}
		return st
	}
	if id, ok := s.lastEventIDBefore(st.LastOffset); !ok || id != st.LastEventID {
		return nil
	}
	return st
}

// lastEventIDBefore returns the id of the event line ending at offset, reading
// backwards from that boundary instead of the whole log.
func (s *Store) lastEventIDBefore(offset int64) (int64, bool) {
	f, err := os.Open(s.path(logFile))
	if err != nil {
		return 0, false
	}
	defer f.Close()
	var last [1]byte
	if _, err := f.ReadAt(last[:], offset-1); err != nil || last[0] != '\n' {
		return 0, false
	}
	const chunk = 32 << 10
	var line []byte
	for end := offset - 1; end > 0; {
		start := end - chunk
		if start < 0 {
			start = 0
		}
		buf := make([]byte, end-start)
		if _, err := f.ReadAt(buf, start); err != nil {
			return 0, false
		}
		if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
			line = append(buf[i+1:], line...)
			break
		}
		line = append(buf, line...)
		end = start
	}
	var ev struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return 0, false
	}
	return ev.ID, true
}

// readSnapshot returns state.json if it matches the log, or an empty state.
func (s *Store) readSnapshot(data []byte) *State {
	raw, err := os.ReadFile(s.path(snapshotFile))
	if err != nil {
		return NewState()
	}
	st := NewState()
	if json.Unmarshal(raw, st) != nil || st.SchemaVersion != SchemaVersion ||
		st.LastOffset < 0 || st.LastOffset > int64(len(data)) {
		return NewState()
	}
	if st.LastOffset == 0 {
		if st.LastEventID != 0 {
			return NewState()
		}
		return st
	}
	if data[st.LastOffset-1] != '\n' {
		return NewState()
	}
	start := bytes.LastIndexByte(data[:st.LastOffset-1], '\n') + 1
	var last struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal(data[start:st.LastOffset-1], &last) != nil || last.ID != st.LastEventID {
		return NewState()
	}
	return st
}

func (s *Store) writeSnapshot(st *State) error {
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return errf(IOError, "encode snapshot: %v", err)
	}
	tmp := s.path(snapshotFile + ".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return errf(IOError, "write snapshot: %v", err)
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return errf(IOError, "write snapshot: %v", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return errf(IOError, "sync snapshot: %v", err)
	}
	if err := f.Close(); err != nil {
		return errf(IOError, "close snapshot: %v", err)
	}
	if err := os.Rename(tmp, s.path(snapshotFile)); err != nil {
		return errf(IOError, "publish snapshot: %v", err)
	}
	return syncDir(s.dir)
}

func syncDir(dir string) error {
	// Windows cannot open a directory for fsync; rename durability there
	// comes from the file system itself.
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return errf(IOError, "open dir: %v", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, fs.ErrInvalid) {
		return errf(IOError, "sync dir: %v", err)
	}
	return nil
}
