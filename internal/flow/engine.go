package flow

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

type Store interface {
	Load(ctx context.Context) ([]Event, error)
	Append(ctx context.Context, events []Event) ([]Event, error)
}

type ErrorCode string

const (
	CodeUnauthenticated ErrorCode = "unauthenticated"
	CodeForbidden       ErrorCode = "forbidden"
	CodeInvalid         ErrorCode = "invalid"
	CodeNotFound        ErrorCode = "not_found"
	CodeConflict        ErrorCode = "conflict"
	CodeNoCapacity      ErrorCode = "no_capacity"
	CodeNoWork          ErrorCode = "no_work"
)

type Error struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

func fail(code ErrorCode, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func errUnknown(kind, id string) error {
	return fail(CodeNotFound, "unknown %s %q", kind, id)
}

func CodeOf(err error) ErrorCode {
	var fe *Error
	if errors.As(err, &fe) {
		return fe.Code
	}
	return ""
}

type Result struct {
	HousekeepingError error             `json:"-"`
	Dispatcher        *DispatcherChange `json:"dispatcher,omitempty"`
	Skill             *SkillBinding     `json:"skill,omitempty"`
	DroppedItems      []string          `json:"dropped_items,omitempty"`
	CriteriaRevision  *int64            `json:"criteria_revision,omitempty"`
	ProposalID        string            `json:"proposal_id,omitempty"`
	Events            []Event           `json:"events"`
	Duplicate         bool              `json:"duplicate,omitempty"`
	Notes             []string          `json:"notes,omitempty"`
	RunToken          string            `json:"run_token,omitempty"`
}

var errWorkstreamReplay = fail(CodeForbidden, "request ID belongs to workstream management")

func checkConditionReplay[Payload any](res Result, err error, actor, requestID string, eventTypes []string, match func(Payload) bool) (Result, error) {
	if errors.Is(err, errWorkstreamReplay) {
		return Result{}, fail(CodeConflict, "request ID %s was used for a different command", requestID)
	}
	if err != nil || !res.Duplicate {
		return res, err
	}
	if matchesCommandEvent(res.Events, actor, eventTypes, match) {
		return res, nil
	}
	return Result{}, fail(CodeConflict, "request ID %s was used for a different command", requestID)
}

func matchesCommandEvent[Payload any](events []Event, actor string, eventTypes []string, match func(Payload) bool) bool {
	for _, event := range events {
		var payload Payload
		if event.Actor == actor && slices.Contains(eventTypes, event.Type) && json.Unmarshal(event.Data, &payload) == nil && match(payload) {
			return true
		}
	}
	return false
}

func proposalPrecondition(it *Item, revision *int64) (int64, error) {
	if revision == nil {
		return 0, nil
	}
	if *revision <= 0 || it.ProposalRevision != *revision {
		return 0, fail(CodeConflict, "the plan for %s changed: revision %d, you confirmed %d", it.ID, it.ProposalRevision, *revision)
	}
	return *revision, nil
}

type Engine struct {
	mu          sync.Mutex
	cfg         Config
	store       Store
	clock       func() time.Time
	state       *State
	events      []Event
	transitions []Transition
	byID        map[string]int
	changed     chan struct{}

	uncertainSlackReceipt   *Event
	uncertainSlackApprovals map[string]bool
}

func NewEngine(ctx context.Context, cfg Config, store Store, clock func() time.Time) (*Engine, error) {
	if cfg.WorkstreamCreation != "" && cfg.WorkstreamCreation != "anyone" && cfg.WorkstreamCreation != "operators" {
		return nil, fail(CodeInvalid, "workstream_creation must be anyone or operators")
	}
	defaults, err := cfg.WorkstreamDefaults.checked()
	if err != nil {
		return nil, err
	}
	if clock == nil {
		clock = time.Now
	}
	cfg.WorkstreamDefaults = defaults
	e := &Engine{cfg: cfg, store: store, clock: clock, state: NewState(), byID: map[string]int{}, changed: make(chan struct{})}
	*e.state.defaults = settingDefaults{WorkstreamDefaults: defaults, builtInLimits: cfg.Limits.Stages()}
	events, err := store.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("load events: %w", err)
	}
	for _, ev := range events {
		transitions, err := e.state.ApplyTransitions(ev)
		if err != nil {
			return nil, err
		}
		e.transitions = append(e.transitions, transitions...)
		e.record(ev)
	}
	return e, nil
}

