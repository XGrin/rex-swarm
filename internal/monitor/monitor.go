// Package monitor is the single resident scheduler (§7). It never calls a
// model: it turns board events into deliveries, wakes members only when the
// runtime shows they are safely idle, and records every step on the board.
package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"rex-swarm/internal/adapter"
	"rex-swarm/internal/board"
	"rex-swarm/internal/registry"
	"rex-swarm/internal/runtime"
)

type Config struct {
	AckTimeout     time.Duration
	RexInterval    time.Duration
	HealthInterval time.Duration
	StallAfter     time.Duration
	StatusTimeout  time.Duration
	SubmitTimeout  time.Duration
	Now            func() time.Time
	// Command is how the pointer names the swarm CLI. An absolute path
	// works even in harnesses whose shell tool resets PATH, as codex does.
	Command string
	// CaptureLines bounds the terminal tail read for rate-limit patterns.
	CaptureLines int
	// Adapters maps harness names to their measured declarations. A harness
	// without patterns is never classified.
	Adapters map[string]*adapter.Adapter
	// Registry is the frozen registry snapshot used to authorize fallbacks.
	// Nil means no pool or concurrency limits are declared.
	Registry *registry.Config
	// Fallback carries out an authorized handoff to agent. Nil disables
	// automatic transfer, as when the Monitor runs without the CLI path.
	Fallback func(ctx context.Context, task *board.Task, member, agent string) error
	// AssignReview prepares and assigns an open review to a running verifier.
	AssignReview func(ctx context.Context, task string, assignment board.ReviewAssignment) error
	// RecoverLaunches registers a confirmed process after an interrupted start.
	// It reports whether it acquired the launch lock and checked the intents.
	RecoverLaunches func(ctx context.Context) (checked bool, err error)
}

type Monitor struct {
	store *board.Store
	rt    runtime.Runtime
	cfg   Config
	lock  *flock.Flock
	// cursor is the first event not yet fully turned into deliveries. It is
	// only an optimization: every request below has a stable request_id, so
	// rescanning from zero after a restart creates nothing twice.
	cursor             int64
	tickMu             sync.Mutex
	lastHealth         time.Time
	lastLaunchRecovery time.Time
	lastRex            map[string]time.Time
	rexFailures        map[string]int
	lastStatus         map[string]runtime.Status
	lastBusyAt         time.Time
	reviewPrepRetries  map[string]reviewPrepRetry
	// fallbackFailures holds the last failed transfer per task epoch; a
	// failure is retried only after reprieve.
	fallbackFailures map[string]time.Time
	// initialEventID marks the board tip when this Monitor started so
	// historical cancel/handoff events do not trigger late interrupts.
	initialEventID    int64
	interrupted       map[string]bool
	resetDone         map[string]bool
	pendingInterrupts map[string]int64
}

