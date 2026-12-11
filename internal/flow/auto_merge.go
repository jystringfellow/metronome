package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	EvAutoMergeHoldStarted   = "auto_merge_hold_started"
	EvAutoMergeHoldCancelled = "auto_merge_hold_cancelled"
	EvAutoMergeHoldExpired   = "auto_merge_hold_expired"
	EvAutoMergeVetoed        = "auto_merge_vetoed"
	EvAutoMergeVetoCleared   = "auto_merge_veto_cleared"
	ResumeAutoMergeVeto      = "auto_merge_veto"
)

var ErrApprovalDenied = errors.New("approval denied")

type ApprovalVerifier interface {
	VerifyApproval(context.Context, ApprovalScope) (ApprovalEvidence, error)
}
type ApprovalScope struct {
	Item           Item
	Slice          Slice
	Merge          MergeSettings
	Review         ReviewSettings
	By             string
	RequireSettled bool
}
type ApprovalEvidence struct {
	SliceID    string `json:"slice_id"`
	ReviewID   string `json:"review_id"`
	HeadSHA    string `json:"head_sha"`
	By         string `json:"by"`
	AuthorType string `json:"author_type"`
	CanWrite   bool   `json:"can_write"`
	Kind       string `json:"kind"`
}
type AutoMergeHold struct {
	AttemptID  string             `json:"attempt_id,omitempty"`
	Repo       string             `json:"repo"`
	Number     int                `json:"number"`
	HeadSHA    string             `json:"head_sha"`
	Generation int                `json:"generation"`
	StartedAt  time.Time          `json:"started_at"`
	ExpiresAt  time.Time          `json:"expires_at"`
	Policy     MergeSettings      `json:"policy"`
	Approvals  []ApprovalEvidence `json:"approvals"`
}
type AutoMergeVeto struct {
	By      string    `json:"by"`
	Reason  string    `json:"reason"`
	At      time.Time `json:"at"`
	Repo    string    `json:"repo"`
	Number  int       `json:"number"`
	HeadSHA string    `json:"head_sha"`
}
type autoMergeEvent struct {
	SliceID string         `json:"slice_id"`
	Hold    *AutoMergeHold `json:"hold,omitempty"`
	Veto    *AutoMergeVeto `json:"veto,omitempty"`
	HeadSHA string         `json:"head_sha,omitempty"`
	Reason  string         `json:"reason,omitempty"`
	Manual  bool           `json:"manual,omitempty"`
}

func vetoReason(sl *Slice) string {
	if sl.AutoMergeVeto != nil {
		return sl.AutoMergeVeto.Reason
	}
	return ""
}

type approvalSnapshot struct {
	Item   Item
	Slices []Slice
	Merge  MergeSettings
	Review ReviewSettings
}