func (e *Engine) Config() Config { return e.cfg }

func (e *Engine) Now() time.Time { return e.clock() }

func (e *Engine) LastSeq() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.events) == 0 {
		return 0
	}
	return e.events[len(e.events)-1].Seq
}

func (e *Engine) record(ev Event) {
	e.byID[ev.ID] = len(e.events)
	e.events = append(e.events, ev)
}

func (e *Engine) View(fn func(s *State)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	fn(e.state)
}

func (e *Engine) ViewSeq(fn func(seq int64, lastEventID string, s *State)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.events) == 0 {
		fn(0, "", e.state)
		return
	}
	tip := e.events[len(e.events)-1]
	fn(tip.Seq, tip.ID, e.state)
}

func (e *Engine) Changed() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.changed
}

func (e *Engine) EventsAfter(seq int64, limit int) []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Event
	for _, ev := range e.events {
		if ev.Seq > seq {
			out = append(out, ev)
			if limit > 0 && len(out) == limit {
				break
			}
		}
	}
	return out
}

func (e *Engine) Tick(ctx context.Context) (Result, error) {
	return e.TickRequest(ctx, "")
}

func (e *Engine) TickRequest(ctx context.Context, requestID string) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	if i, ok := e.requestStart(requestID); ok {
		for j := i; j < len(e.events) && e.events[j].ID == eventID(requestID, j-i); j++ {
			if e.events[j].Type == EvRepoRenamed {
				return Result{}, fail(CodeConflict, "request ID belongs to repository rename")
			}
			if e.events[j].Type == EvPersonSettingSet {
				return Result{}, fail(CodeConflict, "request ID belongs to a personal settings operation")
			}
			if ruleCommandEvent(e.events[j]) {
				return Result{}, errRuleReplay
			}
			if managementWorkstream(e.events[j]) != "" {
				return Result{}, fail(CodeForbidden, "request ID belongs to workstream management")
			}
		}
		requestID = ""
	}
	now := e.clock()
	result, err := e.tickLocked(ctx, now, requestID)
	if err == nil {
		if gcErr := e.collectSkillsLocked(ctx, now); gcErr != nil {
			result.HousekeepingError = gcErr
			result.Notes = append(result.Notes, "skill blob collection failed; will retry on the next explicit tick")
		}
	}
	return result, err
}

func (e *Engine) tickLocked(ctx context.Context, now time.Time, requestID string) (Result, error) {
	d := e.newDecider(now, "metronome", requestID)
	if requestID != "" {
		d.emit(EvTickRequestBound, struct{}{})
		d.requestID = ""
	}
	d.holdRelease = ctx.Value(instanceConfigKey{}) == true
	d.tick()
	result, err := e.commit(ctx, d)
	if err != nil {
		return result, err
	}
	if requestID != "" {
		result.Events = result.Events[1:]
	}
	started, err := e.autoStartPlansLocked(ctx, now)
	result.Events = append(result.Events, started.Events...)
	result.Notes = append(result.Notes, started.Notes...)
	if err != nil {
		result.Notes = append(result.Notes, fmt.Sprintf("automatic plan start will retry on the next tick: %v", err))
	}
	return result, nil
}

func (e *Engine) execute(ctx context.Context, actor, requestID string, fn func(d *decider) error) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.executeLocked(ctx, actor, requestID, fn)
}

