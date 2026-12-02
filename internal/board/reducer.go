package board

import (
	"bytes"
	"encoding/json"
	"slices"

	"rex-swarm/internal/task"
)

// Apply validates ev against s and applies it. It is deterministic and never
// touches the outside world, so replaying board.jsonl rebuilds the same state.
// On error s may be partially modified; callers apply to a clone.
func Apply(s *State, ev *Event) error {
	if ev.From == "" {
		return errf(InvalidArgument, "event has no sender")
	}
	if ev.Type == "init" {
		return applyInit(s, ev)
	}
	if s.Swarm == nil {
		return errf(StateConflict, "swarm is not initialized")
	}
	h, ok := handlers[ev.Type]
	if !ok {
		return errf(InvalidArgument, "unknown event type %q", ev.Type)
	}
	if terminalPhase(s.Phase) && ev.Type != "note" && ev.Type != "teardown" && ev.Type != "member_launch_cancel" {
		return errf(StateConflict, "swarm is %s", s.Phase)
	}
	if err := h(s, ev); err != nil {
		return err
	}
	reopenIfChanged(s)
	return nil
}

var handlers map[string]func(*State, *Event) error

func init() {
	handlers = map[string]func(*State, *Event) error{
		"task_create":    applyTaskCreate,
		"task_update":    applyTaskUpdate,
		"assign":         applyAssign,
		"task_start":     applyTaskStart,
		"evidence":       applyEvidence,
		"review_assign":  applyReviewAssign,
		"review_start":   applyReviewStart,
		"verdict":        applyVerdict,
		"integration":    applyIntegration,
		"gate":           applyGate,
		"approve":        applyApprove,
		"merged":         applyMerged,
		"invalidate":     applyInvalidate,
		"question":       applyQuestion,
		"answer":         applyAnswer,
		"block":          applyBlock,
		"resume":         applyResume,
		"handoff":        applyHandoff,
		"restart":        applyRestart,
		"review_handoff": applyReviewHandoff,
		"cancel":         applyCancel,
		"fail":           applyFail,
		"note":           applyNote,

		"stop":              applyStop,
		"resume_scheduling": applyResumeScheduling,
		"teardown":          applyTeardown,

		"member_launch":        applyMemberLaunch,
		"member_launch_cancel": applyMemberLaunchCancel,
		"member_register":      applyMemberRegister,
		"member_stop":          applyMemberStop,
		"member_pause":         applyMemberPause,
		"member_resume":        applyMemberResume,
		"runtime_state":        applyRuntimeState,
		"delivery_create":      applyDeliveryCreate,
		"delivery_dispatch":    applyDeliveryDispatch,
		"delivery_send":        applyDeliverySend,
		"ack":                  applyAck,
		"delivery_timeout":     applyDeliveryTimeout,
		"delivery_expire":      applyDeliveryExpire,
		"delivery_retry":       applyDeliveryRetry,
		"stall":                applyStall,
	}
}

func terminalPhase(p string) bool {
	return p == PhaseCompleted || p == PhaseFailed || p == PhaseCancelled
}

// TerminalPhase reports whether p is a phase the swarm does not leave.
func TerminalPhase(p string) bool { return terminalPhase(p) }

func terminalTask(state string) bool { return state == Failed || state == Cancelled }

func isMember(id string) bool {
	switch id {
	case ActorCoordinator, ActorCore, ActorMonitor, ActorUser:
		return false
	}
	return task.ValidID(id)
}

func requireActor(ev *Event, allowed ...string) error {
	if slices.Contains(allowed, ev.From) {
		return nil
	}
	return errf(Unauthorized, "%s may not send %s", ev.From, ev.Type)
}

func requireState(t *Task, ev *Event, allowed ...string) error {
	if slices.Contains(allowed, t.State) {
		return nil
	}
	return errf(StateConflict, "%s is not allowed while task %s is %s", ev.Type, t.ID, t.State)
}

func decode(ev *Event, v any) error {
	data := []byte(ev.Data)
	if len(data) == 0 {
		data = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errf(InvalidArgument, "%s data: %v", ev.Type, err)
	}
	return nil
}

