package board

import (
	"slices"
	"sort"
	"strings"
)

const (
	RoleWorker      = "worker"
	RoleVerifier    = "verifier"
	RoleCoordinator = "coordinator"
)

// Runtime states observed by the Monitor (§6.1).
var runtimeStates = []string{"starting", "idle", "busy", "waiting_permission", "rate_limited", "exited", "unknown"}

// Member is one registered agent process. Generation increases every time
// the member is registered again, e.g. after a restart.
type Member struct {
	ID              string `json:"member_id"`
	Role            string `json:"role"`
	Agent           string `json:"agent"`
	BlockID         string `json:"block_id"`
	SessionID       string `json:"session_id,omitempty"`
	PID             int    `json:"pid"`
	Worktree        string `json:"worktree,omitempty"`
	Generation      int    `json:"generation"`
	RegisterEventID int64  `json:"register_event_id,omitempty"`
	RuntimeState    string `json:"runtime_state"`
	ObservedAt      string `json:"last_observed_at,omitempty"`
	// RuntimeReason and RuntimeQuotaGroup explain a rate_limited observation:
	// the adapter pattern that matched and the agent's shared quota group.
	RuntimeReason     string `json:"runtime_reason,omitempty"`
	RuntimeQuotaGroup string `json:"runtime_quota_group,omitempty"`
	Paused            bool   `json:"manual_pause"`
	Stopped           bool   `json:"stopped"`
}

// Delivery states (§7.3).
const (
	DeliveryPending   = "pending"
	DeliveryIntent    = "dispatch_intent"
	DeliverySent      = "sent"
	DeliveryAcked     = "acked"
	DeliveryUncertain = "uncertain"
	DeliveryExpired   = "expired"
	DeliveryCancelled = "cancelled"
)

// MaxDeliveryRetries bounds both automatic retries of failed submits and
// manual retries of uncertain ones, so a member is never woken without limit.
const MaxDeliveryRetries = 3

type Delivery struct {
	ID         int64   `json:"delivery_id"`
	Member     string  `json:"member_id"`
	Generation int     `json:"generation"`
	Sources    []int64 `json:"source_event_ids"`
	State      string  `json:"state"`
	Retries    int     `json:"retry_count"`
	Failures   int     `json:"failure_count"`
	SentAt     string  `json:"sent_at,omitempty"`
	AckAt      string  `json:"ack_at,omitempty"`
	TimedOut   bool    `json:"timed_out"`
	Reason     string  `json:"reason,omitempty"`
}