func (e *Engine) executeLocked(ctx context.Context, actor, requestID string, fn func(d *decider) error) (Result, error) {
	return e.executeScoped(ctx, actor, requestID, "", false, proposalOp{}, nil, fn)
}

type commandCheck struct {
	precheck   func(*State, string) error
	matchRetry func([]Event, string) bool
}

func (e *Engine) executeChecked(ctx context.Context, actor, requestID string, check commandCheck, fn func(d *decider) error) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.executeScoped(ctx, actor, requestID, "", false, proposalOp{}, &check, fn)
}

func (e *Engine) executeScoped(ctx context.Context, actor, requestID, managementWS string, creating bool, proposal proposalOp, check *commandCheck, fn func(d *decider) error) (Result, error) {
	if err := e.checkPermission(ctx, actor); err != nil {
		return Result{}, err
	}
	if check != nil && e.cfg.SignIn {
		if err := check.precheck(e.state, actor); CodeOf(err) == CodeForbidden {
			return Result{}, err
		}
	}
	if err := e.checkHandoffReplayPermission(ctx, actor, requestID); err != nil {
		return Result{}, err
	}
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	now := e.clock()
	grant, scoped := ctx.Value(runGrantKey{}).(RunGrant)
	var lifetimeErr error
	if scoped {
		run := e.state.Runs[grant.RunID]
		if !matchesRunToken(run, grant.hash) {
			return Result{}, fail(CodeUnauthenticated, "invalid run token")
		}
		lifetimeErr = runTokenLifetimeError(run, now)
		actor = grant.Actor
	}
	if i, ok := e.requestStart(requestID); ok {
		renameOp := ctx.Value(repoRenameOpKey{}) == true
		priorRename := false
		for j := i; j < len(e.events) && e.events[j].ID == eventID(requestID, j-i); j++ {
			if e.events[j].Type == EvRepoRenamed {
				priorRename = true
			}
		}
		if renameOp != priorRename {
			if lifetimeErr != nil {
				return Result{}, lifetimeErr
			}
			return Result{}, fail(CodeConflict, "request ID belongs to a different operation")
		}
		for j := i; j < len(e.events) && e.events[j].ID == eventID(requestID, j-i); j++ {
			if e.events[j].Type == EvPersonSettingSet {
				if lifetimeErr != nil {
					return Result{}, lifetimeErr
				}
				return Result{}, fail(CodeConflict, "request ID belongs to a personal settings operation")
			}
			if ruleCommandEvent(e.events[j]) {
				if lifetimeErr != nil {
					return Result{}, lifetimeErr
				}
				return Result{}, errRuleReplay
			}
			if e.events[j].Type == EvTickRequestBound {
				if lifetimeErr != nil {
					return Result{}, lifetimeErr
				}
				return Result{}, fail(CodeForbidden, "request ID belongs to tick")
			}
		}
		if auth := AuthFrom(ctx); auth != nil && auth.Request != "" && !e.sessionReplay(i, requestID, actor, *auth) {
			return Result{}, fail(CodeConflict, "request ID %s was used for a different command or sign-in", requestID)
		}
		if scoped && !grant.ownsEvent(e.events[i]) {
			if lifetimeErr != nil {
				return Result{}, lifetimeErr
			}
			return Result{}, fail(CodeConflict, "request ID was already used outside this run credential")
		}
		proposalID, err := e.proposalReplay(ctx, actor, requestID, i, proposal)
		if err != nil {
			return Result{}, err
		}
		op, _ := ctx.Value(handoffOpKey{}).(string)
		priorOp := handoffOp(e.events[i])
		if op != priorOp || (op != "" && e.events[i].Actor != actor) {
			return Result{}, fail(CodeConflict, "request ID was already used by a different operation or handoff actor")
		}
		var prior []Event
		for j := i; j < len(e.events) && e.events[j].ID == eventID(requestID, j-i); j++ {
			ev := e.events[j]
			if (ev.Type == EvWorkstreamArchived || ev.Type == EvWorkstreamUnarchived) && ctx.Value(archiveOperationKey{}) != ev.Type {
				return Result{}, errWorkstreamReplay
			}
			if ws := managementWorkstream(ev); ws != "" &&
				(ws != managementWS || creating != (e.events[i].Type == EvWorkstreamCreated)) {
				return Result{}, errWorkstreamReplay
			}
			prior = append(prior, ev)
		}
		if !matchCollaboratorReplay(ctx, actor, e.events[i]) {
			return Result{}, fail(CodeConflict, "request ID was already used by a different operation or actor")
		}
		if !matchMemberReplay(ctx, actor, e.events[i]) {
			if ctx.Value(memberReplayKey{}) == nil {
				return Result{}, errWorkstreamReplay
			}
			return Result{}, fail(CodeConflict, "request ID was already used by a different operation or actor")
		}
		if check, ok := ctx.Value(handoffReplayKey{}).(handoffReplayCheck); ok && !check(prior) {
			return Result{}, fail(CodeConflict, "request ID was already used with different handoff arguments or candidates")
		}
		if check != nil && !check.matchRetry(prior, actor) {
			if err := check.precheck(e.state, actor); CodeOf(err) == CodeForbidden {
				return Result{}, err
			}
			return Result{}, fail(CodeConflict, "request ID %s was used for a different command", requestID)
		}
		return Result{Events: prior, Duplicate: true, ProposalID: proposalID, Dispatcher: dispatcherChangeFrom(prior)}, nil
	}
	if lifetimeErr != nil {
		return Result{}, lifetimeErr
	}
	if check != nil {
		if err := check.precheck(e.state, actor); err != nil {
			return Result{}, err
		}
	}
	if managementWS != "" {
		d := e.newDecider(now, actor, requestID)
		d.holdRelease = ctx.Value(instanceConfigKey{}) == true
		if err := fn(d); err != nil {
			return Result{}, err
		}
		return e.commitThenAutoStart(ctx, d)
	}
	tickCtx := ctx
	if AuthFrom(ctx) != nil {
		tickCtx = context.WithValue(ctx, authContextKey{}, (*EventAuth)(nil))
	}
	if _, err := e.tickLocked(tickCtx, now, ""); err != nil {
		return Result{}, err
	}
	d := e.newDecider(now, actor, requestID)
	d.runGrant = grant
	d.holdRelease = ctx.Value(instanceConfigKey{}) == true
	if err := fn(d); err != nil {
		return Result{}, err
	}
	return e.commitThenAutoStart(ctx, d)
}

