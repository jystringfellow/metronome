package flow

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	EvCriteriaRevised  = "criteria_revised"
	EvCriteriaPRSynced = "criteria_pr_synced"

	// Revision input limits count Unicode code points, before GitHub escaping.
	MaxCriteriaReasonRunes = 2000
	MaxCriterionRunes      = 1000
)

// CriteriaMetadata describes the current criteria and their ordered change history.
type CriteriaMetadata struct {
	CriteriaRevision      int64            `json:"criteria_revision"`
	CriteriaRevisedBy     string           `json:"criteria_revised_by,omitempty"`
	CriteriaRevisedAt     time.Time        `json:"criteria_revised_at,omitzero"`
	CriteriaRevisedReason string           `json:"criteria_revised_reason,omitempty"`
	CriteriaHistory       []CriteriaChange `json:"criteria_history,omitempty"`
}

type CriteriaChange struct {
	Target           Subject   `json:"target"`
	PreviousCriteria []string  `json:"previous_criteria"`
	Criteria         []string  `json:"criteria"`
	PreviousRevision int64     `json:"previous_revision"`
	Revision         int64     `json:"revision"`
	Actor            string    `json:"actor"`
	Reason           string    `json:"reason"`
	Origin           string    `json:"origin"`
	EventID          string    `json:"event_id,omitempty"`
	At               time.Time `json:"at"`
}

type PendingCriteriaSync struct {
	CriteriaChange
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

type ReviseCriteriaRequest struct {
	Target   Subject  `json:"target"`
	Criteria []string `json:"criteria"`
	Reason   string   `json:"reason"`
	Revision *int64   `json:"revision"`
}

type CriteriaPRSyncedRequest struct {
	SliceID    string `json:"slice_id"`
	Repo       string `json:"repo"`
	Number     int    `json:"number"`
	Revision   int64  `json:"revision"`
	BodySynced bool   `json:"body_synced"`
	CommentID  string `json:"comment_id"`
}

func (s *State) criteriaTarget(target Subject) (*Item, *[]string, *CriteriaMetadata, error) {
	if target.Kind == SubjectSlice {
		sl := s.Slices[target.ID]
		if sl == nil {
			return nil, nil, nil, errUnknown("slice", target.ID)
		}
		return s.Items[sl.ItemID], &sl.Criteria, &sl.CriteriaMetadata, nil
	}
	if target.Kind == SubjectItem {
		it := s.Items[target.ID]
		if it == nil {
			return nil, nil, nil, errUnknown("item", target.ID)
		}
		return it, &it.Criteria, &it.CriteriaMetadata, nil
	}
	return nil, nil, nil, fail(CodeInvalid, "target must be an item or slice")
}

func validCriteriaText(text string) bool {
	return utf8.ValidString(text) && !HoldsRunToken(text) && !strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' })
}

func ValidateCriteriaRevision(req ReviseCriteriaRequest) error {
	if req.Revision == nil || *req.Revision < 0 {
		return fail(CodeInvalid, "an explicit criteria revision >= 0 is required")
	}
	if len(req.Criteria) > 50 {
		return fail(CodeInvalid, "at most 50 criteria are allowed")
	}
	for _, text := range req.Criteria {
		if strings.TrimSpace(text) == "" || !validCriteriaText(text) {
			return fail(CodeInvalid, "criteria must be nonblank UTF-8 text without credentials or control characters")
		}
		if utf8.RuneCountInString(text) > MaxCriterionRunes {
			return fail(CodeInvalid, "each criterion must be at most %d characters", MaxCriterionRunes)
		}
	}
	if strings.TrimSpace(req.Reason) == "" || !validCriteriaText(req.Reason) {
		return fail(CodeInvalid, "a nonblank UTF-8 reason without credentials or control characters is required")
	}
	if utf8.RuneCountInString(req.Reason) > MaxCriteriaReasonRunes {
		return fail(CodeInvalid, "reason must be at most %d characters", MaxCriteriaReasonRunes)
	}
	return nil
}

func (e *Engine) ReviseCriteria(ctx context.Context, actor, requestID string, req ReviseCriteriaRequest) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "run credentials cannot revise criteria")
	}
	// Authorize before request-ID replay, including retries after ownership changes.
	e.mu.Lock()
	defer e.mu.Unlock()
	authorize := func(s *State, who string) error {
		it, _, _, err := s.criteriaTarget(req.Target)
		if err != nil {
			return err
		}
		if !canActAsItemOwner(s, e.cfg, it, who) {
			return fail(CodeForbidden, "only the current item owner can revise criteria")
		}
		return nil
	}
	if err := authorize(e.state, actor); err != nil {
		return Result{}, err
	}
	if err := ValidateCriteriaRevision(req); err != nil {
		return Result{}, err
	}
	if start, ok := e.requestStart(requestID); ok {
		var prior []Event
		for j := start; j < len(e.events) && e.events[j].ID == eventID(requestID, j-start); j++ {
			prior = append(prior, e.events[j])
		}
		if !matchesCommandEvent(prior, actor, []string{EvCriteriaRevised}, func(p CriteriaChange) bool {
			return p.Target == req.Target && p.PreviousRevision == *req.Revision && slices.Equal(p.Criteria, req.Criteria) && p.Reason == req.Reason
		}) {
			return Result{}, fail(CodeConflict, "request ID was used for different criteria revision arguments or command")
		}
	}
	res, err := e.executeLocked(ctx, actor, requestID, func(d *decider) error {
		if err := authorize(d.s, d.actor); err != nil {
			return err
		}
		it, criteria, meta, _ := d.s.criteriaTarget(req.Target)
		if it.Status == ItemDone || it.Status == ItemDropped {
			return fail(CodeConflict, "item is terminal")
		}
		if req.Target.Kind == SubjectItem {
			if it.Status != ItemExecuting {
				return fail(CodeConflict, "item criteria can be revised only while executing")
			}
		} else {
			sl := d.s.Slices[req.Target.ID]
			if sl.AmendHold || !slices.Contains([]SliceStatus{SliceQueued, SliceRunning, SliceFlagged, SliceStalled, SliceSubmitted, SlicePROpen, SliceInReview, SliceApproved}, sl.Status) {
				return fail(CodeConflict, "slice criteria cannot be revised in the current state")
			}
		}
		if meta.CriteriaRevision != *req.Revision {
			return fail(CodeConflict, "criteria changed: current revision %d, expected %d", meta.CriteriaRevision, *req.Revision)
		}
		if slices.Equal(*criteria, req.Criteria) {
			return nil
		}
		d.emit(EvCriteriaRevised, CriteriaChange{Target: req.Target, PreviousCriteria: slices.Clone(*criteria), Criteria: slices.Clone(req.Criteria), PreviousRevision: *req.Revision, Revision: *req.Revision + 1, Actor: d.actor, Reason: req.Reason, Origin: EvCriteriaRevised, At: d.now})
		return nil
	})
	return checkConditionReplay(res, err, actor, requestID, []string{EvCriteriaRevised}, func(p CriteriaChange) bool {
		return p.Target == req.Target && p.PreviousRevision == *req.Revision && slices.Equal(p.Criteria, req.Criteria) && p.Reason == req.Reason
	})
}

