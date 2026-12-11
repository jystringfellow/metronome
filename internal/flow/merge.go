package flow

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/validation"
)

const (
	EvWorkstreamMergeSet            = "workstream_merge_set"
	EvBranchUpdateRequested         = "branch_update_requested"
	EvBranchUpdateRefused           = "branch_update_refused"
	EvChecksRerunRequested          = "checks_rerun_requested"
	EvPRReworkRequested             = "pr_rework_requested"
	ResumeConflictsWithBase         = "conflicts_with_base"
	ResumeBehindBase                = "behind_base"
	ResumeBranchUpdateFailed        = "branch_update_failed"
	ResumeChecksFailedAfterApproval = "checks_failed_after_approval"
	defaultMergeHoldTimeout         = 4 * time.Hour
)

type MergeSettings struct {
	AutoTiers          []int    `json:"auto_tiers"`
	Approvers          []string `json:"approvers"`
	AutoMergeDelay     string   `json:"auto_merge_delay"`
	OnConflict         string   `json:"on_conflict"`
	OnBehind           string   `json:"on_behind"`
	OnRedAfterApproval string   `json:"on_red_after_approval"`
	UpdateBehind       string   `json:"update_behind"`
	LandOlderFirst     bool     `json:"land_older_first"`
	HoldTimeout        string   `json:"hold_timeout"`
	// Omitted while off so events and policy snapshots stay byte-identical to logs written before it existed.
	LandBeforeDependents bool `json:"land_before_dependents,omitempty"`
	// "refuse" is stored empty and omitted for the same byte-identical replay.
	ClassicProtection string `json:"classic_protection,omitempty"`
}

func DefaultMergeSettings() MergeSettings {
	return MergeSettings{AutoTiers: []int{}, Approvers: []string{}, AutoMergeDelay: "10m0s", OnConflict: "rework", OnBehind: "update", OnRedAfterApproval: "rerun_then_rework", UpdateBehind: "approved", HoldTimeout: defaultMergeHoldTimeout.String()}
}

func (s MergeSettings) EvaluatesClassicProtection() bool { return s.ClassicProtection == "evaluate" }

func (s MergeSettings) HoldTimeoutDuration() time.Duration {
	if s.HoldTimeout == "" {
		return defaultMergeHoldTimeout
	}
	duration, _ := time.ParseDuration(s.HoldTimeout)
	return duration
}

func (s MergeSettings) Normalized() MergeSettings {
	defaults := DefaultMergeSettings()
	if s.AutoTiers == nil {
		s.AutoTiers = []int{}
	}
	if s.Approvers == nil {
		s.Approvers = []string{}
	}
	if s.OnConflict == "" {
		s.OnConflict = defaults.OnConflict
	}
	if s.OnBehind == "" {
		s.OnBehind = defaults.OnBehind
	}
	if s.OnRedAfterApproval == "" {
		s.OnRedAfterApproval = defaults.OnRedAfterApproval
	}
	if s.UpdateBehind == "" {
		s.UpdateBehind = defaults.UpdateBehind
	}
	if s.HoldTimeout == "" {
		s.HoldTimeout = defaults.HoldTimeout
	}
	if s.AutoMergeDelay == "" {
		s.AutoMergeDelay = defaults.AutoMergeDelay
	}
	return s.clone()
}

func (ws Workstream) MergeSettings() MergeSettings {
	return resolveSettings(mergeFields, DefaultMergeSettings(), ws.settingDefaults().Merge, ws.OwnMerge).clone()
}

type PartialMergeSettings struct {
	AutoTiers            *[]int    `json:"auto_tiers,omitempty"`
	Approvers            *[]string `json:"approvers,omitempty"`
	AutoMergeDelay       *string   `json:"auto_merge_delay,omitempty"`
	OnConflict           *string   `json:"on_conflict,omitempty"`
	OnBehind             *string   `json:"on_behind,omitempty"`
	OnRedAfterApproval   *string   `json:"on_red_after_approval,omitempty"`
	UpdateBehind         *string   `json:"update_behind,omitempty"`
	LandOlderFirst       *bool     `json:"land_older_first,omitempty"`
	HoldTimeout          *string   `json:"hold_timeout,omitempty"`
	LandBeforeDependents *bool     `json:"land_before_dependents,omitempty"`
	ClassicProtection    *string   `json:"classic_protection,omitempty"`
}