func (e *Engine) Seen(requestID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, seen := e.requestStart(requestID)
	return seen
}

func (e *Engine) requestStart(requestID string) (int, bool) {
	if requestID == "" {
		return 0, false
	}
	i, ok := e.byID[eventID(requestID, 0)]
	return i, ok
}

type authContextKey struct{}

func (e *Engine) sessionReplay(start int, requestID, actor string, auth EventAuth) bool {
	matched := false
	for i := start; i < len(e.events) && e.events[i].ID == eventID(requestID, i-start); i++ {
		event := e.events[i]
		if event.Auth != nil {
			if *event.Auth != auth || event.Actor != actor {
				return false
			}
			matched = true
		}
	}
	return matched
}

func WithAuth(ctx context.Context, issuer, subject string) context.Context {
	return context.WithValue(ctx, authContextKey{}, &EventAuth{Issuer: issuer, Subject: subject})
}

func WithSessionAuth(ctx context.Context, issuer, subject, request string) context.Context {
	return context.WithValue(ctx, authContextKey{}, &EventAuth{Issuer: issuer, Subject: subject, Request: request})
}

func AuthFrom(ctx context.Context) *EventAuth {
	auth, _ := ctx.Value(authContextKey{}).(*EventAuth)
	return auth
}

func VerifiedAuth(ctx context.Context) *EventAuth {
	auth := AuthFrom(ctx)
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped || auth == nil || auth.RunToken != "" || auth.Issuer == "" || auth.Subject == "" {
		return nil
	}
	return auth
}