func getTask(s *State, ev *Event) (*Task, error) {
	if ev.Task == "" {
		return nil, errf(InvalidArgument, "%s requires a task", ev.Type)
	}
	t, ok := s.Tasks[ev.Task]
	if !ok {
		return nil, errf(InvalidArgument, "unknown task %s", ev.Task)
	}
	if terminalTask(t.State) {
		return nil, errf(StateConflict, "task %s is %s", t.ID, t.State)
	}
	return t, nil
}

func checkLimits(l Limits) error {
	if l.MaxRework < 0 || l.MaxHandoffs < 0 || l.MaxRestarts < 0 {
		return errf(InvalidArgument, "limits must not be negative")
	}
	return nil
}

func applyInit(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator); err != nil {
		return err
	}
	if s.Swarm != nil || s.LastEventID != 0 {
		return errf(StateConflict, "swarm is already initialized")
	}
	var d struct {
		ID           string  `json:"swarm_id"`
		Repo         string  `json:"repo"`
		Goal         string  `json:"goal"`
		TargetBranch string  `json:"target_branch"`
		BaseCommit   string  `json:"base_commit"`
		Limits       *Limits `json:"limits"`
		TestCommand  string  `json:"test_command"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	if d.Goal == "" || d.TargetBranch == "" || d.BaseCommit == "" || d.Limits == nil || d.Repo == "" || d.TestCommand == "" {
		return errf(InvalidArgument, "init requires repo, goal, target_branch, base_commit, test_command and limits")
	}
	// The id names branches and directories, so it follows the id rules.
	if !task.ValidID(d.ID) {
		return errf(InvalidArgument, "invalid swarm id %q", d.ID)
	}
	if err := checkLimits(*d.Limits); err != nil {
		return err
	}
	s.Swarm = &Swarm{ID: d.ID, Repo: d.Repo, Goal: d.Goal, TargetBranch: d.TargetBranch, BaseCommit: d.BaseCommit, Limits: *d.Limits,
		TestCommand: d.TestCommand, IntegrationHead: d.BaseCommit}
	s.Phase = PhasePlanning
	return nil
}

func validateSpec(sp Spec) error {
	if sp.Scope == "" || sp.Forbidden == "" || sp.DoneDefinition == "" || sp.Delivery == "" || sp.DependsOn == nil {
		return errf(InvalidArgument, "spec requires scope, forbidden, depends_on, done_definition and delivery")
	}
	for _, p := range sp.Paths {
		if !task.ValidPathGlob(p) {
			return errf(InvalidArgument, "invalid path glob %q", p)
		}
	}
	return nil
}

func depGraph(s *State) map[string][]string {
	g := make(map[string][]string, len(s.Tasks))
	for id, t := range s.Tasks {
		g[id] = t.Spec.deps()
	}
	return g
}

func depsIntegrated(s *State, t *Task) bool {
	for _, d := range t.Spec.deps() {
		if s.Tasks[d].State != Integrated {
			return false
		}
	}
	return true
}

func applyTaskCreate(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator); err != nil {
		return err
	}
	if !task.ValidID(ev.Task) {
		return errf(InvalidArgument, "invalid task id %q", ev.Task)
	}
	if _, ok := s.Tasks[ev.Task]; ok {
		return errf(StateConflict, "task %s already exists", ev.Task)
	}
	var d struct {
		Spec Spec `json:"spec"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	if err := validateSpec(d.Spec); err != nil {
		return err
	}
	if err := task.ValidateDeps(ev.Task, d.Spec.deps(), depGraph(s)); err != nil {
		return errf(InvalidArgument, "%v", err)
	}
	t := &Task{ID: ev.Task, SpecVersion: 1, Spec: d.Spec, Limits: s.Swarm.Limits, State: Pending}
	if depsIntegrated(s, t) {
		t.State = Ready
	}
	s.Tasks[t.ID] = t
	return nil
}

// voidReview drops the current evidence and review, e.g. after a spec change.
func voidReview(t *Task) {
	t.Evidence = nil
	t.Review = nil
}