// Acquire takes the single-instance lock and returns a Monitor.
func Acquire(store *board.Store, rt runtime.Runtime, cfg Config) (*Monitor, error) {
	if cfg.AckTimeout <= 0 {
		cfg.AckTimeout = 60 * time.Second
	}
	if cfg.RexInterval <= 0 {
		cfg.RexInterval = 5 * time.Second
	}
	if cfg.HealthInterval <= 0 {
		cfg.HealthInterval = 30 * time.Second
	}
	if cfg.StallAfter <= 0 {
		cfg.StallAfter = 60 * time.Second
	}
	if cfg.StatusTimeout <= 0 {
		cfg.StatusTimeout = 12 * time.Second
	}
	if cfg.SubmitTimeout <= 0 {
		cfg.SubmitTimeout = 20 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Command == "" {
		cfg.Command = "swarm"
	}
	fl := flock.New(filepath.Join(store.Dir(), ".monitor.lock"), flock.SetPermissions(0o600))
	ok, err := fl.TryLock()
	if err != nil {
		fl.Close()
		return nil, &board.Error{Code: board.IOError, Msg: "monitor lock: " + err.Error()}
	}
	if !ok {
		fl.Close()
		return nil, &board.Error{Code: board.StateConflict, Msg: "another monitor is running for this swarm"}
	}
	var initialEventID int64
	if st, err := store.State(); err == nil && st != nil {
		initialEventID = st.LastEventID
	}
	return &Monitor{
		store:             store,
		rt:                rt,
		cfg:               cfg,
		lock:              fl,
		lastRex:           map[string]time.Time{},
		rexFailures:       map[string]int{},
		lastStatus:        map[string]runtime.Status{},
		reviewPrepRetries: map[string]reviewPrepRetry{},
		fallbackFailures:  map[string]time.Time{},
		initialEventID:    initialEventID,
		interrupted:       map[string]bool{},
		resetDone:         map[string]bool{},
		pendingInterrupts: map[string]int64{},
	}, nil
}

func (m *Monitor) Close() error {
	defer m.lock.Close()
	return m.lock.Unlock()
}

// Run ticks until ctx is done, calling after with the result of every tick.
// A failed tick is retried on the next interval; it never stops the loop.
func (m *Monitor) Run(ctx context.Context, interval time.Duration, after func(error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		err := m.Tick(ctx)
		if after != nil {
			after(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick runs one pass: recover interrupted dispatches, check member health,
// schedule reviews, detect swarm-wide stalls, derive deliveries, flag ACK
// timeouts, then wake members that are safe to wake.
func (m *Monitor) Tick(ctx context.Context) error {
	m.tickMu.Lock()
	defer m.tickMu.Unlock()
	steps := []func(context.Context) error{m.recover, m.health, m.scheduleReviews, m.checkStall, m.derive, m.timeouts, m.dispatch}
	for _, step := range steps {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

// fatal separates storage failures, which stop the tick, from rejections,
// which mean the board moved on since this tick read it and are skipped.
func fatal(err error) bool {
	switch board.CodeOf(err) {
	case board.IOError, board.LockTimeout, board.BoardCorrupt:
		return true
	}
	return false
}

func (m *Monitor) append(from, typ, task, reqID string, data any) (board.Result, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return board.Result{}, err
	}
	return m.store.Append(board.Request{RequestID: reqID, From: from, Type: typ, Task: task, Data: raw})
}

// recover handles dispatch intents left by an interrupted tick: whether the
// text reached the terminal is unknown, so the delivery becomes uncertain.
func (m *Monitor) recover(ctx context.Context) error {
	st, err := m.store.State()
	if err != nil {
		return err
	}
	for _, d := range sortedDeliveries(st) {
		if d.State != board.DeliveryIntent {
			continue
		}
		_, err := m.append(board.ActorMonitor, "delivery_send", "", fmt.Sprintf("monitor:recover:%d:%d:%d", d.ID, d.Retries, d.Failures),
			map[string]any{"delivery_id": d.ID, "result": board.DeliveryUncertain, "reason": "dispatch was interrupted"})
		if err != nil && fatal(err) {
			return err
		}
	}
	if m.cfg.RecoverLaunches != nil && len(st.MemberLaunches) > 0 && !st.Control.Stopped && !board.TerminalPhase(st.Phase) {
		now := m.cfg.Now()
		if m.lastLaunchRecovery.IsZero() || now.Sub(m.lastLaunchRecovery) >= m.cfg.HealthInterval {
			checked, err := m.cfg.RecoverLaunches(ctx)
			if err != nil && fatal(err) {
				return err
			}
			if checked {
				m.lastLaunchRecovery = now
			}
		}
	}
	return nil
}

type target struct {
	member string
	// relevant is false when the target no longer needs this event, e.g. the
	// task moved to someone else before the member was registered.
	relevant bool
}

func decodeData(ev *board.Event, v any) {
	if len(ev.Data) > 0 {
		_ = json.Unmarshal(ev.Data, v)
	}
}

// targets maps an event to the members it should wake. It reads recipients
// from the event itself so a rescan after restart reaches the same members.
func targets(st *board.State, ev *board.Event) []target {
	t := st.Tasks[ev.Task]
	var out []target
	switch ev.Type {
	case "assign", "handoff", "restart":
		// Only the event that opened the current epoch still needs its worker;
		// an older one was superseded by a later assign, handoff or restart.
		if t != nil && len(t.Attempts) > 0 {
			ok := t.EpochEventID == ev.ID && t.State == board.Assigned
			out = append(out, target{t.Attempts[len(t.Attempts)-1].Worker, ok})
		}
	case "task_update":
		// When the coordinator updates the spec while a worker already holds
		// the task, wake that worker with the new brief.
		if eventHasSpecChange(ev) && t != nil && len(t.Attempts) > 0 &&
			(t.State == board.Assigned || t.State == board.Running) {
			out = append(out, target{t.Attempts[len(t.Attempts)-1].Worker, true})
		}
	case "review_assign":
		var d struct {
			Verifier string `json:"verifier"`
		}
		decodeData(ev, &d)
		ok := t != nil && t.Review != nil && t.Review.ID == ev.ID && t.State == board.ReviewPending
		out = append(out, target{d.Verifier, ok})
	case "answer":
		var d struct {
			QuestionID int64 `json:"question_id"`
		}
		decodeData(ev, &d)
		if q := st.Questions[d.QuestionID]; q != nil {
			out = append(out, target{q.From, true})
		}
	case "integration":
		var d struct {
			Commit string `json:"integration_commit"`
		}
		decodeData(ev, &d)
		for _, down := range sortedTasks(st) {
			if down.BaseStale && down.RequiredBase == d.Commit && len(down.Attempts) > 0 &&
				(down.State == board.Assigned || down.State == board.Running || down.State == board.Blocked) {
				out = append(out, target{down.Attempts[len(down.Attempts)-1].Worker, true})
			}
		}
	case "note", "question":
		for _, to := range ev.To {
			out = append(out, target{to, true})
		}
		if ev.Type == "question" && ev.From != board.ActorCoordinator && !slices.Contains(ev.To, board.ActorCoordinator) {
			q := st.Questions[ev.ID]
			out = append(out, target{board.ActorCoordinator, q != nil && q.AnswerID == 0})
		}
	case "stall":
		var d struct {
			Target string `json:"target"`
		}
		decodeData(ev, &d)
		if d.Target != "" {
			out = append(out, target{d.Target, true})
		}
	default:
		if ok, relevant := coordinatorEvent(st, t, ev); ok {
			out = append(out, target{board.ActorCoordinator, relevant})
		}
	}
	return out
}

// coordinatorEvent reports whether ev is one the coordinator has to act on,
// and whether it still needs action. Events about the coordinator's own
// deliveries are not sent back to it.
func coordinatorEvent(st *board.State, t *board.Task, ev *board.Event) (bool, bool) {
	var d struct {
		EvidenceID int64  `json:"evidence_id"`
		DeliveryID int64  `json:"delivery_id"`
		Result     string `json:"result"`
		Member     string `json:"member"`
		Generation int    `json:"generation"`
		State      string `json:"state"`
	}
	decodeData(ev, &d)
	del := st.Deliveries[d.DeliveryID]
	othersDelivery := del != nil && del.Member != board.ActorCoordinator
	switch ev.Type {
	case "evidence":
		// A new evidence needs a verifier.
		return true, t != nil && t.Evidence != nil && t.Evidence.ID == ev.ID && t.State == board.ReviewPending && t.Review == nil
	case "verdict":
		return true, t != nil && t.Evidence != nil && t.Evidence.ID == d.EvidenceID &&
			(t.State == board.Verified || t.State == board.ChangesRequested || t.State == board.Blocked)
	case "block":
		return true, t != nil && t.State == board.Blocked
	case "approve":
		// The user approved delivery; the coordinator runs swarm merge.
		return true, st.Phase == board.PhaseAwaitingApproval && st.Swarm.Approval != nil && st.Swarm.Approval.EventID == ev.ID
	case "delivery_send":
		return d.Result == board.DeliveryUncertain, othersDelivery && del.State == board.DeliveryUncertain
	case "delivery_expire":
		return true, othersDelivery && del.State == board.DeliveryExpired
	case "delivery_timeout":
		return true, othersDelivery && del.State == board.DeliverySent && del.TimedOut
	case "runtime_state":
		mem := st.Members[d.Member]
		return d.State == "exited", d.Member != board.ActorCoordinator && mem != nil && mem.Generation == d.Generation && mem.RuntimeState == "exited"
	}
	return false, false
}

// derive turns new events into deliveries and runs automatic rework.
func (m *Monitor) derive(context.Context) error {
	st, err := m.store.State()
	if err != nil {
		return err
	}
	// Stopping scheduling is a control bit, not a phase (§8.4): hold the
	// cursor so an explicit resume catches up instead of losing events. A
	// terminal phase schedules nothing either, so teardown never races us.
	if st.Control.Stopped || board.TerminalPhase(st.Phase) {
		return nil
	}
	events, err := m.store.Events(m.cursor)
	if err != nil {
		return err
	}
	resolvedSoFar := true
	for i := range events {
		ev := &events[i]
		m.queueSupersededInterrupts(st, ev)
		resolved := true
		for _, tg := range targets(st, ev) {
			mem, registered := st.Members[tg.member]
			if !tg.relevant || st.Covers(tg.member, ev.ID) {
				continue
			}
			if !registered || mem.Stopped {
				resolved = false
				continue
			}
			_, err := m.append(board.ActorMonitor, "delivery_create", "", fmt.Sprintf("monitor:delivery:%d:%s", ev.ID, tg.member),
				map[string]any{"member": tg.member, "source_event_ids": []int64{ev.ID}})
			if err != nil {
				if fatal(err) {
					return err
				}
				continue
			}
			if st, err = m.store.State(); err != nil {
				return err
			}
		}
		changed, waiting, err := m.autoRework(st, ev)
		if err != nil {
			return err
		}
		if changed {
			if st, err = m.store.State(); err != nil {
				return err
			}
		}
		if waiting {
			resolved = false
		}
		if resolvedSoFar && resolved {
			m.cursor = ev.ID
		} else {
			resolvedSoFar = false
		}
	}
	return nil
}

// autoRework sends a task back to its previous worker when the coordinator
// pre-authorized it (D2) and the limit allows. changed reports that it wrote
// to the board; waiting reports that the rework is due but its worker is not
// registered, so the event must be scanned again.
func (m *Monitor) autoRework(st *board.State, ev *board.Event) (changed, waiting bool, err error) {
	type job struct{ task, reqID string }
	var jobs []job
	switch ev.Type {
	case "verdict":
		var d struct {
			Result string `json:"result"`
			Epoch  int    `json:"assignment_epoch"`
		}
		decodeData(ev, &d)
		if t := st.Tasks[ev.Task]; d.Result == "changes" && t != nil && t.Epoch == d.Epoch && t.Reason == "changes" {
			jobs = append(jobs, job{ev.Task, fmt.Sprintf("core:auto_rework:%d", ev.ID)})
		}
	case "integration":
		var d struct {
			Commit string `json:"integration_commit"`
		}
		decodeData(ev, &d)
		for _, t := range sortedTasks(st) {
			if t.Reason == "base_stale" && t.RequiredBase == d.Commit && slices.Contains(t.Spec.Deps(), ev.Task) {
				jobs = append(jobs, job{t.ID, fmt.Sprintf("core:auto_rework:%d:%s", ev.ID, t.ID)})
			}
		}
	}
	for _, j := range jobs {
		t := st.Tasks[j.task]
		if t.State != board.ChangesRequested || !t.AutoRework || t.ReworkCount >= t.Limits.MaxRework || len(t.Attempts) == 0 {
			continue
		}
		last := t.Attempts[len(t.Attempts)-1]
		if mem := st.Members[last.Worker]; mem == nil || mem.Stopped {
			waiting = true
			continue
		}
		base := last.BaseCommit
		if t.RequiredBase != "" {
			base = t.RequiredBase
		}
		_, err := m.append(board.ActorCore, "assign", t.ID, j.reqID,
			map[string]any{"worker": last.Worker, "agent": last.Agent, "base_commit": base, "reason": "automatic rework"})
		if err != nil {
			if fatal(err) {
				return changed, waiting, err
			}
			continue
		}
		changed = true
	}
	return changed, waiting, nil
}

func (m *Monitor) timeouts(ctx context.Context) error {
	st, err := m.store.State()
	if err != nil {
		return err
	}
	now := m.cfg.Now()
	for _, d := range sortedDeliveries(st) {
		if d.State != board.DeliverySent || d.TimedOut {
			continue
		}
		sent, err := time.Parse(time.RFC3339, d.SentAt)
		if err != nil || now.Sub(sent) < m.cfg.AckTimeout {
			continue
		}
		// R4: a member that is still busy or waiting for permission received
		// the pointer and has not finished its turn yet; do not emit a false
		// ACK timeout while it is actively working.
		if mem := st.Members[d.Member]; mem != nil && !mem.Stopped {
			status, have := m.lastStatus[mem.ID]
			if !have || m.rexDue(mem.ID, now) {
				status = m.queryStatus(ctx, mem.SessionID, mem.BlockID)
				m.recordRexQuery(mem.ID, now, status.State)
				m.lastStatus[mem.ID] = status
				if status.State == runtime.Busy {
					m.lastBusyAt = now
				}
				if err := m.observe(st, mem, status); err != nil && fatal(err) {
					return err
				}
			}
			if status.State == runtime.Busy || status.State == runtime.WaitingPermission {
				continue
			}
		}
		if _, err := m.append(board.ActorMonitor, "delivery_timeout", "", fmt.Sprintf("monitor:timeout:%d", d.ID),
			map[string]any{"delivery_id": d.ID}); err != nil && fatal(err) {
			return err
		}
	}
	return nil
}

// Pointer is the only text the Monitor ever types into an agent terminal.
func Pointer(command, member string, delivery int64) string {
	return fmt.Sprintf("Swarm %s: run %s inbox --delivery %d and follow the task brief. Manage terminals through swarm.", member, command, delivery)
}

// next picks the delivery to wake member with, or nil when the member must
// wait: an earlier delivery is unacknowledged, or uncertain and waiting for a
// person to check the terminal (swarm delivery retry).
func next(st *board.State, member string) *board.Delivery {
	var pending *board.Delivery
	for _, d := range st.MemberDeliveries(member) {
		switch d.State {
		case board.DeliverySent, board.DeliveryIntent, board.DeliveryUncertain:
			return nil
		case board.DeliveryPending:
			if pending == nil {
				pending = d
			}
		}
	}
	return pending
}

func (m *Monitor) dispatch(ctx context.Context) error {
	st, err := m.store.State()
	if err != nil {
		return err
	}
	if st.Control.Stopped || board.TerminalPhase(st.Phase) {
		return nil
	}
	m.flushPendingInterrupts(ctx, st)
	var events map[int64]*board.Event
	ensureEvents := func() map[int64]*board.Event {
		if events == nil {
			events, _ = m.loadEventIndex()
		}
		return events
	}
	for _, mem := range sortedMembers(st) {
		if mem.Paused || mem.Stopped || st.MemberLaunches[mem.ID] != nil {
			continue
		}
		// A member confirmed rate limited is not safe to type into: its
		// harness just refused a turn. The health pass owns that state and
		// clears it once the capture no longer matches, so dispatch must neither
		// send a pointer nor overwrite the state with a structured idle.
		if mem.RuntimeState == string(runtime.RateLimited) {
			continue
		}
		d := next(st, mem.ID)
		if d == nil {
			continue
		}
		if mem.Role == board.RoleVerifier && reviewDeliveryWaits(st, ensureEvents(), d) {
			continue
		}
		if d.Failures >= board.MaxDeliveryRetries {
			if _, err := m.append(board.ActorMonitor, "delivery_expire", "", fmt.Sprintf("monitor:expire:%d", d.ID),
				map[string]any{"delivery_id": d.ID, "reason": "retry limit reached"}); err != nil && fatal(err) {
				return err
			}
			continue
		}
		now := m.cfg.Now()
		if !m.rexDue(mem.ID, now) {
			continue
		}
		status := m.queryStatus(ctx, mem.SessionID, mem.BlockID)
		m.recordRexQuery(mem.ID, now, status.State)
		if err := m.observe(st, mem, status); err != nil && fatal(err) {
			return err
		}
		if !status.Wakeable(mem.PID) {
			if status.State == runtime.Busy {
				status = m.maybeInterrupt(ctx, st, mem, d, status, ensureEvents())
			}
			if !status.Wakeable(mem.PID) {
				continue
			}
		}
		m.maybeResetContext(ctx, st, mem, d, ensureEvents())
		base := fmt.Sprintf("%d:%s:%d:%d", d.ID, d.State, d.Retries, d.Failures)
		if _, err := m.append(board.ActorMonitor, "delivery_dispatch", "", "monitor:dispatch:"+base,
			map[string]any{"delivery_id": d.ID, "generation": mem.Generation}); err != nil {
			if fatal(err) {
				return err
			}
			continue
		}
		result, reason := runtime.Failed, "member stopped being safe to wake"
		if m.queryStatus(ctx, mem.SessionID, mem.BlockID).Wakeable(mem.PID) {
			result, reason = m.submitWithTimeout(ctx, mem.SessionID, mem.BlockID, Pointer(m.cfg.Command, mem.ID, d.ID))
		}
		m.recordSubmitResult(mem.ID, result)
		if _, err := m.append(board.ActorMonitor, "delivery_send", "", "monitor:send:"+base,
			map[string]any{"delivery_id": d.ID, "result": string(result), "reason": reason}); err != nil && fatal(err) {
			return err
		}
	}
	return nil
}

// observe records a change of a member's runtime state. Repeated samples of
// the same state are not written (§4.3).
func (m *Monitor) observe(st *board.State, mem *board.Member, status runtime.Status) error {
	state := string(status.State)
	if state == mem.RuntimeState {
		return nil
	}
	_, err := m.append(board.ActorMonitor, "runtime_state", "", fmt.Sprintf("monitor:rs:%s:%d:%s:%d", mem.ID, mem.Generation, state, st.LastEventID),
		map[string]any{"member": mem.ID, "generation": mem.Generation, "state": state})
	return err
}

func sortedDeliveries(st *board.State) []*board.Delivery {
	out := make([]*board.Delivery, 0, len(st.Deliveries))
	for _, d := range st.Deliveries {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func sortedMembers(st *board.State) []*board.Member {
	out := make([]*board.Member, 0, len(st.Members))
	for _, mem := range st.Members {
		out = append(out, mem)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func sortedTasks(st *board.State) []*board.Task {
	out := make([]*board.Task, 0, len(st.Tasks))
	for _, t := range st.Tasks {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