func (e *Engine) CriteriaPRSynced(ctx context.Context, actor, requestID string, req CriteriaPRSyncedRequest) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "run credentials cannot acknowledge criteria sync")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	req.Repo = e.state.CanonicalRepo(req.Repo)

	authorize := func(who string) error {
		if e.cfg.SignIn && isLocalLoop(ctx) {
			return nil
		}
		if who == "" || (!e.cfg.isOperator(who) && (e.cfg.SignIn || who != e.cfg.CriteriaSyncActor)) {
			return fail(CodeForbidden, "only an operator or the configured GitHub poller can acknowledge criteria sync")
		}
		return nil
	}
	if err := authorize(actor); err != nil {
		return Result{}, err
	}
	res, err := e.executeLocked(ctx, actor, requestID, func(d *decider) error {
		if err := authorize(d.actor); err != nil {
			return err
		}
		sl := d.s.Slices[req.SliceID]
		if sl == nil {
			return errUnknown("slice", req.SliceID)
		}
		if !sl.MatchesPR(req.Repo, req.Number) || sl.Status == SliceMerged || req.CommentID == "" {
			return fail(CodeConflict, "criteria sync PR identity changed or comment is missing")
		}
		if !slices.ContainsFunc(sl.PendingCriteriaSync, func(p PendingCriteriaSync) bool {
			return p.Revision == req.Revision && p.Repo == req.Repo && p.Number == req.Number
		}) {
			return fail(CodeConflict, "criteria revision is not pending")
		}
		d.emit(EvCriteriaPRSynced, req)
		return nil
	})
	return checkConditionReplay(res, err, actor, requestID, []string{EvCriteriaPRSynced}, func(p CriteriaPRSyncedRequest) bool { return p == req })
}

func (s *State) applyCriteria(e Event) error {
	if e.Type == EvCriteriaPRSynced {
		var p CriteriaPRSyncedRequest
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil {
			return errUnknown("slice", p.SliceID)
		}
		sl.PendingCriteriaSync = slices.DeleteFunc(sl.PendingCriteriaSync, func(v PendingCriteriaSync) bool {
			return v.Revision == p.Revision && v.Repo == p.Repo && v.Number == p.Number
		})
		sl.CriteriaSyncComments = append(sl.CriteriaSyncComments, p.CommentID)
		if p.BodySynced {
			sl.CriteriaPRBodySyncedRev = max(sl.CriteriaPRBodySyncedRev, p.Revision)
		}
		return nil
	}
	var p CriteriaChange
	if err := json.Unmarshal(e.Data, &p); err != nil {
		return err
	}
	_, criteria, meta, err := s.criteriaTarget(p.Target)
	if err != nil {
		return err
	}
	if meta.CriteriaRevision != p.PreviousRevision || !slices.Equal(*criteria, p.PreviousCriteria) || p.Revision != p.PreviousRevision+1 {
		return fail(CodeConflict, "invalid criteria revision transition")
	}
	p.Actor, p.At, p.EventID = e.Actor, e.At, e.ID
	*criteria = slices.Clone(p.Criteria)
	meta.record(p)
	if p.Target.Kind == SubjectSlice {
		sl := s.Slices[p.Target.ID]
		if sl.PR != nil {
			sl.PendingCriteriaSync = append(sl.PendingCriteriaSync, PendingCriteriaSync{CriteriaChange: p, Repo: sl.PR.Repo, Number: sl.PR.Number})
		}
	}
	return nil
}