// MemberDeliveries returns the deliveries of member for its current
// generation, oldest first.
func (s *State) MemberDeliveries(member string) []*Delivery {
	m := s.Members[member]
	var out []*Delivery
	for _, d := range s.Deliveries {
		if d.Member == member && m != nil && d.Generation == m.Generation {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Covers reports whether source has already been queued for member.
func (s *State) Covers(member string, source int64) bool {
	for _, d := range s.Deliveries {
		if d.Member == member && slices.Contains(d.Sources, source) {
			return true
		}
	}
	return false
}

type memberRef struct {
	Member string `json:"member"`
}

func getMember(s *State, id string) (*Member, error) {
	m, ok := s.Members[id]
	if !ok {
		return nil, errf(InvalidArgument, "unknown member %s", id)
	}
	return m, nil
}

func applyMemberRegister(s *State, ev *Event) error {
	// The coordinator registers the members it starts (swarm member start).
	if err := requireActor(ev, ActorCore, ActorCoordinator); err != nil {
		return err
	}
	var d struct {
		memberRef
		Role      string `json:"role"`
		Agent     string `json:"agent"`
		BlockID   string `json:"block_id"`
		SessionID string `json:"session_id"`
		PID       int    `json:"pid"`
		Worktree  string `json:"worktree"`
		Reason    string `json:"reason"`
		LaunchID  int64  `json:"launch_id"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	if d.Role != RoleWorker && d.Role != RoleVerifier && d.Role != RoleCoordinator {
		return errf(InvalidArgument, "role must be worker, verifier or coordinator")
	}
	// The coordinator acts under the reserved identity "coordinator", so its
	// terminal registers under that name; workers and verifiers may not.
	validID := isMember(d.Member)
	if d.Role == RoleCoordinator {
		validID = d.Member == ActorCoordinator
	}
	if !validID || d.Agent == "" || d.BlockID == "" || d.PID <= 0 {
		return errf(InvalidArgument, "member_register requires a valid member id, agent, block_id and pid")
	}
	if strings.HasPrefix(d.BlockID, "-") || strings.HasPrefix(d.SessionID, "-") {
		return errf(InvalidArgument, "block_id and session_id must not start with '-'")
	}
	m, ok := s.Members[d.Member]
	if launch := s.MemberLaunches[d.Member]; launch != nil {
		if d.LaunchID != launch.ID || ev.From != launch.From || ev.RequestID != launch.RegisterRequest ||
			d.Role != launch.Role || d.Agent != launch.Agent || d.Worktree != launch.Worktree {
			return errf(StateConflict, "member %s has an unresolved launch", d.Member)
		}
		if err := launch.Check(s); err != nil {
			return err
		}
		for id, existing := range s.Members {
			if id != d.Member && existing.BlockID == d.BlockID {
				return errf(StateConflict, "block %s already belongs to member %s", d.BlockID, id)
			}
		}
		s.resolveMemberLaunch(d.Member)
	} else if d.LaunchID != 0 {
		return errf(StateConflict, "launch %d is no longer pending", d.LaunchID)
	}
	if ok && m.Role != d.Role {
		return errf(StateConflict, "member %s is already a %s", d.Member, m.Role)
	}
	if !ok {
		m = &Member{ID: d.Member, Role: d.Role}
		s.Members[d.Member] = m
	}
	old := m.Generation
	m.Generation++
	m.RegisterEventID = ev.ID
	m.Agent, m.BlockID, m.SessionID, m.PID, m.Worktree = d.Agent, d.BlockID, d.SessionID, d.PID, d.Worktree
	m.RuntimeState, m.ObservedAt, m.Stopped = "starting", ev.TS, false
	m.RuntimeReason, m.RuntimeQuotaGroup = "", ""
	// The new process must still get every message the old one did not
	// acknowledge. Deliveries the old process may have seen are closed and
	// their messages join the unsent delivery of the new generation (created
	// under this event's ID when there is none), so the new process is woken
	// once for all of them. IDs are sorted to keep replay deterministic.
	var ids []int64
	for id, del := range s.Deliveries {
		if del.Member == m.ID && del.Generation == old {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	var carried []int64
	var pending *Delivery
	for _, id := range ids {
		del := s.Deliveries[id]
		switch del.State {
		case DeliveryPending:
			del.Generation = m.Generation
			if pending == nil && del.Failures < MaxDeliveryRetries {
				pending = del
			}
		case DeliveryIntent, DeliverySent, DeliveryUncertain:
			del.State, del.Reason = DeliveryCancelled, "member re-registered"
			carried = append(carried, del.Sources...)
		}
	}
	if len(carried) > 0 {
		if pending == nil {
			pending = &Delivery{ID: ev.ID, Member: m.ID, Generation: m.Generation, State: DeliveryPending}
			s.Deliveries[ev.ID] = pending
		}
		pending.Sources = append(pending.Sources, carried...)
		slices.Sort(pending.Sources)
	}
	return nil
}

func applyMemberStop(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCore, ActorMonitor, ActorCoordinator); err != nil {
		return err
	}
	var d struct {
		memberRef
		Reason string `json:"reason"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	if err := checkMemberLaunches(s, d.Member); err != nil {
		return err
	}
	m, err := getMember(s, d.Member)
	if err != nil {
		return err
	}
	if m.Stopped {
		return errf(StateConflict, "member %s is already stopped", m.ID)
	}
	m.Stopped = true
	m.RuntimeState = "exited"
	m.RuntimeReason, m.RuntimeQuotaGroup = "", ""
	return nil
}

func setPause(s *State, ev *Event, paused bool) error {
	if err := requireActor(ev, ActorUser, ActorCoordinator); err != nil {
		return err
	}
	var d memberRef
	if err := decode(ev, &d); err != nil {
		return err
	}
	m, err := getMember(s, d.Member)
	if err != nil {
		return err
	}
	if m.Paused == paused {
		return errf(StateConflict, "member %s manual_pause is already %v", m.ID, paused)
	}
	m.Paused = paused
	return nil
}

func applyMemberPause(s *State, ev *Event) error  { return setPause(s, ev, true) }
func applyMemberResume(s *State, ev *Event) error { return setPause(s, ev, false) }

type generationRef struct {
	memberRef
	Generation int `json:"generation"`
}

func currentMember(s *State, d generationRef) (*Member, error) {
	m, err := getMember(s, d.Member)
	if err != nil {
		return nil, err
	}
	if d.Generation != m.Generation {
		return nil, errf(StaleEpoch, "member %s is at generation %d", m.ID, m.Generation)
	}
	return m, nil
}

func applyRuntimeState(s *State, ev *Event) error {
	if err := requireActor(ev, ActorMonitor); err != nil {
		return err
	}
	var d struct {
		generationRef
		State      string `json:"state"`
		Reason     string `json:"reason,omitempty"`
		QuotaGroup string `json:"quota_group,omitempty"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	m, err := currentMember(s, d.generationRef)
	if err != nil {
		return err
	}
	if !slices.Contains(runtimeStates, d.State) {
		return errf(InvalidArgument, "unknown runtime state %q", d.State)
	}
	m.RuntimeState, m.ObservedAt = d.State, ev.TS
	m.RuntimeReason, m.RuntimeQuotaGroup = d.Reason, d.QuotaGroup
	return nil
}

func applyDeliveryCreate(s *State, ev *Event) error {
	if err := requireActor(ev, ActorCore, ActorMonitor); err != nil {
		return err
	}
	var d struct {
		memberRef
		Sources []int64 `json:"source_event_ids"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	m, err := getMember(s, d.Member)
	if err != nil {
		return err
	}
	if len(d.Sources) == 0 {
		return errf(InvalidArgument, "delivery_create requires source_event_ids")
	}
	for _, src := range d.Sources {
		if src <= 0 || src >= ev.ID {
			return errf(InvalidArgument, "source event %d does not exist", src)
		}
		if s.Covers(m.ID, src) {
			return errf(StateConflict, "event %d is already queued for %s", src, m.ID)
		}
	}
	// Messages merge into an unsent delivery; once one is sent, new ones queue.
	// A delivery that used up its submits is about to expire and must not
	// take new messages down with it.
	for _, del := range s.MemberDeliveries(m.ID) {
		if del.State == DeliveryPending && del.Failures < MaxDeliveryRetries {
			del.Sources = append(del.Sources, d.Sources...)
			return nil
		}
	}
	s.Deliveries[ev.ID] = &Delivery{ID: ev.ID, Member: m.ID, Generation: m.Generation, Sources: d.Sources, State: DeliveryPending}
	return nil
}

type deliveryRef struct {
	DeliveryID int64 `json:"delivery_id"`
}

func getDelivery(s *State, id int64) (*Delivery, *Member, error) {
	del, ok := s.Deliveries[id]
	if !ok {
		return nil, nil, errf(InvalidArgument, "unknown delivery %d", id)
	}
	return del, s.Members[del.Member], nil
}

func applyDeliveryDispatch(s *State, ev *Event) error {
	if err := requireActor(ev, ActorMonitor); err != nil {
		return err
	}
	var d struct {
		deliveryRef
		Generation int `json:"generation"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	del, m, err := getDelivery(s, d.DeliveryID)
	if err != nil {
		return err
	}
	if d.Generation != m.Generation || del.Generation != m.Generation {
		return errf(StaleEpoch, "delivery %d is not for the current generation of %s", del.ID, m.ID)
	}
	if m.Paused || m.Stopped || s.MemberLaunches[m.ID] != nil {
		return errf(StateConflict, "member %s is paused, stopped or has an unresolved launch", m.ID)
	}
	for _, other := range s.MemberDeliveries(m.ID) {
		if other.ID == del.ID {
			continue
		}
		switch other.State {
		case DeliveryIntent, DeliverySent, DeliveryUncertain:
			return errf(StateConflict, "member %s already has unacknowledged delivery %d", m.ID, other.ID)
		}
	}
	if del.State != DeliveryPending {
		return errf(StateConflict, "delivery %d is %s", del.ID, del.State)
	}
	if del.Failures >= MaxDeliveryRetries {
		return errf(StateConflict, "delivery %d failed %d times", del.ID, del.Failures)
	}
	del.State = DeliveryIntent
	return nil
}

// applyDeliveryRetry re-queues an uncertain delivery, or a sent one that
// timed out without an ACK (the agent's turn may have been interrupted). The
// pointer may still sit in the terminal's input box, which no runtime state
// reveals, so only a person who looked at the terminal may send it again.
func applyDeliveryRetry(s *State, ev *Event) error {
	if err := requireActor(ev, ActorUser, ActorCoordinator); err != nil {
		return err
	}
	var d deliveryRef
	if err := decode(ev, &d); err != nil {
		return err
	}
	del, _, err := getDelivery(s, d.DeliveryID)
	if err != nil {
		return err
	}
	if del.State != DeliveryUncertain && !(del.State == DeliverySent && del.TimedOut) {
		return errf(StateConflict, "delivery %d is %s", del.ID, del.State)
	}
	if del.Retries >= MaxDeliveryRetries {
		return errf(StateConflict, "delivery %d was retried %d times", del.ID, del.Retries)
	}
	del.Retries++
	del.State, del.TimedOut = DeliveryPending, false
	return nil
}

func applyDeliverySend(s *State, ev *Event) error {
	if err := requireActor(ev, ActorMonitor); err != nil {
		return err
	}
	var d struct {
		deliveryRef
		Result string `json:"result"`
		Reason string `json:"reason"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	del, _, err := getDelivery(s, d.DeliveryID)
	if err != nil {
		return err
	}
	if d.Result != DeliverySent && d.Result != "failed" && d.Result != DeliveryUncertain {
		return errf(InvalidArgument, "result must be sent, failed or uncertain")
	}
	if del.State == DeliveryAcked && d.Result != "failed" {
		// The agent acknowledged before the Monitor recorded the submit.
		if d.Result == DeliverySent && del.SentAt == "" {
			del.SentAt = ev.TS
		}
		return nil
	}
	if del.State != DeliveryIntent {
		return errf(StateConflict, "delivery %d is %s", del.ID, del.State)
	}
	del.Reason = d.Reason
	switch d.Result {
	case DeliverySent:
		del.State, del.SentAt = DeliverySent, ev.TS
	case "failed":
		del.State = DeliveryPending
		del.Failures++
	case DeliveryUncertain:
		del.State = DeliveryUncertain
	}
	return nil
}

func applyAck(s *State, ev *Event) error {
	var d deliveryRef
	if err := decode(ev, &d); err != nil {
		return err
	}
	del, m, err := getDelivery(s, d.DeliveryID)
	if err != nil {
		return err
	}
	if ev.From != del.Member {
		return errf(Unauthorized, "delivery %d is addressed to %s", del.ID, del.Member)
	}
	if del.Generation != m.Generation {
		return errf(StaleEpoch, "delivery %d belongs to an earlier generation of %s", del.ID, m.ID)
	}
	switch del.State {
	case DeliveryIntent, DeliverySent, DeliveryUncertain:
		del.State, del.AckAt = DeliveryAcked, ev.TS
		return nil
	}
	return errf(StateConflict, "delivery %d is %s", del.ID, del.State)
}

func applyDeliveryTimeout(s *State, ev *Event) error {
	if err := requireActor(ev, ActorMonitor); err != nil {
		return err
	}
	var d deliveryRef
	if err := decode(ev, &d); err != nil {
		return err
	}
	del, _, err := getDelivery(s, d.DeliveryID)
	if err != nil {
		return err
	}
	if del.State != DeliverySent || del.TimedOut {
		return errf(StateConflict, "delivery %d cannot time out while %s", del.ID, del.State)
	}
	del.TimedOut = true
	return nil
}

func applyDeliveryExpire(s *State, ev *Event) error {
	if err := requireActor(ev, ActorMonitor, ActorCoordinator); err != nil {
		return err
	}
	var d struct {
		deliveryRef
		Reason string `json:"reason"`
	}
	if err := decode(ev, &d); err != nil {
		return err
	}
	del, _, err := getDelivery(s, d.DeliveryID)
	if err != nil {
		return err
	}
	if d.Reason == "" {
		return errf(InvalidArgument, "delivery_expire requires a reason")
	}
	switch del.State {
	case DeliveryPending, DeliveryUncertain, DeliverySent:
		del.State, del.Reason = DeliveryExpired, d.Reason
		return nil
	}
	return errf(StateConflict, "delivery %d is %s", del.ID, del.State)
}