func approvalSnapshotJSON(s *State, id string) []byte {
	sl := s.Slices[id]
	if sl == nil {
		return nil
	}
	it := s.Items[sl.ItemID]
	ws := s.Workstreams[sl.Workstream]
	snap := approvalSnapshot{Item: *it, Merge: ws.MergeSettings(), Review: ws.ReviewSettings()}
	for _, sibling := range it.Slices {
		snap.Slices = append(snap.Slices, s.SliceView(sibling))
	}
	data, _ := json.Marshal(snap)
	return data
}
func (e *Engine) liveApprovals(ctx context.Context, id, by string) (string, []ApprovalEvidence, error) {
	var data []byte
	var held []string
	e.View(func(s *State) {
		if by == "" {
			sl := s.Slices[id]
			d := &decider{s: s}
			if sl == nil || !d.autoMergeStructurallyEligible(sl, s.Items[sl.ItemID]) {
				return
			}
			for _, sib := range s.itemSlices(sl.ItemID) {
				if d.heldBehind(sl, sib, s.Items[sl.ItemID]) {
					held = append(held, sib.ID)
				}
			}
		}
		data = approvalSnapshotJSON(s, id)
	})
	if data == nil {
		return "", nil, nil
	}
	if e.cfg.ApprovalVerifier == nil {
		return string(data), nil, errors.New("GitHub approval verifier not configured")
	}
	var snap approvalSnapshot
	if json.Unmarshal(data, &snap) != nil {
		return "", nil, nil
	}
	if by == "" && (!snap.Item.PlanConfirmedTier || !snap.Merge.AutoTierAllowed(snap.Item.ConfirmedTier)) {
		return "", nil, nil
	}
	fence := ""
	var evidence []ApprovalEvidence
	for _, sl := range snap.Slices {
		if sl.Status == SliceMerged || sl.Status == SliceDropped || slices.Contains(held, sl.ID) {
			continue
		}
		if by != "" && sl.ID != id {
			continue
		}
		if sl.PR == nil {
			return fence, nil, ErrApprovalDenied
		}
		author := sl.PR.ApprovedBy
		if by != "" {
			author = by
		}
		fence = string(data)
		got, err := e.cfg.ApprovalVerifier.VerifyApproval(ctx, ApprovalScope{Item: snap.Item, Slice: sl, Merge: snap.Merge, Review: snap.Review, By: author, RequireSettled: by == ""})
		if err != nil {
			return fence, nil, err
		}
		if got.ReviewID == "" || got.By != author || got.HeadSHA != sl.PR.HeadSHA || got.SliceID != sl.ID {
			return fence, nil, ErrApprovalDenied
		}
		kind, allowed := snap.Merge.ApprovalKind(snap.Item, snap.Review, sl.Approvers, got.By, got.AuthorType, got.CanWrite)
		if !allowed || kind == "" || got.Kind != kind {
			return fence, nil, ErrApprovalDenied
		}
		evidence = append(evidence, got)
	}
	return fence, evidence, nil
}
func (d *decider) autoMergeStructurallyEligible(sl *Slice, it *Item) bool {
	if sl.PR == nil || it.Status == ItemDropped || it.Status == ItemDone || d.mergeReadinessBlocker(sl, it, sl.PR.HeadSHA) != "" {
		return false
	}
	settings := d.s.Workstreams[sl.Workstream].MergeSettings()
	if !it.PlanConfirmedTier || !settings.AutoTierAllowed(it.ConfirmedTier) || sl.AutoMergeVeto != nil || sl.AutoMergeManualHead == sl.PR.HeadSHA {
		return false
	}
	count := 0
	for _, id := range it.Slices {
		sib := d.s.Slices[id]
		if sib.Status == SliceMerged || sib.Status == SliceDropped || d.heldBehind(sl, sib, it) {
			continue
		}
		if !autoMergeSliceReady(sl, sib, settings) {
			return false
		}
		count++
	}
	return count > 0
}
func autoMergeSliceReady(sl, sib *Slice, settings MergeSettings) bool {
	if sib.Status != SliceApproved || sib.keptApproval.Standing || (sib.TriageAsk != nil && !sib.TriageAsk.Closed) || sib.PR == nil || sib.Adopted != nil || sib.PR.Repo != sl.PR.Repo || sib.AutoMergeVeto != nil || sib.PR.HeadSHA == "" || sib.PR.ApprovedSHA != sib.PR.HeadSHA {
		return false
	}
	if !sib.PR.ChecksRecorded || !sib.PR.ChecksGreen {
		return false
	}
	kind := sib.PR.ApprovedKind
	return kind == "human" || (kind == "delegate" && settings.ApproverMatches(sib.PR.ApprovedBy))
}
func (d *decider) autoMergeFallbackReason(sl *Slice, it *Item, verificationErr error) string {
	ws := d.s.Workstreams[sl.Workstream]
	settings := ws.MergeSettings()
	if len(ws.ReviewSettings().AIReviewerAliases) == 0 || !it.PlanConfirmedTier || !settings.AutoTierAllowed(it.ConfirmedTier) {
		return ""
	}
	if verificationErr != nil {
		return strings.TrimPrefix(verificationErr.Error(), ErrApprovalDenied.Error()+": ")
	}
	switch {
	case sl.AutoMergeVeto != nil:
		return "auto-merge vetoed"
	case sl.AutoMergeManualHead == sl.PR.HeadSHA:
		return "manual merge chosen for this head"
	case !autoMergeSliceReady(sl, sl, settings):
		return "this slice's approval is not eligible for auto-merge"
	}
	for _, id := range it.Slices {
		sib := d.s.Slices[id]
		if sib.ID == sl.ID || sib.Status == SliceMerged || sib.Status == SliceDropped || d.heldBehind(sl, sib, it) {
			continue
		}
		if !autoMergeSliceReady(sl, sib, settings) {
			return "a sibling slice is not ready"
		}
	}
	return "not eligible for auto-merge"
}
func (d *decider) autoMergeEligible(sl *Slice, it *Item, evidence []ApprovalEvidence) bool {
	if !d.autoMergeStructurallyEligible(sl, it) {
		return false
	}
	for _, id := range it.Slices {
		sib := d.s.Slices[id]
		if sib.Status == SliceMerged || sib.Status == SliceDropped || d.heldBehind(sl, sib, it) {
			continue
		}
		if !slices.ContainsFunc(evidence, func(ev ApprovalEvidence) bool {
			return ev.SliceID == id && ev.Kind == sib.PR.ApprovedKind && ev.HeadSHA == sib.PR.HeadSHA && ev.By == sib.PR.ApprovedBy
		}) {
			return false
		}
	}
	return true
}
func (d *decider) startAutoMergeHold(sl *Slice, evidence []ApprovalEvidence) {
	if sl.AutoMergeHold != nil {
		return
	}
	settings := d.s.Workstreams[sl.Workstream].MergeSettings()
	delay, _ := time.ParseDuration(settings.AutoMergeDelay)
	d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: sl.ID}, AskMerge, "auto-merge hold started")
	hold := &AutoMergeHold{Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, Generation: sl.AutoMergeHoldGen + 1, StartedAt: d.now, ExpiresAt: d.now.Add(delay), Policy: settings, Approvals: evidence}
	d.emit(EvAutoMergeHoldStarted, autoMergeEvent{SliceID: sl.ID, Hold: hold})
	d.raiseFlag(Subject{Kind: SubjectSlice, ID: sl.ID}, AskAutoMergeHold, d.mergeAskOwner(sl), fmt.Sprintf("Auto-merge hold for %s#%d until %s. Veto with metronome merge veto %s --reason TEXT.", hold.Repo, hold.Number, hold.ExpiresAt.Format(time.RFC3339), sl.ID))
}
func (d *decider) mergeAskOwner(sl *Slice) string {
	it := d.s.Items[sl.ItemID]
	if it.Approver != "" {
		return it.Approver
	}
	if it.Owner != "" {
		return it.Owner
	}
	return d.actor
}
func (d *decider) cancelAutoMergeHold(sl *Slice, reason string) {
	if sl.AutoMergeHold == nil || sl.AutoMergeHold.AttemptID != "" || d.endedAutoHolds[sl.ID] {
		return
	}
	d.markAutoHoldEnded(sl.ID)
	d.emit(EvAutoMergeHoldCancelled, autoMergeEvent{SliceID: sl.ID, HeadSHA: sl.AutoMergeHold.HeadSHA, Reason: reason})
	d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: sl.ID}, AskAutoMergeHold, reason)
}
func (d *decider) markAutoHoldEnded(id string) {
	if d.endedAutoHolds == nil {
		d.endedAutoHolds = make(map[string]bool)
	}
	d.endedAutoHolds[id] = true
}
func (d *decider) cancelWorkstreamAutoHolds(ws, reason string) {
	for _, sl := range sortedSlices(d.s) {
		if sl.Workstream == ws {
			d.cancelAutoMergeHold(sl, reason)
		}
	}
}
func (d *decider) cancelIneligibleAutoHolds(ws string, settings MergeSettings) {
	for _, sl := range sortedSlices(d.s) {
		if sl.Workstream != ws || sl.AutoMergeHold == nil {
			continue
		}
		it := d.s.Items[sl.ItemID]
		eligible := it.PlanConfirmedTier && settings.AutoTierAllowed(it.ConfirmedTier)
		for _, id := range it.Slices {
			sib := d.s.Slices[id]
			if sib.Status != SliceMerged && sib.Status != SliceDropped && sib.PR != nil && sib.PR.ApprovedKind == "delegate" && !settings.ApproverMatches(sib.PR.ApprovedBy) {
				eligible = false
			}
		}
		if !eligible {
			d.cancelAutoMergeHold(sl, "merge policy eligibility changed")
		}
	}
}
func (s *State) applyAutoMerge(e Event) error {
	if e.Type == EvAutoMergeAttempted || e.Type == EvAutoMergeSucceeded || e.Type == EvAutoMergeFailed || e.Type == EvAutoMergeUnknown {
		return s.applyAutoMergeAttempt(e)
	}
	var p autoMergeEvent
	if err := json.Unmarshal(e.Data, &p); err != nil {
		return err
	}
	sl := s.Slices[p.SliceID]
	if sl == nil {
		return errUnknown("slice", p.SliceID)
	}
	switch e.Type {
	case EvAutoMergeHoldStarted:
		sl.holdSavedReview = sl.HoldsReview
		sl.AutoMergeHold = p.Hold
		sl.AutoMergeHoldGen++
		sl.HoldsExecute, sl.HoldsReview = false, false
	case EvAutoMergeHoldCancelled, EvAutoMergeHoldExpired:
		if sl.holdSavedReview {
			sl.HoldsReview = true
		}
		sl.holdSavedReview = false
		sl.AutoMergeHold = nil
		sl.AutoMergeHoldGen++
		if e.Type == EvAutoMergeHoldExpired {
			sl.AutoMergeManualHead = p.HeadSHA
		}
	case EvAutoMergeVetoed:
		sl.AutoMergeVeto = p.Veto
	case EvAutoMergeVetoCleared:
		sl.AutoMergeVeto = nil
		if p.Manual {
			sl.AutoMergeManualHead = p.HeadSHA
		}
	}
	return nil
}
func (e *Engine) autoMergeAuthority(ctx context.Context, actor, id string) commandCheck {
	return commandCheck{precheck: func(s *State, who string) error {
		if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
			return fail(CodeForbidden, "run tokens cannot veto or clear auto-merge")
		}
		sl := s.Slices[id]
		if sl == nil {
			return errUnknown("slice", id)
		}
		it := s.Items[sl.ItemID]
		namedApprover := who != "" && (it.Approver == who || slices.Contains(sl.Approvers, who))
		if e.cfg.SignIn {
			namedApprover = namedApprover && canContribute(s, e.cfg, s.Workstreams[sl.Workstream], who)
		}
		if who != "" && (canActAsItemOwner(s, e.cfg, it, who) || namedApprover || e.canManage(s.Workstreams[sl.Workstream], who)) {
			return nil
		}
		return fail(CodeForbidden, "auto-merge veto requires an active item owner, a named approver with a workstream role, a workstream owner or operator")
	}, matchRetry: func(events []Event, who string) bool { return false }}
}
func (e *Engine) VetoAutoMerge(ctx context.Context, actor, requestID, id, reason string) (Result, error) {
	reason = strings.TrimSpace(reason)
	check := e.autoMergeAuthority(ctx, actor, id)
	check.matchRetry = func(events []Event, who string) bool {
		return matchesCommandEvent(events, who, []string{EvAutoMergeVetoed}, func(p autoMergeEvent) bool { return p.SliceID == id && p.Veto != nil && p.Veto.Reason == reason })
	}
	return e.executeChecked(ctx, actor, requestID, check, func(d *decider) error {
		sl, err := d.sliceWithPR(id)
		if err != nil {
			return err
		}
		if autoMergeInFlight(sl) {
			return fail(CodeConflict, "auto-merge attempt in flight")
		}
		it := d.s.Items[sl.ItemID]
		if reason == "" {
			return fail(CodeInvalid, "a veto needs a reason")
		}
		if err := ValidateReplyNotes([]ReviewReply{{Note: reason}}); err != nil {
			return err
		}
		if sl.Status != SliceApproved || it.Status == ItemDropped || it.Status == ItemDone {
			return fail(CodeConflict, "only an approved PR can be vetoed")
		}
		d.withdrawApproval(sl, sl.PR.HeadSHA)
		d.closeReviewAsks(id, "auto-merge vetoed")
		d.closeReplyAsks(id, "auto-merge vetoed")
		d.closeTriageAsk(sl, "auto-merge vetoed")
		d.emit(EvAutoMergeVetoed, autoMergeEvent{SliceID: id, Veto: &AutoMergeVeto{By: d.actor, Reason: reason, At: d.now, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA}})
		d.emit(EvPRReworkRequested, mergeRequest{SliceID: id, HeadSHA: sl.PR.HeadSHA, Reason: ResumeAutoMergeVeto, Detail: reason})
		return nil
	})
}
func (e *Engine) ClearAutoMergeVeto(ctx context.Context, actor, requestID, id string) (Result, error) {
	check := e.autoMergeAuthority(ctx, actor, id)
	check.matchRetry = func(events []Event, who string) bool {
		return matchesCommandEvent(events, who, []string{EvAutoMergeVetoCleared}, func(p autoMergeEvent) bool { return p.SliceID == id && !p.Manual })
	}
	return e.executeChecked(ctx, actor, requestID, check, func(d *decider) error {
		sl := d.s.Slices[id]
		if err := archivedConflict(d.s.Workstreams[sl.Workstream]); err != nil {
			return err
		}
		if sl.Status == SliceMerged {
			return fail(CodeConflict, "PR already merged")
		}
		if sl.AutoMergeVeto == nil {
			return nil
		}
		d.emit(EvAutoMergeVetoCleared, autoMergeEvent{SliceID: id})
		return nil
	})
}
func (e *Engine) ExpireAutoMergeHold(ctx context.Context, actor, requestID, id, repo string, number int, head string, generation int) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		repo = d.s.CanonicalRepo(repo)
		sl := d.s.Slices[id]
		if sl == nil {
			return errUnknown("slice", id)
		}
		hold := sl.AutoMergeHold
		if hold == nil || hold.AttemptID != "" || hold.Repo != repo || hold.Number != number || hold.HeadSHA != head || hold.Generation != generation || d.now.Before(hold.ExpiresAt) {
			return nil
		}
		it := d.s.Items[sl.ItemID]
		reason := d.mergeReadinessBlocker(sl, it, head)
		if it.Status == ItemDropped || it.Status == ItemDone {
			reason = "item ended"
		}
		if reason != "" {
			d.cancelAutoMergeHold(sl, reason)
			return nil
		}
		d.markAutoHoldEnded(id)
		d.emit(EvAutoMergeHoldExpired, autoMergeEvent{SliceID: id, HeadSHA: head, Reason: "hold expired; manual merge required"})
		d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: id}, AskAutoMergeHold, "hold expired; manual merge required")
		d.raiseFlag(Subject{Kind: SubjectSlice, ID: id}, AskMerge, d.mergeAskOwner(sl), fmt.Sprintf("%s#%d is ready; auto-merge hold expired. Merge manually.", repo, number))
		return nil
	})
}