func applyTaskUpdate(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator); err != nil {
		return err
	}
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	var d struct {
		Spec   *Spec   `json:"spec"`
		Limits *Limits `json:"limits"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	if d.Spec == nil && d.Limits == nil {
		return errf(InvalidArgument, "task_update requires spec or limits")
	}
	if d.Limits != nil {
		if err := checkLimits(*d.Limits); err != nil {
			return err
		}
	}
	if d.Spec != nil {
		if err := validateSpec(*d.Spec); err != nil {
			return err
		}
		if !slices.Equal(d.Spec.deps(), t.Spec.deps()) {
			if t.State != Pending && t.State != Ready {
				return errf(StateConflict, "dependencies of task %s can only change while pending or ready", t.ID)
			}
			if err := task.ValidateDeps(t.ID, d.Spec.deps(), depGraph(s)); err != nil {
				return errf(InvalidArgument, "%v", err)
			}
		}
	}
	if d.Limits != nil {
		t.Limits = *d.Limits
	}
	if d.Spec == nil {
		return nil
	}
	t.Spec = *d.Spec
	t.SpecVersion++
	switch t.State {
	case Pending, Ready:
		t.State = Pending
		if depsIntegrated(s, t) {
			t.State = Ready
		}
	case ReviewPending, Reviewing, Verified:
		voidReview(t)
		t.AcceptedCommit = ""
		t.State, t.Reason = ChangesRequested, "spec_changed"
	case ChangesRequested:
		// The coordinator changed the brief, so the pre-authorized automatic
		// rework (T10, "spec unchanged") no longer applies.
		t.Reason = "spec_changed"
	}
	return nil
}

type assignData struct {
	Worker         string      `json:"worker"`
	Agent          string      `json:"agent"`
	BaseCommit     string      `json:"base_commit"`
	FallbackAgents []string    `json:"fallback_agents"`
	AutoRework     *bool       `json:"auto_rework"`
	Reason         string      `json:"reason"`
	Checkpoint     *Checkpoint `json:"checkpoint,omitempty"`
}

// newAttempt starts a fresh attempt with a fresh assignment epoch.
func newAttempt(t *Task, ev *Event, d assignData) error {
	if !isMember(d.Worker) || d.Agent == "" || d.BaseCommit == "" {
		return errf(InvalidArgument, "%s requires worker, agent and base_commit", ev.Type)
	}
	if t.RequiredBase != "" && d.BaseCommit != t.RequiredBase {
		return errf(StaleBase, "task %s must start from %s", t.ID, t.RequiredBase)
	}
	no := len(t.Attempts) + 1
	if ev.Attempt != 0 && ev.Attempt != no {
		return errf(StaleEpoch, "next attempt of task %s is %d", t.ID, no)
	}
	t.MaxEpoch++
	t.Epoch = t.MaxEpoch
	t.EpochEventID = ev.ID
	t.Attempts = append(t.Attempts, &Attempt{No: no, Epoch: t.Epoch, Worker: d.Worker, Agent: d.Agent, BaseCommit: d.BaseCommit})
	t.BaseStale = false
	voidReview(t)
	t.Resume = nil
	t.State, t.Reason = Assigned, ""
	return nil
}

func applyAssign(s *State, ev *Event) error {
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	var d assignData
	if err := decode(ev, &d); err != nil {
		return err
	}
	switch t.State {
	case Ready:
		if err := requireActor(ev, ActorCoordinator); err != nil {
			return err
		}
	case ChangesRequested:
		if err := requireActor(ev, ActorCoordinator, ActorCore); err != nil {
			return err
		}
		if t.ReworkCount >= t.Limits.MaxRework {
			return errf(StateConflict, "task %s reached its rework limit", t.ID)
		}
		if ev.From == ActorCore {
			last := t.current()
			if !t.AutoRework || last == nil || d.Worker != last.Worker {
				return errf(Unauthorized, "automatic rework of %s must go to its previous worker with auto_rework enabled", t.ID)
			}
			if t.Reason == "spec_changed" {
				return errf(Unauthorized, "automatic rework of %s is not allowed after its spec changed", t.ID)
			}
		}
	default:
		return requireState(t, ev, Ready, ChangesRequested)
	}
	previous := ""
	if last := t.current(); last != nil {
		previous = last.Worker
	}
	if err := checkMemberLaunches(s, previous, d.Worker); err != nil {
		return err
	}
	if err := newAttempt(t, ev, d); err != nil {
		return err
	}
	if ev.From == ActorCoordinator {
		t.AutoRework = d.AutoRework == nil || *d.AutoRework
		t.FallbackAgents = d.FallbackAgents
	}
	if s.Phase == PhasePlanning {
		s.Phase = PhaseActive
	}
	return nil
}

type authority struct {
	AssignmentEpoch int `json:"assignment_epoch"`
	SpecVersion     int `json:"spec_version"`
}

// checkWorker verifies that ev comes from the current attempt's worker under
// the current assignment epoch and spec version.
func checkWorker(t *Task, ev *Event, a authority) (*Attempt, error) {
	cur := t.current()
	if cur == nil || ev.From != cur.Worker {
		return nil, errf(Unauthorized, "%s is not the current worker of %s", ev.From, t.ID)
	}
	if a.AssignmentEpoch != t.Epoch || (ev.Attempt != 0 && ev.Attempt != cur.No) {
		return nil, errf(StaleEpoch, "assignment epoch of %s is %d", t.ID, t.Epoch)
	}
	if a.SpecVersion != t.SpecVersion {
		return nil, errf(StaleEpoch, "spec version of %s is %d", t.ID, t.SpecVersion)
	}
	return cur, nil
}

func applyTaskStart(s *State, ev *Event) error {
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	var d authority
	if err := decode(ev, &d); err != nil {
		return err
	}
	if _, err := checkWorker(t, ev, d); err != nil {
		return err
	}
	if err := requireState(t, ev, Assigned); err != nil {
		return err
	}
	if s.MemberLaunches[ev.From] != nil {
		return errf(StateConflict, "member %s has an unresolved launch", ev.From)
	}
	t.State = Running
	return nil
}

type testResult struct {
	Command  string `json:"command"`
	ExitCode *int   `json:"exit_code"`
	Log      string `json:"log"`
}

func applyEvidence(s *State, ev *Event) error {
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	var d struct {
		authority
		BaseCommit  string       `json:"base_commit"`
		HeadCommit  string       `json:"head_commit"`
		DiffSummary string       `json:"diff_summary"`
		Tests       []testResult `json:"tests"`
		NoLogReason string       `json:"no_log_reason"`
		// ChangedFiles is filled in by the CLI from Git, not by the worker.
		ChangedFiles []string `json:"changed_files"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	cur, err := checkWorker(t, ev, d.authority)
	if err != nil {
		return err
	}
	if err := requireState(t, ev, Running); err != nil {
		return err
	}
	if d.BaseCommit == "" || d.HeadCommit == "" || len(d.Tests) == 0 {
		return errf(InvalidArgument, "evidence requires base_commit, head_commit and tests")
	}
	for _, tr := range d.Tests {
		if tr.Command == "" || tr.ExitCode == nil {
			return errf(InvalidArgument, "every test needs command and exit_code")
		}
		if tr.Log == "" && d.NoLogReason == "" {
			return errf(InvalidArgument, "every test needs a log path or no_log_reason")
		}
	}
	if t.BaseStale {
		if d.BaseCommit != t.RequiredBase {
			return errf(StaleBase, "dependencies of %s changed; rebase onto %s", t.ID, t.RequiredBase)
		}
		cur.BaseCommit = t.RequiredBase
		t.BaseStale = false
	} else if d.BaseCommit != cur.BaseCommit {
		return errf(StaleBase, "attempt %d of %s is based on %s", cur.No, t.ID, cur.BaseCommit)
	}
	cur.HeadCommit = d.HeadCommit
	t.Evidence = &Evidence{ID: ev.ID, Attempt: cur.No, Epoch: t.Epoch, SpecVersion: t.SpecVersion, BaseCommit: d.BaseCommit, HeadCommit: d.HeadCommit, ChangedFiles: d.ChangedFiles}
	t.Review = nil
	t.State = ReviewPending
	return nil
}

