package board

import "encoding/json"

// SchemaVersion changes whenever State gains or changes a field, so an older
// state.json is rebuilt from the log instead of being read with zero values.
const SchemaVersion = 7

// Task states recorded by the board reducer.
const (
	Pending          = "pending"
	Ready            = "ready"
	Assigned         = "assigned"
	Running          = "running"
	ReviewPending    = "review_pending"
	Reviewing        = "reviewing"
	Verified         = "verified"
	Integrated       = "integrated"
	ChangesRequested = "changes_requested"
	Blocked          = "blocked"
	Failed           = "failed"
	Cancelled        = "cancelled"
)

// Swarm phases.
const (
	PhasePlanning         = "planning"
	PhaseActive           = "active"
	PhaseAwaitingApproval = "awaiting_approval"
	PhaseCompleted        = "completed"
	PhaseFailed           = "failed"
	PhaseCancelled        = "cancelled"
)

// Built-in actors. Every other identity is a member ID (worker or verifier).
const (
	ActorCoordinator = "coordinator"
	ActorCore        = "core"
	ActorMonitor     = "monitor"
	ActorUser        = "user"
)

type State struct {
	SchemaVersion            int                      `json:"schema_version"`
	LastEventID              int64                    `json:"last_event_id"`
	LastOffset               int64                    `json:"last_offset"`
	Phase                    string                   `json:"phase,omitempty"`
	Control                  Control                  `json:"control"`
	Swarm                    *Swarm                   `json:"swarm,omitempty"`
	Tasks                    map[string]*Task         `json:"tasks"`
	Questions                map[int64]*Question      `json:"questions"`
	Members                  map[string]*Member       `json:"members"`
	MemberLaunches           map[string]*MemberLaunch `json:"member_launches,omitempty"`
	CancelledLaunchWorktrees map[string]bool          `json:"cancelled_launch_worktrees,omitempty"`
	Deliveries               map[int64]*Delivery      `json:"deliveries"`
	Requests                 map[string]RequestRecord `json:"requests"`
}

// Control holds swarm-wide control bits that are deliberately not phases:
// stopping scheduling leaves every task and the phase where they were, so the
// swarm can be resumed or torn down without pretending work changed state.
type Control struct {
	Stopped bool `json:"scheduling_stopped"`
}

type Limits struct {
	MaxRework   int `json:"max_rework"`
	MaxHandoffs int `json:"max_handoffs"`
	MaxRestarts int `json:"max_restarts"`
}

type Swarm struct {
	ID           string `json:"swarm_id"`
	Repo         string `json:"repo"`
	Goal         string `json:"goal"`
	TargetBranch string `json:"target_branch"`
	BaseCommit   string `json:"base_commit"`
	Limits       Limits `json:"limits"`
	// TestCommand is the full integration test, run with sh -c in the
	// integration worktree.
	TestCommand string `json:"test_command"`
	// IntegrationHead is the tip of swarm/<id>/integration; it starts at
	// BaseCommit and moves with every integration.
	IntegrationHead string    `json:"integration_head"`
	Gate            *Gate     `json:"gate,omitempty"`
	Approval        *Approval `json:"approval,omitempty"`
}

// Spec is the five-part task brief (§5.1).
type Spec struct {
	Scope          string    `json:"scope"`
	Forbidden      string    `json:"forbidden"`
	DependsOn      *[]string `json:"depends_on"`
	DoneDefinition string    `json:"done_definition"`
	Delivery       string    `json:"delivery"`
	// Paths, when set, are the globs a task's commits may touch; evidence
	// changing any other path is rejected. "dir/**" matches a whole tree.
	Paths []string `json:"paths,omitempty"`
}

// Deps returns the dependency list, empty when none.
func (s Spec) Deps() []string { return s.deps() }

func (s Spec) deps() []string {
	if s.DependsOn == nil {
		return nil
	}
	return *s.DependsOn
}