func (m *CriteriaMetadata) record(p CriteriaChange) {
	m.CriteriaRevision = p.Revision
	m.CriteriaRevisedBy, m.CriteriaRevisedAt, m.CriteriaRevisedReason = p.Actor, p.At, p.Reason
	if p.Origin != EvCriteriaRevised {
		m.CriteriaRevisedBy, m.CriteriaRevisedAt, m.CriteriaRevisedReason = "", time.Time{}, ""
	}
	m.CriteriaHistory = append(m.CriteriaHistory, p)
}

func (m CriteriaMetadata) Clone() CriteriaMetadata {
	m.CriteriaHistory = slices.Clone(m.CriteriaHistory)
	for i := range m.CriteriaHistory {
		m.CriteriaHistory[i].Criteria = slices.Clone(m.CriteriaHistory[i].Criteria)
		m.CriteriaHistory[i].PreviousCriteria = slices.Clone(m.CriteriaHistory[i].PreviousCriteria)
	}
	return m
}

func (d *decider) noteCriteriaDrift(r *Run) {
	var current int64
	if r.Stage == "release" {
		current = d.s.Items[r.ItemID].CriteriaRevision
	} else if r.Stage == "plan" {
		return
	} else if sl := d.s.Slices[r.SliceID]; sl != nil {
		current = sl.CriteriaRevision
	}
	if current > r.CriteriaRevision {
		d.criteriaRevision = &current
		d.note("Acceptance criteria changed since claim (revision %d -> %d); read the current run brief before continuing.", r.CriteriaRevision, current)
	}
}

type RetiredCriteria struct {
	CriteriaMetadata
	Criteria []string `json:"criteria"`
}

func cloneRetiredCriteria(in map[string]RetiredCriteria) map[string]RetiredCriteria {
	if in == nil {
		return nil
	}
	out := make(map[string]RetiredCriteria, len(in))
	for k, v := range in {
		v.Criteria = slices.Clone(v.Criteria)
		v.CriteriaMetadata = v.CriteriaMetadata.Clone()
		out[k] = v
	}
	return out
}
func clonePendingCriteria(in []PendingCriteriaSync) []PendingCriteriaSync {
	out := slices.Clone(in)
	for i := range out {
		out[i].Criteria = slices.Clone(out[i].Criteria)
		out[i].PreviousCriteria = slices.Clone(out[i].PreviousCriteria)
	}
	return out
}
func (s *State) restoreCriteriaGeneration(it *Item, sl *Slice, e Event) {
	if old, ok := it.RetiredCriteria[sl.ID]; ok {
		sl.CriteriaMetadata = old.CriteriaMetadata.Clone()
		sl.CriteriaMetadata.record(CriteriaChange{Target: Subject{Kind: SubjectSlice, ID: sl.ID}, PreviousCriteria: slices.Clone(old.Criteria), Criteria: slices.Clone(sl.Criteria), PreviousRevision: old.CriteriaRevision, Revision: old.CriteriaRevision + 1, Origin: e.Type, Actor: e.Actor, EventID: e.ID, At: e.At})
	}
}

func (e *Engine) criteriaDriftResult(res Result, err error, runID string) (Result, error) {
	if err != nil || !res.Duplicate {
		return res, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.state.Runs[runID]; r != nil {
		d := e.newDecider(e.clock(), "", "")
		d.noteCriteriaDrift(r)
		res.Notes = append(res.Notes, d.notes...)
		res.CriteriaRevision = d.criteriaRevision
	}
	return res, nil
}

// First observation cannot prove which revision PR creation used. Queue owner edits in
// this plan generation so a revision racing PR creation is eventually reconciled.
func (sl *Slice) queueCriteriaForFirstPR() {
	start := 0
	for i, h := range sl.CriteriaHistory {
		if h.Origin != EvCriteriaRevised {
			start = i + 1
		}
	}
	for _, h := range sl.CriteriaHistory[start:] {
		sl.PendingCriteriaSync = append(sl.PendingCriteriaSync, PendingCriteriaSync{CriteriaChange: h, Repo: sl.PR.Repo, Number: sl.PR.Number})
	}
}