type evidenceRef struct {
	EvidenceID int64 `json:"evidence_id"`
}

func checkEvidence(t *Task, id int64) error {
	if t.Evidence == nil || t.Evidence.ID != id {
		return errf(StaleEvidence, "evidence %d is not the current evidence of %s", id, t.ID)
	}
	return nil
}

func applyReviewAssign(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator, ActorMonitor); err != nil {
		return err
	}
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	var d ReviewAssignment
	if err := decode(ev, &d); err != nil {
		return err
	}
	if d.Replaces != 0 && ev.From != ActorMonitor {
		return errf(StateConflict, "only an active Monitor can replace an unsent review")
	}
	if ev.From == ActorMonitor && d.VerifierGeneration != 0 && s.Control.Stopped {
		return errf(StateConflict, "review scheduling is stopped")
	}
	if err := s.CheckReviewAssignment(t, d, ev.From == ActorMonitor); err != nil {
		return err
	}
	if d.Replaces != 0 {
		s.withdrawReviewDelivery(t.Review)
	}
	t.Review = &Review{ID: ev.ID, EvidenceID: d.EvidenceID, Verifier: d.Verifier, State: ReviewAssigned}
	return nil
}

type reviewRef struct {
	evidenceRef
	ReviewID int64 `json:"review_id,omitempty"`
}