func (e *Engine) commit(ctx context.Context, d *decider) (Result, error) {
	if e.uncertainSlackReceipt != nil {
		return Result{}, fail(CodeConflict, "unresolved Slack receipt before commit")
	}
	d.protectPendingClosures()
	if len(d.events) == 0 {
		if !d.promotingDispatcher {
			if err := e.promoteDispatchers(ctx); err != nil {
				return Result{}, err
			}
		}
		return Result{Events: []Event{}, Notes: d.notes, CriteriaRevision: d.criteriaRevision, Dispatcher: d.dispatcherChange}, nil
	}
	if auth := AuthFrom(ctx); auth != nil {
		for i := range d.events {
			if !d.gateEvents[i] {
				d.events[i].Auth = auth
			}
		}
	}
	stored, err := e.store.Append(ctx, d.events)
	if err != nil {
		return Result{}, fmt.Errorf("append events: %w", err)
	}
	if err := e.projectAppend(stored); err != nil {
		return Result{}, err
	}
	if !d.promotingDispatcher {
		if err := e.promoteDispatchers(ctx); err != nil {
			d.note("pending dispatcher promotion will retry: %v", err)
		}
	}
	return Result{Events: stored, Notes: d.notes, CriteriaRevision: d.criteriaRevision, RunToken: d.runToken, ProposalID: d.proposalID, Dispatcher: d.dispatcherChange}, nil
}

func (e *Engine) projectAppend(stored []Event) error {
	for _, ev := range stored {
		transitions, err := e.state.ApplyTransitions(ev)
		if err != nil {
			return err
		}
		e.transitions = append(e.transitions, transitions...)
		e.record(ev)
	}
	if len(stored) != 0 {
		close(e.changed)
		e.changed = make(chan struct{})
	}
	return nil
}

func (e *Engine) newDecider(now time.Time, actor, requestID string) *decider {
	return &decider{s: e.state, cfg: e.cfg, now: now, actor: actor, requestID: requestID}
}

func eventID(requestID string, i int) string {
	return fmt.Sprintf("%s/%d", requestID, i)
}

func randomID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

type decider struct {
	dispatcherChange    *DispatcherChange
	boundSkill          *SkillPin
	promotingDispatcher bool
	criteriaRevision    *int64
	slackDecision       *SlackDecisionAudit
	holdRelease         bool
	heldReleaseSlots    map[string]bool
	s                   *State
	cfg                 Config
	now                 time.Time
	actor               string
	requestID           string
	events              []Event
	notes               []string
	newItems            int
	newRuns             int
	newFlags            int
	runToken            string
	runGrant            RunGrant
	proposalID          string

	closedFlags    map[string]bool
	gateEvents     map[int]bool
	endedAutoHolds map[string]bool
}

func (d *decider) note(format string, args ...any) {
	d.notes = append(d.notes, fmt.Sprintf(format, args...))
}

func (d *decider) emit(typ string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	id := randomID()
	if d.requestID != "" {
		id = eventID(d.requestID, len(d.events))
	}
	d.events = append(d.events, Event{ID: id, Type: typ, At: d.now, Actor: d.actor, Data: data})
}

func (d *decider) nextItemID() string {
	d.newItems++
	return fmt.Sprintf("I%d", len(d.s.Items)+d.newItems)
}

func (d *decider) nextRunID() string {
	d.newRuns++
	return fmt.Sprintf("R%d", len(d.s.Runs)+d.newRuns)
}

func (d *decider) nextFlagID() string {
	d.newFlags++
	return fmt.Sprintf("F%d", len(d.s.Flags)+d.newFlags)
}