func (p PartialMergeSettings) Merge(settings MergeSettings) (MergeSettings, error) {
	issues := &validation.Issues{}
	result := p.MergeWith(settings, issues, "")
	return result, issues.First()
}

func (p PartialMergeSettings) MergeWith(settings MergeSettings, issues *validation.Issues, path string) MergeSettings {
	settings = settings.clone()
	if p.AutoTiers != nil {
		tiers := slices.Clone(*p.AutoTiers)
		if tiers == nil {
			tiers = []int{}
		}
		for i, tier := range tiers {
			if tier < 0 || tier > 3 {
				if issues.Add(validation.Path(validation.Path(path, "auto_tiers"), i), fail(CodeInvalid, "auto_tiers must contain tiers 0..3")) {
					return settings
				}
			}
		}
		slices.Sort(tiers)
		settings.AutoTiers = slices.Compact(tiers)
	}
	if p.Approvers != nil {
		settings.Approvers = normalizeLogins(*p.Approvers, true, issues.Scope(validation.Path(path, "approvers"), ""), true)
		if issues.Stopped() {
			return settings
		}
	}
	if p.AutoMergeDelay != nil {
		duration, err := time.ParseDuration(*p.AutoMergeDelay)
		if err != nil || duration < time.Second || duration > 168*time.Hour || duration%time.Second != 0 {
			if issues.Add(validation.Path(path, "auto_merge_delay"), fail(CodeInvalid, "invalid auto_merge_delay: must be a whole-second duration from 1s to 168h")) {
				return settings
			}
		} else {
			settings.AutoMergeDelay = duration.String()
		}
	}
	if p.OnConflict != nil {
		settings.OnConflict = *p.OnConflict
	}
	if p.OnBehind != nil {
		settings.OnBehind = *p.OnBehind
	}
	if p.OnRedAfterApproval != nil {
		settings.OnRedAfterApproval = *p.OnRedAfterApproval
	}
	if p.UpdateBehind != nil {
		settings.UpdateBehind = *p.UpdateBehind
	}
	if p.LandOlderFirst != nil {
		settings.LandOlderFirst = *p.LandOlderFirst
	}
	if p.LandBeforeDependents != nil {
		settings.LandBeforeDependents = *p.LandBeforeDependents
	}
	if p.ClassicProtection != nil {
		switch *p.ClassicProtection {
		case "", "refuse":
			settings.ClassicProtection = ""
		case "evaluate":
			settings.ClassicProtection = "evaluate"
		default:
			if issues.Add(validation.Path(path, "classic_protection"), fail(CodeInvalid, "invalid classic_protection")) {
				return settings
			}
		}
	}
	if p.HoldTimeout != nil {
		duration, err := time.ParseDuration(*p.HoldTimeout)
		if err != nil || duration <= 0 || duration > 7*24*time.Hour || duration%time.Second != 0 {
			if issues.Add(validation.Path(path, "hold_timeout"), fail(CodeInvalid, "invalid hold_timeout: must be a whole-second duration from 1s to 168h")) {
				return settings
			}
		} else {
			settings.HoldTimeout = duration.String()
		}
	}
	if settings.OnConflict != "rework" && settings.OnConflict != "ignore" {
		if issues.Add(validation.Path(path, "on_conflict"), fail(CodeInvalid, "invalid on_conflict")) {
			return settings
		}
	}
	if settings.OnBehind != "update" && settings.OnBehind != "rework" && settings.OnBehind != "ignore" {
		if issues.Add(validation.Path(path, "on_behind"), fail(CodeInvalid, "invalid on_behind")) {
			return settings
		}
	}
	if settings.OnRedAfterApproval != "rerun_then_rework" && settings.OnRedAfterApproval != "rework" {
		if issues.Add(validation.Path(path, "on_red_after_approval"), fail(CodeInvalid, "invalid on_red_after_approval")) {
			return settings
		}
	}
	if settings.UpdateBehind != "approved" && settings.UpdateBehind != "always" {
		if issues.Add(validation.Path(path, "update_behind"), fail(CodeInvalid, "invalid update_behind")) {
			return settings
		}
	}
	return settings
}