func checkVerifier(t *Task, ev *Event, reviewID int64) error {
	if t.Review == nil || ev.From != t.Review.Verifier {
		return errf(Unauthorized, "%s is not the assigned verifier of %s", ev.From, t.ID)
	}
	if reviewID != 0 && reviewID != t.Review.ID {
		return errf(StaleEvidence, "review %d is not the current review of %s", reviewID, t.ID)
	}
	return nil
}

func applyReviewStart(s *State, ev *Event) error {
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	var d reviewRef
	if err := decode(ev, &d); err != nil {
		return err
	}
	if err := checkVerifier(t, ev, d.ReviewID); err != nil {
		return err
	}
	if err := checkEvidence(t, d.EvidenceID); err != nil {
		return err
	}
	if err := requireState(t, ev, ReviewPending); err != nil {
		return err
	}
	t.Review.State = ReviewReviewing
	t.State = Reviewing
	return nil
}

func applyVerdict(s *State, ev *Event) error {
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	var d struct {
		reviewRef
		authority
		HeadCommit string `json:"head_commit"`
		Result     string `json:"result"`
		Log        string `json:"log"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	if err := checkVerifier(t, ev, d.ReviewID); err != nil {
		return err
	}
	if err := checkEvidence(t, d.EvidenceID); err != nil {
		return err
	}
	if d.AssignmentEpoch != t.Evidence.Epoch || d.AssignmentEpoch != t.Epoch {
		return errf(StaleEpoch, "assignment epoch of %s is %d", t.ID, t.Epoch)
	}
	if d.SpecVersion != t.SpecVersion {
		return errf(StaleEpoch, "spec version of %s is %d", t.ID, t.SpecVersion)
	}
	if d.HeadCommit != t.Evidence.HeadCommit {
		return errf(StaleEvidence, "evidence %d is for %s", d.EvidenceID, t.Evidence.HeadCommit)
	}
	if err := requireState(t, ev, Reviewing); err != nil {
		return err
	}
	switch d.Result {
	case "pass":
		t.Review.State = ReviewDone
		t.AcceptedCommit = d.HeadCommit
		t.State, t.Reason = Verified, ""
	case "changes":
		if ev.Body == "" || (d.Log == "" && len(ev.Refs) == 0) {
			return errf(InvalidArgument, "changes need a description and a log or event reference")
		}
		t.Review.State = ReviewDone
		t.ReworkCount++
		t.State, t.Reason = ChangesRequested, "changes"
		if t.ReworkCount >= t.Limits.MaxRework {
			block(t, "rework_limit", UnblockBy{Coordinator: true})
		}
	default:
		return errf(InvalidArgument, "verdict result must be pass or changes")
	}
	return nil
}

func applyIntegration(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCore, ActorCoordinator); err != nil {
		return err
	}
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	var d struct {
		IntegrationCommit string `json:"integration_commit"`
		Previous          string `json:"previous_commit"`
		TestExit          *int   `json:"test_exit_code"`
		TestLog           string `json:"test_log"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	if d.IntegrationCommit == "" || d.TestExit == nil {
		return errf(InvalidArgument, "integration requires integration_commit and test_exit_code")
	}
	if *d.TestExit != 0 {
		return errf(StateConflict, "integration tests failed with exit code %d", *d.TestExit)
	}
	if err := requireState(t, ev, Verified); err != nil {
		return err
	}
	// Integrations are serial: each one builds on the head the previous left.
	if d.Previous != s.Swarm.IntegrationHead {
		return errf(StaleEvidence, "integration branch is at %s, not %s", s.Swarm.IntegrationHead, d.Previous)
	}
	s.Swarm.IntegrationHead = d.IntegrationCommit
	t.IntegrationCommit = d.IntegrationCommit
	t.Integrations++
	t.State, t.Reason = Integrated, ""
	for _, down := range s.Tasks {
		if !slices.Contains(down.Spec.deps(), t.ID) {
			continue
		}
		switch down.State {
		case Pending:
			if depsIntegrated(s, down) {
				down.State = Ready
			}
			continue
		case Ready:
			// Not started yet; the next assign picks a fresh base.
			continue
		}
		if t.Integrations < 2 {
			continue
		}
		switch down.State {
		case Assigned, Running, ChangesRequested, Blocked:
			down.RequiredBase, down.BaseStale = d.IntegrationCommit, true
		case ReviewPending, Reviewing:
			down.RequiredBase, down.BaseStale = d.IntegrationCommit, true
			voidReview(down)
			down.State, down.Reason = ChangesRequested, "base_stale"
		}
	}
	return nil
}

func applyInvalidate(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator); err != nil {
		return err
	}
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	var d struct {
		Mode   string `json:"mode"`
		Reason string `json:"reason"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	if d.Reason == "" {
		return errf(InvalidArgument, "invalidate requires a reason")
	}
	if err := requireState(t, ev, Verified, Integrated); err != nil {
		return err
	}
	switch d.Mode {
	case "review":
		t.Review = nil
		t.State = ReviewPending
	case "rework":
		voidReview(t)
		t.State = ChangesRequested
	default:
		return errf(InvalidArgument, "invalidate mode must be review or rework")
	}
	t.Reason = "invalidated: " + d.Reason
	t.AcceptedCommit, t.IntegrationCommit = "", ""
	return nil
}

var blockable = []string{Ready, Assigned, Running, ReviewPending, Reviewing, ChangesRequested}

func block(t *Task, reason string, by UnblockBy) {
	r := &Resume{State: t.State, Epoch: t.Epoch, SpecVersion: t.SpecVersion, Reason: reason, UnblockBy: by}
	if cur := t.current(); cur != nil {
		r.Attempt = cur.No
	}
	if t.Review != nil {
		r.ReviewID = t.Review.ID
	}
	t.Resume = r
	t.State, t.Reason = Blocked, reason
}

func applyQuestion(s *State, ev *Event) error {
	var d struct {
		Blocking bool `json:"blocking"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	if ev.Body == "" {
		return errf(InvalidArgument, "question requires a body")
	}
	q := &Question{ID: ev.ID, Task: ev.Task, From: ev.From, Blocking: d.Blocking}
	if ev.Task != "" || d.Blocking {
		t, err := getTask(s, ev)
		if err != nil {
			return err
		}
		if d.Blocking {
			isParticipant := (t.current() != nil && t.current().Worker == ev.From) || (t.Review != nil && t.Review.Verifier == ev.From)
			if !isParticipant {
				return errf(Unauthorized, "%s cannot block task %s", ev.From, t.ID)
			}
			if err := requireState(t, ev, blockable...); err != nil {
				return err
			}
			block(t, "question", UnblockBy{QuestionID: ev.ID})
		}
	}
	s.Questions[ev.ID] = q
	return nil
}

// resumeTask checks the saved assignment epoch, brief version, and review
// before restoring a blocked task's state.
func resumeTask(t *Task, strict bool) error {
	r := t.Resume
	if r.Epoch != t.Epoch {
		if strict {
			return errf(StaleEpoch, "task %s changed hands while blocked", t.ID)
		}
		t.Reason = "epoch_changed"
		return nil
	}
	t.Resume = nil
	t.Reason = ""
	switch {
	case r.SpecVersion != t.SpecVersion:
		voidReview(t)
		t.State, t.Reason = ChangesRequested, "spec_changed"
	case r.State == Reviewing && (t.Review == nil || t.Review.ID != r.ReviewID):
		t.State = ReviewPending
	default:
		t.State = r.State
	}
	return nil
}

func applyAnswer(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator, ActorUser); err != nil {
		return err
	}
	var d struct {
		QuestionID int64 `json:"question_id"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	q, ok := s.Questions[d.QuestionID]
	if !ok {
		return errf(InvalidArgument, "unknown question %d", d.QuestionID)
	}
	if q.AnswerID != 0 {
		return errf(StateConflict, "question %d is already answered by event %d", q.ID, q.AnswerID)
	}
	q.AnswerID = ev.ID
	if q.Task == "" {
		return nil
	}
	t := s.Tasks[q.Task]
	if t.State == Blocked && t.Resume != nil && t.Resume.UnblockBy.QuestionID == q.ID {
		return resumeTask(t, false)
	}
	return nil
}

func applyBlock(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator, ActorCore, ActorMonitor); err != nil {
		return err
	}
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	var d struct {
		Reason string `json:"reason"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	if d.Reason == "" {
		return errf(InvalidArgument, "block requires a reason")
	}
	if err := requireState(t, ev, blockable...); err != nil {
		return err
	}
	block(t, d.Reason, UnblockBy{Coordinator: true})
	return nil
}

func applyResume(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator); err != nil {
		return err
	}
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	if err := decode(ev, &struct{}{}); err != nil {
		return err
	}
	if err := requireState(t, ev, Blocked); err != nil {
		return err
	}
	return resumeTask(t, true)
}