type Task struct {
	ID                string     `json:"id"`
	SpecVersion       int        `json:"spec_version"`
	Spec              Spec       `json:"spec"`
	State             string     `json:"state"`
	Reason            string     `json:"reason,omitempty"`
	Limits            Limits     `json:"limits"`
	ReworkCount       int        `json:"rework_count"`
	HandoffCount      int        `json:"handoff_count"`
	RestartCount      int        `json:"restart_count"`
	Epoch             int        `json:"assignment_epoch"`
	MaxEpoch          int        `json:"max_epoch"`
	EpochEventID      int64      `json:"epoch_event_id"`
	Attempts          []*Attempt `json:"attempts,omitempty"`
	AutoRework        bool       `json:"auto_rework"`
	FallbackAgents    []string   `json:"fallback_agents,omitempty"`
	Evidence          *Evidence  `json:"evidence,omitempty"`
	Review            *Review    `json:"review,omitempty"`
	AcceptedCommit    string     `json:"accepted_commit,omitempty"`
	IntegrationCommit string     `json:"integration_commit,omitempty"`
	Integrations      int        `json:"integrations"`
	RequiredBase      string     `json:"required_base,omitempty"`
	BaseStale         bool       `json:"base_stale"`
	Resume            *Resume    `json:"resume_state,omitempty"`
}

func (t *Task) current() *Attempt {
	if len(t.Attempts) == 0 {
		return nil
	}
	return t.Attempts[len(t.Attempts)-1]
}

func (t *Task) hadWorker(member string) bool {
	for _, a := range t.Attempts {
		if a.Worker == member {
			return true
		}
	}
	return false
}

type Attempt struct {
	No         int    `json:"attempt"`
	Epoch      int    `json:"assignment_epoch"`
	Worker     string `json:"worker"`
	Agent      string `json:"agent"`
	BaseCommit string `json:"base_commit"`
	HeadCommit string `json:"head_commit,omitempty"`
}

type Evidence struct {
	ID           int64    `json:"evidence_id"`
	Attempt      int      `json:"attempt"`
	Epoch        int      `json:"assignment_epoch"`
	SpecVersion  int      `json:"spec_version"`
	BaseCommit   string   `json:"base_commit"`
	HeadCommit   string   `json:"head_commit"`
	ChangedFiles []string `json:"changed_files,omitempty"`
}

const (
	ReviewAssigned  = "assigned"
	ReviewReviewing = "reviewing"
	ReviewDone      = "done"
)

type Review struct {
	ID         int64  `json:"review_id"`
	EvidenceID int64  `json:"evidence_id"`
	Verifier   string `json:"verifier"`
	State      string `json:"state"`
}

type UnblockBy struct {
	QuestionID  int64 `json:"question_id,omitempty"`
	Coordinator bool  `json:"coordinator,omitempty"`
}

type Resume struct {
	State       string    `json:"state"`
	Attempt     int       `json:"attempt"`
	Epoch       int       `json:"assignment_epoch"`
	SpecVersion int       `json:"spec_version"`
	ReviewID    int64     `json:"review_id,omitempty"`
	Reason      string    `json:"reason"`
	UnblockBy   UnblockBy `json:"unblock_by"`
}

type Question struct {
	ID       int64  `json:"id"`
	Task     string `json:"task,omitempty"`
	From     string `json:"from"`
	Blocking bool   `json:"blocking"`
	AnswerID int64  `json:"answer_id,omitempty"`
}

type RequestRecord struct {
	EventID int64  `json:"event_id"`
	Hash    string `json:"hash"`
}

func NewState() *State {
	return &State{
		SchemaVersion: SchemaVersion,
		Tasks:         map[string]*Task{},
		Questions:     map[int64]*Question{},
		Members:       map[string]*Member{},
		Deliveries:    map[int64]*Delivery{},
		Requests:      map[string]RequestRecord{},
	}
}

func (s *State) Clone() *State {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	c := NewState()
	if err := json.Unmarshal(raw, c); err != nil {
		panic(err)
	}
	return c
}