type mergeSettingsSet struct {
	Own        *[]string     `json:"own,omitempty"`
	Workstream string        `json:"workstream"`
	Settings   MergeSettings `json:"settings"`
}

func (e *Engine) SetMergeSettings(ctx context.Context, actor, requestID, workstream string, partial PartialMergeSettings) (Result, error) {
	return e.manage(ctx, actor, requestID, workstream, func(d *decider, ws *Workstream) error {
		before := ws.MergeSettings()
		settings, err := partial.Merge(before)
		if err != nil {
			return err
		}
		if own, changed := settingsUpdate(mergeFields, ws.OwnMerge, partial, before, settings); changed {
			d.emit(EvWorkstreamMergeSet, mergeSettingsSet{Workstream: workstream, Settings: settings, Own: own})
			d.cancelIneligibleAutoHolds(workstream, settings)
			if before.LandOlderFirst && !settings.LandOlderFirst {
				d.liftWorkstreamMergeHolds(workstream)
			}
		}
		return nil
	})
}

type HeadAttempt struct {
	HeadSHA  string    `json:"head_sha"`
	BaseSHA  string    `json:"base_sha,omitempty"`
	Seq      int       `json:"seq,omitempty"`
	Refused  bool      `json:"refused,omitempty"`
	Resolved bool      `json:"resolved,omitempty"`
	Detail   string    `json:"detail,omitempty"`
	At       time.Time `json:"at"`
	FailedAt time.Time `json:"failed_at,omitzero"`
}