func applyHandoff(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator, ActorMonitor); err != nil {
		return err
	}
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	var d assignData
	if err := decode(ev, &d); err != nil {
		return err
	}
	if err := requireState(t, ev, Assigned, Running, ChangesRequested, Blocked); err != nil {
		return err
	}
	if ev.From == ActorMonitor && !slices.Contains(t.FallbackAgents, d.Agent) {
		return errf(Unauthorized, "agent %s is not an authorized fallback for %s", d.Agent, t.ID)
	}
	if t.HandoffCount >= t.Limits.MaxHandoffs {
		return errf(StateConflict, "task %s reached its handoff limit", t.ID)
	}
	if err := checkMemberLaunches(s, t.current().Worker, d.Worker); err != nil {
		return err
	}
	if err := newAttempt(t, ev, d); err != nil {
		return err
	}
	t.HandoffCount++
	return nil
}

func applyRestart(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCore, ActorMonitor); err != nil {
		return err
	}
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	if err := decode(ev, &struct {
		Reason     string      `json:"reason"`
		Checkpoint *Checkpoint `json:"checkpoint,omitempty"`
	}{}); err != nil {
		return err
	}
	if err := requireState(t, ev, Assigned, Running); err != nil {
		return err
	}
	if t.RestartCount >= t.Limits.MaxRestarts {
		return errf(StateConflict, "task %s reached its restart limit", t.ID)
	}
	if s.MemberLaunches[t.current().Worker] != nil {
		return errf(StateConflict, "task %s has an unresolved worker launch", t.ID)
	}
	t.MaxEpoch++
	t.Epoch = t.MaxEpoch
	t.EpochEventID = ev.ID
	t.current().Epoch = t.Epoch
	t.RestartCount++
	t.State = Assigned
	return nil
}