type mergeRequest struct {
	SliceID    string    `json:"slice_id"`
	HeadSHA    string    `json:"head_sha"`
	FailedAt   time.Time `json:"failed_at,omitzero"`
	Reason     string    `json:"reason,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	BaseSHA    string    `json:"base_sha,omitempty"`
	Attempt    int       `json:"attempt,omitempty"`
	Permission bool      `json:"permission,omitempty"`
	TimedOut   bool      `json:"timed_out,omitempty"`
}

func (d *decider) mergeHead(sliceID, headSHA string) (*Slice, error) {
	sl, err := d.sliceWithPR(sliceID)
	if err != nil {
		return nil, err
	}
	if headSHA == "" || sl.PR.HeadSHA != headSHA || (sl.Status != SlicePROpen && sl.Status != SliceInReview && sl.Status != SliceApproved) {
		return nil, fail(CodeConflict, "slice %s is not following active head %s", sliceID, headSHA)
	}
	return sl, nil
}

func (e *Engine) BranchUpdateRequested(ctx context.Context, actor, requestID, sliceID, headSHA, baseSHA string, attempt int) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl, err := d.mergeHead(sliceID, headSHA)
		if err != nil {
			return err
		}
		if d.s.Workstreams[sl.Workstream].MergeSettings().UpdateBehind == "approved" && (sl.Status != SliceApproved || sl.keptApproval.Standing || (sl.TriageAsk != nil && !sl.TriageAsk.Closed)) {
			return fail(CodeConflict, "branch updates wait for approval")
		}
		if attempt < 0 || (attempt == 0 && baseSHA != "") {
			return fail(CodeInvalid, "invalid branch-update attempt")
		}
		if (attempt > 0 && attempt != sl.BranchUpdates+1) || (attempt == 0 && sl.BranchUpdates > 0) {
			return fail(CodeConflict, "stale branch-update attempt")
		}
		if sl.BranchUpdate.MatchesUpdate(headSHA, baseSHA) {
			return fail(CodeConflict, "already attempted at this head and observed base")
		}
		d.emit(EvBranchUpdateRequested, mergeRequest{SliceID: sliceID, HeadSHA: headSHA, BaseSHA: baseSHA, Attempt: attempt})
		return nil
	})
}

func (a *HeadAttempt) MatchesUpdate(head, base string) bool {
	return a != nil && a.HeadSHA == head && (base == "" || a.BaseSHA == base || (a.BaseSHA == "" && !a.Refused && !a.Resolved))
}

func approvedFailure(sl *Slice) bool {
	return sl.Status == SliceApproved && sl.PR.HeadSHA == sl.PR.ApprovedSHA && sl.PR.ChecksRecorded && !sl.PR.ChecksGreen
}

func (e *Engine) ChecksRerunRequested(ctx context.Context, actor, requestID, sliceID, headSHA string, failedAt time.Time) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl, err := d.mergeHead(sliceID, headSHA)
		if err != nil {
			return err
		}
		if !approvedFailure(sl) {
			return fail(CodeConflict, "head is not approved with failing checks")
		}
		if sl.ChecksRerun != nil && sl.ChecksRerun.HeadSHA == headSHA {
			return fail(CodeConflict, "already attempted at this head")
		}
		d.emit(EvChecksRerunRequested, mergeRequest{SliceID: sliceID, HeadSHA: headSHA, FailedAt: failedAt})
		return nil
	})
}

func baseRework(reason string) bool {
	return reason == ResumeConflictsWithBase || reason == ResumeBehindBase || reason == ResumeBranchUpdateFailed
}

type ReworkOutcome struct {
	BaseSHA    string
	Attempt    int
	Permission bool
	TimedOut   bool
}

func (e *Engine) PRRework(ctx context.Context, actor, requestID, sliceID, headSHA, reason, detail string, outcome ReworkOutcome) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl, err := d.mergeHead(sliceID, headSHA)
		if err != nil {
			return err
		}
		if autoMergeInFlight(sl) {
			return fail(CodeConflict, "auto-merge attempt in flight")
		}
		if !baseRework(reason) && reason != ResumeChecksFailedAfterApproval {
			return fail(CodeInvalid, "invalid PR rework reason")
		}
		if (outcome != (ReworkOutcome{}) && reason != ResumeBranchUpdateFailed) || outcome.Attempt < 0 ||
			(outcome.Attempt == 0 && (outcome.Permission || outcome.BaseSHA != "")) || (outcome.Permission && outcome.TimedOut) {
			return fail(CodeInvalid, "invalid branch-update outcome")
		}
		if reason == ResumeBranchUpdateFailed {
			attempt := sl.BranchUpdate
			bound := attempt != nil && attempt.Seq == outcome.Attempt && attempt.HeadSHA == headSHA && attempt.BaseSHA == outcome.BaseSHA
			requiresBinding := outcome.Attempt > 0 || sl.BranchUpdates > 0 || outcome.TimedOut
			if (requiresBinding && (!bound || attempt.Refused)) || (bound && attempt.Resolved) {
				return fail(CodeConflict, "branch-update attempt %d is superseded", outcome.Attempt)
			}
		}
		if reason == ResumeChecksFailedAfterApproval && !approvedFailure(sl) {
			return fail(CodeConflict, "head is not approved with failing checks")
		}
		if err := ValidateReplyNotes([]ReviewReply{{Note: detail}}); err != nil {
			return err
		}
		request := mergeRequest{SliceID: sliceID, HeadSHA: headSHA, Reason: reason, Detail: detail,
			BaseSHA: outcome.BaseSHA, Attempt: outcome.Attempt, Permission: outcome.Permission, TimedOut: outcome.TimedOut}
		baseCapped := outcome.BaseSHA != "" && slices.Contains(sl.PermissionReworkBases, outcome.BaseSHA)
		if (outcome.Permission && outcome.BaseSHA == "") || (baseCapped && (outcome.Permission || outcome.TimedOut)) {
			d.emit(EvBranchUpdateRefused, request)
			return nil
		}
		if sl.Status == SliceApproved || sl.keptApproval.Standing {
			d.withdrawApproval(sl, headSHA)
		}
		d.closeTriageAsk(sl, reason)
		d.closeReviewAsks(sl.ID, reason)
		d.closeReplyAsks(sl.ID, reason)
		d.emit(EvPRReworkRequested, request)
		return nil
	})
}

func (e *Engine) MergeReadiness(ctx context.Context, actor, requestID, sliceID, repo string, number int, headSHA, link string, ready bool, reason string) (Result, error) {
	return e.mergeReadiness(ctx, actor, requestID, sliceID, repo, number, headSHA, link, ready, reason, "")
}

func (e *Engine) WithdrawMergeAsk(ctx context.Context, actor, requestID, sliceID, repo string, number int, headSHA, askID, reason string) (Result, error) {
	return e.mergeReadiness(ctx, actor, requestID, sliceID, repo, number, headSHA, "", false, reason, askID)
}

func (e *Engine) mergeReadiness(ctx context.Context, actor, requestID, sliceID, repo string, number int, headSHA, link string, ready bool, reason, askID string) (Result, error) {
	if err := e.CheckGitHubWrite(ctx, actor); err != nil {
		return Result{}, err
	}
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	var fence string
	var evidence []ApprovalEvidence
	var verificationErr error
	var validTarget bool
	e.View(func(s *State) {
		repo = s.CanonicalRepo(repo)
		sl := s.Slices[sliceID]
		validTarget = sl != nil && sl.PR != nil && sl.PR.Repo == repo && sl.PR.Number == number && sl.PR.HeadSHA == headSHA
	})
	if ready && validTarget && !e.Seen(requestID) {
		fence, evidence, verificationErr = e.liveApprovals(ctx, sliceID, "")
	}
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		repo = d.s.CanonicalRepo(repo)

		sl := d.s.Slices[sliceID]
		if sl == nil {
			return errUnknown("slice", sliceID)
		}
		it := d.s.Items[sl.ItemID]
		open := d.s.lastAsk(sl.ID, AskMerge)
		if askID != "" {
			if holdAsk := d.s.lastAsk(sl.ID, AskAutoMergeHold); holdAsk != nil && holdAsk.ID == askID {
				open = holdAsk
			}
		}
		if askID != "" && (sl.PR == nil || sl.PR.HeadSHA != headSHA || open == nil || open.Closed || open.ID != askID) {
			return nil
		}
		sub := Subject{Kind: SubjectSlice, ID: sl.ID}
		if sl.Status == SliceMerged || sl.Status == SliceDropped || it.Status == ItemDropped || it.Status == ItemDone || (sl.Status == SliceQueued && sl.Front) {
			switch {
			case sl.Status == SliceMerged:
				reason = "PR merged"
			case sl.Status == SliceDropped:
				reason = "slice dropped"
			case it.Status == ItemDropped:
				reason = "item dropped"
			case it.Status == ItemDone:
				reason = "item done"
			default:
				reason = "slice parked"
			}
			d.cancelAutoMergeHold(sl, reason)
			d.closeOpenFlags(sub, AskMerge, reason)
			return nil
		}
		if sl.PR == nil || sl.PR.Repo != repo || sl.PR.Number != number {
			return fail(CodeConflict, "PR %s#%d is not the recorded PR for slice %s", repo, number, sliceID)
		}
		if ready {
			reason = d.mergeReadinessBlocker(sl, it, headSHA)
			if reason == "" {
				if verificationErr != nil && !errors.Is(verificationErr, ErrApprovalDenied) {
					return fmt.Errorf("verify approval (retry): %w", verificationErr)
				}
				if fence != "" && fence != string(approvalSnapshotJSON(d.s, sliceID)) {
					return fail(CodeConflict, "approval evidence changed during verification")
				}
				if d.autoMergeEligible(sl, it, evidence) {
					d.startAutoMergeHold(sl, evidence)
					return nil
				}
				d.cancelAutoMergeHold(sl, "auto-merge eligibility lost")
				if open == nil || open.Closed {
					owner := it.Approver
					if owner == "" {
						owner = it.Owner
					}
					if owner == "" {
						owner = d.actor
					}
					link := mergePRLink(link, d.cfg.GitHubWebURL, repo, number)
					text := fmt.Sprintf("%s#%d is ready to merge: approved, checks green and up to date with its base. %s", repo, number, link)
					if fallback := d.autoMergeFallbackReason(sl, it, verificationErr); fallback != "" {
						text += fmt.Sprintf(" Not held for auto-merge: %s.", fallback)
					}
					d.raiseFlag(sub, AskMerge, owner, text)
				}
				return nil
			}
		}
		if reason == "" {
			reason = "no longer ready to merge"
		}
		d.cancelAutoMergeHold(sl, reason)
		d.closeOpenFlags(sub, AskMerge, reason)
		return nil
	})
}

func mergePRLink(link, base, repo string, number int) string {
	path := url.URL{Path: fmt.Sprintf("/%s/pull/%d", repo, number)}
	if u, err := url.Parse(link); err == nil && (u.Scheme == "https" || u.Scheme == "http") &&
		u.Hostname() != "" && u.User == nil && !u.ForceQuery && u.RawQuery == "" &&
		!strings.Contains(link, "#") && strings.EqualFold(u.Path, path.Path) {
		return link
	}
	if base == "" {
		base = "https://github.com"
	}
	return base + path.String()
}

func (d *decider) mergeReadinessBlocker(sl *Slice, it *Item, headSHA string) string {
	switch {
	case sl.keptApproval.Standing || (sl.TriageAsk != nil && !sl.TriageAsk.Closed):
		return "review triage pending"
	case sl.MergeHold != nil:
		return sl.MergeHold.Status()
	case sl.mergeHoldPending():
		return "merge hold awaiting blocker recheck"
	case sl.Status != SliceApproved || headSHA == "" || sl.PR.HeadSHA != headSHA || sl.PR.ApprovedSHA != headSHA:
		return "no longer ready: the current head is not approved"
	case !sl.PR.ChecksRecorded || !sl.PR.ChecksGreen:
		return "no longer ready: checks are not green"
	}
	var dependents []string
	for _, id := range it.Slices {
		sib := d.s.Slices[id]
		if status := sib.Status; status != SliceApproved && status != SliceMerged && status != SliceDropped {
			if !d.waitsBehind(sib, sl.ID) {
				return "no longer ready: not every slice of the item is approved"
			}
			dependents = append(dependents, id)
		}
	}
	if len(dependents) > 0 && !d.landsBeforeDependents(it) {
		return "no longer ready: waiting on a sibling that depends on this slice (" + strings.Join(dependents, ", ") + ")"
	}
	if it.Status == ItemAwaitingRelease || (it.Status == ItemReleasing && !it.HoldsRelease) || (!it.HoldsRelease && d.mergeNeedsReleaseSlot(sl, it)) {
		return "no longer ready: waiting for a release slot"
	}
	return ""
}

// WaitsBehind reports whether sib cannot be claimed until target merges, following unmerged or release-pending waits_on links.
func WaitsBehind(sib *Slice, target string, lookup func(string) *Slice) bool {
	seen := map[string]bool{}
	pending := slices.Clone(sib.WaitsOn)
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if id == target {
			return true
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		if dep := lookup(id); dep != nil && ((dep.Status != SliceMerged && dep.Status != SliceDropped) || dep.ReleasePending) {
			pending = append(pending, dep.WaitsOn...)
		}
	}
	return false
}

func (d *decider) waitsBehind(sib *Slice, target string) bool {
	return WaitsBehind(sib, target, func(id string) *Slice { return d.s.Slices[id] })
}

// heldBehind reports whether an unapproved sibling is excused from blocking sl's merge.
func (d *decider) heldBehind(sl, sib *Slice, it *Item) bool {
	return sib.Status != SliceApproved && sib.Status != SliceMerged && sib.Status != SliceDropped &&
		d.landsBeforeDependents(it) && d.waitsBehind(sib, sl.ID)
}

// Release-gated items keep waiting for every slice: an early merge would bypass the Release slot.
func (d *decider) landsBeforeDependents(it *Item) bool {
	return d.s.landsBeforeDependents(it)
}

func (s *State) landsBeforeDependents(it *Item) bool {
	return s.Workstreams[it.Workstream].MergeSettings().LandBeforeDependents && !s.releaseRequired(it)
}

func (d *decider) closeItemMergeAsks(it *Item, answer string) {
	for _, id := range it.Slices {
		d.cancelAutoMergeHold(d.s.Slices[id], answer)
		d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: id}, AskMerge, answer)
	}
}

func (d *decider) withdrawApproval(sl *Slice, headSHA string, prior ...string) {
	it := d.s.Items[sl.ItemID]
	releasing := (it.Status == ItemReleasing || it.SliceReleaseSlot) && !d.s.keepsReleaseSlot(it, sl.ID)
	d.closeItemMergeAsks(d.s.Items[sl.ItemID], "approval withdrawn")
	sha := sl.PR.ApprovedSHA
	if sha == "" {
		sha = sl.keptApproval.Head
	}
	if sha == "" && len(prior) > 0 {
		sha = prior[0]
	}
	d.emit(EvApprovalWithdrawn, approvalWithdrawn{SliceID: sl.ID, WithdrawnSHA: sha, HeadSHA: headSHA, ClearApproved: sl.keptApproval.Standing})
	if releasing {
		d.fillReleaseSlot(sl.Workstream)
	}
}

func (s MergeSettings) clone() MergeSettings {
	s.AutoTiers = slices.Clone(s.AutoTiers)
	s.Approvers = slices.Clone(s.Approvers)
	return s
}

func (s MergeSettings) ApproverMatches(login string) bool {
	return slices.Contains(s.Approvers, NormalizeBotLogin(login))
}

func (s MergeSettings) AutoTierAllowed(tier int) bool {
	return slices.Contains(s.AutoTiers, tier)
}

// ApprovalKind evaluates evidence without granting delegation on an unconfirmed tier.
// An empty kind is legacy, unverified evidence; allowed distinguishes it from refusal.
func (s MergeSettings) ApprovalKind(it Item, review ReviewSettings, approvers []string, login, authorType string, canWrite bool) (kind string, allowed bool) {
	if len(approvers) > 0 && !slices.Contains(approvers, login) {
		return "", false
	}
	listed := s.ApproverMatches(login)
	delegate := listed && it.PlanConfirmedTier && s.AutoTierAllowed(it.ConfirmedTier)
	if review.CanApprove(login) && authorType == "User" && canWrite {
		return "human", true
	}
	if delegate {
		return "delegate", true
	}
	if listed || !review.CanApprove(login) {
		return "", false
	}
	return "", true
}

// ClearConflictRework records a fix outside a run without asserting checks or review readiness.
func (e *Engine) ClearConflictRework(ctx context.Context, actor, requestID, sliceID, repo string, number int, expectedHeadSHA, headSHA, by string) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		repo = d.s.CanonicalRepo(repo)

		sl, err := d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
		if repo == "" || number <= 0 || expectedHeadSHA == "" || headSHA == "" {
			return fail(CodeInvalid, "a conflict fix needs a repo, a number, an expected prior head SHA and a head SHA")
		}
		if (sl.Status != SliceQueued && sl.Status != SliceStalled) || !sl.Rework || sl.ReworkReason != ResumeConflictsWithBase {
			return fail(CodeConflict, "slice %s is not waiting for conflicts_with_base rework (queued or stalled)", sl.ID)
		}
		if repo != sl.PR.Repo || number != sl.PR.Number {
			return fail(CodeConflict, "only the recorded PR can clear conflict rework for slice %s", sl.ID)
		}
		if expectedHeadSHA != sl.PR.HeadSHA {
			return fail(CodeConflict, "expected prior head %s but the PR head is %s", expectedHeadSHA, sl.PR.HeadSHA)
		}
		conflictHead := sl.FailedHead
		if conflictHead == "" {
			conflictHead = sl.PR.HeadSHA
		}
		if headSHA == conflictHead {
			return fail(CodeConflict, "the head %s is the one sent back for conflict rework", headSHA)
		}
		if headSHA != sl.PR.HeadSHA {
			d.emit(EvPROpened, prOpened{SliceID: sl.ID, Repo: repo, Number: number, HeadSHA: headSHA, AnyTime: true})
		}
		d.emit(EvReworkCleared, reworkFixed{SliceID: sl.ID, HeadSHA: headSHA, By: by})
		return nil
	})
}