func applyReviewHandoff(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator, ActorMonitor); err != nil {
		return err
	}
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	if err := decode(ev, &struct {
		Reason string `json:"reason"`
	}{}); err != nil {
		return err
	}
	if err := requireState(t, ev, ReviewPending, Reviewing); err != nil {
		return err
	}
	if t.Review == nil || t.Review.State == ReviewDone {
		return errf(StateConflict, "task %s has no open review", t.ID)
	}
	t.Review = nil
	t.State = ReviewPending
	return nil
}

func applyCancel(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator, ActorUser); err != nil {
		return err
	}
	if ev.Task == "" {
		s.Phase = PhaseCancelled
		return nil
	}
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	if t.State == Integrated {
		return errf(StateConflict, "task %s is integrated; invalidate it first", t.ID)
	}
	t.State, t.Reason = Cancelled, ev.Body
	return nil
}

func applyFail(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCoordinator); err != nil {
		return err
	}
	if ev.Body == "" {
		return errf(InvalidArgument, "fail requires a reason in the body")
	}
	if ev.Task == "" {
		s.Phase = PhaseFailed
		return nil
	}
	t, err := getTask(s, ev)
	if err != nil {
		return err
	}
	t.State, t.Reason = Failed, ev.Body
	return nil
}

func applyNote(s *State, ev *Event) error {
	if len(ev.Data) != 0 {
		return errf(InvalidArgument, "notes carry no structured data; use the matching command")
	}
	if ev.Body == "" {
		return errf(InvalidArgument, "note requires a body")
	}
	if ev.Task != "" {
		if _, ok := s.Tasks[ev.Task]; !ok {
			return errf(InvalidArgument, "unknown task %s", ev.Task)
		}
	}
	return nil
}
