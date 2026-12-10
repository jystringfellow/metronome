package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	EvWorkstreamReleaseSet = "workstream_release_set"
	EvReleaseClaimed       = "release_claimed"
	EvReleaseReported      = "release_reported"
	CloseReported          = "reported"
	SignoffAnswer          = "Signed off"
	releaseResumeLimit     = 2
)

type ReleaseSettings struct {
	ClaimTiers string `json:"claim_tiers"`
	SliceGate  bool   `json:"slice_gate,omitempty"`
}

func (p ReleaseSettings) Validate() error {
	return validateClaimTiers(p.ClaimTiers)
}

func validateClaimTiers(tiers string) error {
	switch tiers {
	case "2_and_3", "all", "none":
		return nil
	default:
		return fail(CodeInvalid, "release claim_tiers must be 2_and_3, all or none")
	}
}

type PartialReleaseSettings struct {
	ClaimTiers *string `json:"claim_tiers,omitempty"`
	SliceGate  *bool   `json:"slice_gate,omitempty"`
}

func (p PartialReleaseSettings) Validate() error {
	if p.ClaimTiers != nil {
		return validateClaimTiers(*p.ClaimTiers)
	}
	return nil
}

var defaultReleaseSettings = ReleaseSettings{ClaimTiers: "2_and_3"}

func (ws Workstream) ReleaseSettings() ReleaseSettings {
	return resolveSettings(releaseFields, defaultReleaseSettings, ws.settingDefaults().Release, ws.OwnRelease)
}

type releaseSettingsSet struct {
	Own        *[]string       `json:"own,omitempty"`
	Workstream string          `json:"workstream"`
	Settings   ReleaseSettings `json:"settings"`
}

func (e *Engine) SetReleaseSettings(ctx context.Context, actor, requestID, workstream string, partial PartialReleaseSettings) (Result, error) {
	return e.manage(ctx, actor, requestID, workstream, func(d *decider, ws *Workstream) error {
		if err := partial.Validate(); err != nil {
			return err
		}
		before := ws.ReleaseSettings()
		settings := resolveSettings(releaseFields, before, partial)
		if own, changed := settingsUpdate(releaseFields, ws.OwnRelease, partial, before, settings); changed {
			d.emit(EvWorkstreamReleaseSet, releaseSettingsSet{Workstream: workstream, Settings: settings, Own: own})
		}
		return nil
	})
}

func (d *decider) releaseRequired(it *Item) bool {
	return d.s.releaseRequired(it)
}

func (s *State) releaseRequired(it *Item) bool {
	switch s.Workstreams[it.Workstream].ReleaseSettings().ClaimTiers {
	case "none":
		return false
	case "all":
		return true
	default:
		return it.needsRelease()
	}
}

func (s *State) sliceGate(workstream string) bool {
	ws := s.Workstreams[workstream]
	return ws != nil && ws.ReleaseSettings().SliceGate
}

func (s *State) pendingSliceReleases(it *Item) []*Slice {
	var pending []*Slice
	for _, sl := range s.itemSlices(it.ID) {
		if sl.ReleasePending {
			pending = append(pending, sl)
		}
	}
	return pending
}

// keepsReleaseSlot reports whether a slot taken under the slice gate must survive an approval withdrawal.
func (s *State) keepsReleaseSlot(it *Item) bool {
	if !it.SliceReleaseSlot {
		return false
	}
	required := s.releaseRequired(it)
	for _, sl := range s.itemSlices(it.ID) {
		if sl.ReleasePending || (required && sl.Status == SliceMerged) {
			return true
		}
	}
	return false
}

func (s *State) clearWaitsOn(sl *Slice) {
	for _, sibling := range s.itemSlices(sl.ItemID) {
		if slices.Contains(sibling.WaitsOn, sl.ID) {
			sibling.WaitsOn = without(sibling.WaitsOn, sl.ID)
		}
	}
}

func (s *State) sliceReleased(sl *Slice) {
	sl.ReleasePending, sl.Released, sl.ReleaseFailure = false, true, ""
	s.clearWaitsOn(sl)
}

func (s *State) sliceWaitsFor(sl *Slice) []string {
	var waits []string
	for _, id := range sl.WaitsOn {
		if dep := s.Slices[id]; dep != nil && dep.Status == SliceMerged && dep.ReleasePending {
			waits = append(waits, "release of "+id)
		}
	}
	return waits
}

func (d *decider) mergeNeedsReleaseSlot(sl *Slice, it *Item) bool {
	if !d.s.sliceGate(it.Workstream) {
		return false
	}
	return sl.Release || (d.releaseRequired(it) && d.landsBeforeDependents(it) && d.landsAhead(sl, it))
}

func (d *decider) landsAhead(sl *Slice, it *Item) bool {
	ahead := false
	for _, id := range it.Slices {
		sib := d.s.Slices[id]
		if id == sl.ID || sib.Status == SliceApproved || sib.Status == SliceMerged || sib.Status == SliceDropped {
			continue
		}
		if !d.waitsBehind(sib, sl.ID) {
			return false
		}
		ahead = true
	}
	return ahead
}

func (d *decider) holdsReleaseSlot(it *Item) bool {
	return it.HoldsRelease || d.heldReleaseSlots[it.ID]
}

func (d *decider) holdReleaseSlot(it *Item) {
	if d.holdsReleaseSlot(it) || d.holdRelease || d.s.StageUsage(it.Workstream).Release+len(d.heldReleaseSlots) >= d.s.Workstreams[it.Workstream].Limits().Release {
		return
	}
	if d.heldReleaseSlots == nil {
		d.heldReleaseSlots = map[string]bool{}
	}
	d.heldReleaseSlots[it.ID] = true
	d.emit(EvReleaseSlotHeld, itemRef{ItemID: it.ID})
}

// releaseSlotIdle reports whether a slot an executing item took under the slice gate is no longer needed once skip is set aside.
func (d *decider) releaseSlotIdle(it *Item, skip string) bool {
	if !it.SliceReleaseSlot || !it.HoldsRelease || it.Status != ItemExecuting {
		return false
	}
	required := d.releaseRequired(it)
	for _, sib := range d.s.itemSlices(it.ID) {
		if sib.ID == skip {
			continue
		}
		if sib.ReleasePending || (required && sib.Status == SliceMerged) || (sib.Status == SliceApproved && d.mergeNeedsReleaseSlot(sib, it)) {
			return false
		}
	}
	return true
}

func (d *decider) freeReleaseSlot(it *Item) {
	d.emit(EvReleaseSlotFreed, itemRef{ItemID: it.ID})
	d.fillReleaseSlot(it.Workstream)
}

func (d *decider) wantsReleaseSlot(it *Item) bool {
	if it.Status != ItemExecuting || d.holdsReleaseSlot(it) {
		return false
	}
	if len(d.s.pendingSliceReleases(it)) > 0 {
		return true
	}
	for _, sl := range d.s.itemSlices(it.ID) {
		if sl.Status == SliceApproved && d.mergeNeedsReleaseSlot(sl, it) {
			return true
		}
	}
	return false
}

type sliceReleaseDone struct {
	ItemID  string `json:"item_id"`
	SliceID string `json:"slice_id"`
	By      string `json:"by"`
	FlagID  string `json:"flag_id,omitempty"`
}

func (d *decider) finishSliceRelease(it *Item, sl *Slice) {
	for _, other := range d.s.pendingSliceReleases(it) {
		if other.ID != sl.ID {
			return
		}
	}
	if it.Status != ItemExecuting || d.releaseRequired(it) {
		return
	}
	finished := true
	for _, sib := range d.s.itemSlices(it.ID) {
		if sib.Status != SliceMerged && sib.Status != SliceDropped {
			finished = false
			if sib.Status == SliceApproved && d.mergeNeedsReleaseSlot(sib, it) {
				return
			}
		}
	}
	if finished {
		d.emit(EvItemDone, itemDone{ItemID: it.ID, DroppedSlices: d.s.droppedSlices(it, "")})
		if it.HoldsRelease {
			d.fillReleaseSlot(it.Workstream)
		}
	} else if it.HoldsRelease {
		d.freeReleaseSlot(it)
	}
}

func errorMessage(err error) string {
	var flowErr *Error
	if errors.As(err, &flowErr) {
		return flowErr.Message
	}
	return err.Error()
}

func sliceReleaseFailureQuestion(sl *Slice, reason string) string {
	return fmt.Sprintf("Release of slice %s failed: %s. Its dependents keep waiting. Choose how to continue: %s. Answer with --choice CHOICE; a plain answer runs the slice release again.",
		sl.ID, reason, strings.Join(SliceReleaseChoices, ", "))
}

type ReleaseWait struct {
	Kind   string `json:"kind"`
	RunID  string `json:"run_id,omitempty"`
	Runner string `json:"runner,omitempty"`
	FlagID string `json:"flag_id,omitempty"`
	Owner  string `json:"owner,omitempty"`
	Text   string `json:"text"`
}

type ReleaseWaitRef struct {
	Kind   string `json:"kind"`
	RunID  string `json:"run_id,omitempty"`
	FlagID string `json:"flag_id,omitempty"`
}

func (wait ReleaseWait) Ref() ReleaseWaitRef {
	return ReleaseWaitRef{Kind: wait.Kind, RunID: wait.RunID, FlagID: wait.FlagID}
}

func (s *State) releaseWait(it *Item) *ReleaseWait {
	if !it.HoldsRelease || it.Status != ItemReleasing {
		return nil
	}
	for _, id := range it.Slices {
		if s.Slices[id].Status != SliceMerged && s.Slices[id].Status != SliceDropped {
			return nil
		}
	}
	if pending := s.pendingSliceReleases(it); len(pending) > 0 {
		return &ReleaseWait{Kind: "slice", Text: "Waiting on the release of slice " + pending[0].ID}
	}
	if run := s.Runs[it.ReleaseRunID]; run != nil && !run.Closed {
		return &ReleaseWait{Kind: "run", RunID: run.ID, Runner: run.RunnerID, Text: fmt.Sprintf("Release run %s by %s", run.ID, run.RunnerID)}
	}
	if flag := s.Flags[it.ReleaseSignoff]; flag != nil && !flag.Closed {
		return &ReleaseWait{Kind: "verify", FlagID: flag.ID, Owner: flag.Owner, Text: fmt.Sprintf("Verify ask %s waiting on %s", flag.ID, flag.Owner)}
	}
	if reason := s.releaseBlock(it); reason != "" {
		return &ReleaseWait{Kind: "blocked", Text: "Release cannot be claimed: " + reason}
	}
	return &ReleaseWait{Kind: "unclaimed", Text: "No release runner is dispatching for this workstream"}
}

func ReleaseSliceIDs(ids []string, dropped func(id string) bool) []string {
	var out []string
	for _, id := range ids {
		if !dropped(id) {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return ids
	}
	return out
}

func (s *State) releaseBlock(it *Item) string {
	ids := ReleaseSliceIDs(it.Slices, func(id string) bool { return s.Slices[id] != nil && s.Slices[id].Status == SliceDropped })
	for _, id := range ids {
		if sl := s.Slices[id]; sl == nil || sl.PR == nil {
			return fmt.Sprintf("release slice %s has no PR", id)
		}
	}
	return ""
}

type ReleaseClaimRequest struct {
	Runner     string `json:"runner_id"`
	Workstream string `json:"workstream,omitempty"`
	Item       string `json:"item_id,omitempty"`
	Assigned   bool   `json:"assigned,omitempty"`
}

type ReleaseClaim = ItemClaim

func ReleaseClaimFrom(r Result) (ReleaseClaim, bool) {
	return itemClaimFrom(r, EvReleaseClaimed, "release")
}

func releaseClaimBand(it *Item) int {
	switch {
	case it.ReleaseStalls >= releaseResumeLimit:
		return 2
	case it.ReleaseAttempts == 0:
		return 1
	default:
		return 0
	}
}

func (e *Engine) ClaimRelease(ctx context.Context, actor, requestID string, req ReleaseClaimRequest) (Result, error) {
	ctx = e.requirePermission(ctx, "claim", Subject{Kind: SubjectItem, ID: req.Item}, req.Workstream)
	return e.executeClaim(ctx, actor, requestID, req.Workstream, EvReleaseClaimed, func(d *decider) error {
		if req.Runner == "" {
			return fail(CodeInvalid, "runner ID is required")
		}
		if req.Workstream != "" && d.s.Workstreams[req.Workstream] == nil {
			return errUnknown("workstream", req.Workstream)
		}
		eligible := func(it *Item) error {
			if req.Workstream != "" && it.Workstream != req.Workstream {
				return fail(CodeConflict, "item %s is in workstream %s", it.ID, it.Workstream)
			}
			if it.Status != ItemReleasing || !it.HoldsRelease {
				return fail(CodeConflict, "item %s is %s and does not hold a release slot", it.ID, it.Status)
			}
			if pending := d.s.pendingSliceReleases(it); len(pending) > 0 {
				return fail(CodeConflict, "item %s waits on the release of slice %s", it.ID, pending[0].ID)
			}
			for _, sl := range d.s.itemSlices(it.ID) {
				if sl.Status != SliceMerged && sl.Status != SliceDropped {
					return fail(CodeConflict, "slice %s of item %s has not merged", sl.ID, it.ID)
				}
			}
			if it.ReleaseRunID != "" {
				return fail(CodeConflict, "item %s has release run %s", it.ID, it.ReleaseRunID)
			}
			if reason := d.s.releaseBlock(it); reason != "" {
				return fail(CodeConflict, "item %s cannot be released: %s", it.ID, reason)
			}
			for _, flag := range d.s.openFlagsFor(Subject{Kind: SubjectItem, ID: it.ID}) {
				if req.Item == "" || flag.ID != it.ReleaseFailure {
					return fail(CodeConflict, "item %s waits on ask %s", it.ID, flag.ID)
				}
			}
			if message := assignmentBlock(it, req.Runner, req.Assigned); message != "" {
				return fail(CodeConflict, "%s", message)
			}
			return nil
		}
		sliceEligible := func(it *Item, sl *Slice) error {
			if req.Workstream != "" && it.Workstream != req.Workstream {
				return fail(CodeConflict, "item %s is in workstream %s", it.ID, it.Workstream)
			}
			if it.Status == ItemDone || it.Status == ItemDropped {
				return fail(CodeConflict, "item %s is %s", it.ID, it.Status)
			}
			if !it.HoldsRelease {
				return fail(CodeConflict, "item %s does not hold a release slot for the release of slice %s", it.ID, sl.ID)
			}
			if sl.ReleaseRunID != "" {
				return fail(CodeConflict, "slice %s has release run %s", sl.ID, sl.ReleaseRunID)
			}
			for _, flag := range d.s.openFlagsFor(Subject{Kind: SubjectSlice, ID: sl.ID}) {
				if flag.Ask.Valid() {
					return fail(CodeConflict, "slice %s waits on ask %s", sl.ID, flag.ID)
				}
			}
			for _, flag := range d.s.openFlagsFor(Subject{Kind: SubjectItem, ID: it.ID}) {
				return fail(CodeConflict, "item %s waits on ask %s", it.ID, flag.ID)
			}
			if message := assignmentBlock(it, req.Runner, req.Assigned); message != "" {
				return fail(CodeConflict, "%s", message)
			}
			return nil
		}
		pendingTarget := func(it *Item) (*Slice, error) {
			var first error
			for _, sl := range d.s.pendingSliceReleases(it) {
				err := sliceEligible(it, sl)
				if err == nil {
					return sl, nil
				}
				if first == nil {
					first = fail(CodeConflict, "item %s waits on the release of slice %s: %s", it.ID, sl.ID, errorMessage(err))
				}
			}
			return nil, first
		}
		var it *Item
		var target *Slice
		if req.Item != "" {
			it = d.s.Items[req.Item]
			if it == nil {
				return errUnknown("item", req.Item)
			}
			if len(d.s.pendingSliceReleases(it)) > 0 && it.Status != ItemDone && it.Status != ItemDropped {
				sl, err := pendingTarget(it)
				if err != nil {
					return err
				}
				target = sl
			} else if err := eligible(it); err != nil {
				return err
			}
		} else {
			type candidate struct {
				it *Item
				sl *Slice
			}
			var candidates []candidate
			for _, item := range d.s.Items {
				if !d.mayContribute(ctx, item.Workstream) {
					continue
				}
				if sl, _ := pendingTarget(item); sl != nil {
					candidates = append(candidates, candidate{item, sl})
				} else if eligible(item) == nil {
					candidates = append(candidates, candidate{it: item})
				}
			}
			if len(candidates) == 0 {
				return fail(CodeNoWork, "no eligible release items")
			}
			sort.Slice(candidates, func(i, j int) bool {
				a, b := candidates[i].it, candidates[j].it
				if aBand, bBand := releaseClaimBand(a), releaseClaimBand(b); aBand != bBand {
					return aBand < bBand
				}
				if a.Rank != b.Rank {
					return a.Rank < b.Rank
				}
				return a.ID < b.ID
			})
			it, target = candidates[0].it, candidates[0].sl
		}
		pin, err := e.claimSkill(ctx)
		if err != nil {
			return err
		}
		runID := d.nextRunID()
		if target != nil {
			runAs, assignedTo, assignedBy := d.s.claimIdentity(it)
			d.emit(EvReleaseClaimed, itemClaimed{SkillPin: pin, BundleHash: claimBundleHash("release", it.Workstream, target.ID, pin), Dispatcher: DispatcherFrom(ctx), TokenHash: d.issueRunToken(runID), RunAs: runAs, AssignedTo: assignedTo, AssignedBy: assignedBy, Workstream: it.Workstream, RunID: runID, ItemID: it.ID, SliceID: target.ID, RunnerID: req.Runner, LeaseUntil: d.now.Add(d.cfg.Lease)})
			return nil
		}
		if f := d.s.Flags[it.ReleaseFailure]; f != nil && !f.Closed {
			d.emit(EvFlagResolved, flagResolved{FlagID: f.ID, Answer: "superseded by release claim " + runID, Resolution: flagClosedWithoutAnswer})
		}
		runAs, assignedTo, assignedBy := d.s.claimIdentity(it)
		d.emit(EvReleaseClaimed, itemClaimed{SkillPin: pin, BundleHash: claimBundleHash("release", it.Workstream, it.ID, pin), Dispatcher: DispatcherFrom(ctx), TokenHash: d.issueRunToken(runID), RunAs: runAs, AssignedTo: assignedTo, AssignedBy: assignedBy, Workstream: it.Workstream, RunID: runID, ItemID: it.ID, RunnerID: req.Runner, LeaseUntil: d.now.Add(d.cfg.Lease)})
		return nil
	})
}

type ReleaseReport struct {
	Outcome  string `json:"outcome"`
	Summary  string `json:"summary,omitempty"`
	Evidence string `json:"evidence,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

func (p ReleaseReport) Validate() error {
	for _, field := range []struct{ name, text string }{{"summary", p.Summary}, {"evidence", p.Evidence}, {"reason", p.Reason}} {
		if ValidateReplyNotes([]ReviewReply{{Note: field.text}}) != nil {
			return fail(CodeInvalid, "release %s must be single-line text of at most 500 bytes", field.name)
		}
		if HoldsRunToken(field.text) {
			return fail(CodeInvalid, "release %s must not contain a run credential", field.name)
		}
	}
	switch p.Outcome {
	case "released":
		evidence, err := url.Parse(p.Evidence)
		if strings.TrimSpace(p.Summary) == "" || err != nil || evidence.Hostname() == "" || evidence.User != nil || (evidence.Scheme != "https" && evidence.Scheme != "http") {
			return fail(CodeInvalid, "a released outcome needs a summary and an absolute HTTP(S) evidence URL without credentials")
		}
	case "failed":
		if strings.TrimSpace(p.Reason) == "" {
			return fail(CodeInvalid, "a failed outcome needs a reason")
		}
	default:
		return fail(CodeInvalid, "release outcome must be released or failed")
	}
	return nil
}

type releaseReported struct {
	RunID   string `json:"run_id"`
	ItemID  string `json:"item_id"`
	SliceID string `json:"slice_id,omitempty"`
	FlagID  string `json:"flag_id,omitempty"`
	Source  string `json:"source,omitempty"`
	ReleaseReport
}

type ReleaseOutcome struct {
	ReleaseReport
	At time.Time `json:"at"`
}

type releaseDone struct {
	DroppedSlices []string        `json:"dropped_slices,omitempty"`
	ItemID        string          `json:"item_id"`
	By            string          `json:"by"`
	RunID         string          `json:"run_id,omitempty"`
	Signoff       string          `json:"signoff,omitempty"`
	ExpectedWait  *ReleaseWaitRef `json:"expected_wait,omitempty"`
}

func (e *Engine) ReportRelease(ctx context.Context, actor, requestID, runID string, report ReleaseReport) (Result, error) {
	return e.ReportReleaseWithConfirmation(ctx, actor, requestID, runID, report, false)
}

func (e *Engine) ReportReleaseWithConfirmation(ctx context.Context, actor, requestID, runID string, report ReleaseReport, remoteTerminated bool) (Result, error) {
	ctx = e.requirePermission(ctx, "run", Subject{ID: runID}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		r, err := d.openRun(runID)
		if err != nil {
			return err
		}
		if r.Stage != "release" {
			return fail(CodeConflict, "run %s is not a release run", r.ID)
		}
		if r.ReleaseSlice != "" {
			return d.reportSliceRelease(ctx, r, report, remoteTerminated)
		}
		it := d.s.Items[r.ItemID]
		if it == nil || it.ReleaseRunID != r.ID {
			return fail(CodeConflict, "release run %s no longer holds item %s", r.ID, r.ItemID)
		}
		if err := report.Validate(); err != nil {
			return err
		}
		var flag flagRaised
		if report.Outcome == "failed" {
			report.Summary = ""
			flag.Ask = AskDecide
			flag.Question = releaseFailureQuestion(it, report.Reason)
		} else {
			report.Reason = ""
			if it.needsRelease() {
				flag.Ask = AskVerify
				flag.CriteriaRevision = it.CriteriaRevision
				flag.Question = fmt.Sprintf("Release of %s reported: %s (%s). Answer %q to finish; other answers are refused.", it.ID, report.Summary, report.Evidence, SignoffAnswer)
				flag.Question += fmt.Sprintf(" Criteria revision %d: %q", it.CriteriaRevision, it.Criteria)
				if it.CriteriaRevisedBy != "" {
					flag.Question += fmt.Sprintf(" Revised by %s: %s", it.CriteriaRevisedBy, it.CriteriaRevisedReason)
				}
			}
		}
		if flag.Ask != "" {
			flag.FlagID, flag.Subject, flag.Owner = d.nextFlagID(), Subject{Kind: SubjectItem, ID: it.ID}, it.Owner
		}
		source := proposalClaimant
		if d.runGrant.RunID == r.ID {
			source = proposalRun
		}
		d.emit(EvReleaseReported, releaseReported{RunID: r.ID, ItemID: it.ID, FlagID: flag.FlagID, Source: source, ReleaseReport: report})
		d.emit(EvRunClosed, runClosed{RunID: r.ID, Reason: CloseReported, RemoteTerminated: confirmedDispatcherTermination(ctx, r, remoteTerminated, true)})
		if flag.Ask != "" {
			d.emit(EvFlagRaised, flag)
		} else {
			d.finishRelease(it, r.ID, "", nil)
		}
		return nil
	})
}

func (d *decider) reportSliceRelease(ctx context.Context, r *Run, report ReleaseReport, remoteTerminated bool) error {
	it, sl := d.s.Items[r.ItemID], d.s.Slices[r.ReleaseSlice]
	if it == nil || sl == nil || sl.ReleaseRunID != r.ID {
		return fail(CodeConflict, "release run %s no longer holds slice %s", r.ID, r.ReleaseSlice)
	}
	if err := report.Validate(); err != nil {
		return err
	}
	var flag flagRaised
	if report.Outcome == "failed" {
		report.Summary = ""
		flag = flagRaised{FlagID: d.nextFlagID(), Subject: Subject{Kind: SubjectSlice, ID: sl.ID}, Ask: AskDecide, Owner: it.Owner, Question: sliceReleaseFailureQuestion(sl, report.Reason)}
	} else {
		report.Reason = ""
	}
	source := proposalClaimant
	if d.runGrant.RunID == r.ID {
		source = proposalRun
	}
	d.emit(EvReleaseReported, releaseReported{RunID: r.ID, ItemID: it.ID, SliceID: sl.ID, FlagID: flag.FlagID, Source: source, ReleaseReport: report})
	d.emit(EvRunClosed, runClosed{RunID: r.ID, Reason: CloseReported, RemoteTerminated: confirmedDispatcherTermination(ctx, r, remoteTerminated, true)})
	if flag.Ask != "" {
		d.emit(EvFlagRaised, flag)
	} else {
		d.finishSliceRelease(it, sl)
	}
	return nil
}

func (d *decider) finishRelease(it *Item, runID, signoff string, expected *ReleaseWaitRef) {
	d.emit(EvReleaseDone, releaseDone{ItemID: it.ID, By: d.actor, RunID: runID, Signoff: signoff, ExpectedWait: expected, DroppedSlices: d.s.droppedSlices(it, "")})
	d.fillReleaseSlot(it.Workstream)
}

type ReleaseAttempt struct {
	RunID             string      `json:"run_id"`
	Runner            string      `json:"runner"`
	ClaimedAt         time.Time   `json:"claimed_at"`
	ClosedAt          time.Time   `json:"closed_at"`
	FailureResolution *HistoryAsk `json:"failure_resolution,omitempty"`
	ReleaseReport
}

type ReleaseHistory struct {
	Attempts []ReleaseAttempt `json:"attempts"`
}

func (s *State) ReleaseHistoryOf(itemID string) (ReleaseHistory, bool) {
	it := s.Items[itemID]
	if it == nil {
		return ReleaseHistory{Attempts: []ReleaseAttempt{}}, false
	}
	return s.releaseHistory(func(run *Run) bool { return run.ItemID == it.ID && run.ReleaseSlice == "" }), true
}

func (s *State) SliceReleaseHistoryOf(sliceID string) (ReleaseHistory, bool) {
	if s.Slices[sliceID] == nil {
		return ReleaseHistory{Attempts: []ReleaseAttempt{}}, false
	}
	return s.releaseHistory(func(run *Run) bool { return run.ReleaseSlice == sliceID }), true
}

func (s *State) releaseHistory(match func(*Run) bool) ReleaseHistory {
	h := ReleaseHistory{Attempts: []ReleaseAttempt{}}
	for _, run := range s.Runs {
		if run.Stage != "release" || !run.Closed || !match(run) {
			continue
		}
		attempt := ReleaseAttempt{RunID: run.ID, Runner: run.RunnerID, ClaimedAt: run.StartedAt, ClosedAt: run.ClosedAt}
		if run.ReleaseOutcome != nil {
			attempt.ReleaseReport = run.ReleaseOutcome.ReleaseReport
		}
		if f := s.Flags[run.ReleaseFailure]; f != nil && f.Closed {
			attempt.FailureResolution = &HistoryAsk{ID: f.ID, Type: f.Ask, Question: f.Question, Answer: f.Answer, AnsweredBy: f.AnsweredBy, AnsweredAt: f.AnsweredAt.UTC()}
		}
		h.Attempts = append(h.Attempts, attempt)
	}
	sort.Slice(h.Attempts, func(i, j int) bool {
		a, b := h.Attempts[i], h.Attempts[j]
		if len(a.RunID) != len(b.RunID) {
			return len(a.RunID) < len(b.RunID)
		}
		return a.RunID < b.RunID
	})
	return h
}

func (s *State) applyReleaseReported(e Event) error {
	var p releaseReported
	if err := json.Unmarshal(e.Data, &p); err != nil {
		return err
	}
	it, run := s.Items[p.ItemID], s.Runs[p.RunID]
	if it == nil {
		return errUnknown("item", p.ItemID)
	}
	if run == nil {
		return errUnknown("run", p.RunID)
	}
	run.ReleaseOutcome = &ReleaseOutcome{ReleaseReport: p.ReleaseReport, At: e.At}
	if p.SliceID != "" {
		sl := s.Slices[p.SliceID]
		if sl == nil {
			return errUnknown("slice", p.SliceID)
		}
		sl.LastRelease = run.ReleaseOutcome
		if p.Outcome == "failed" {
			sl.ReleaseFailure, run.ReleaseFailure = p.FlagID, p.FlagID
		} else {
			s.sliceReleased(sl)
		}
		return nil
	}
	it.LastRelease, it.LastReleaseRun = run.ReleaseOutcome, run.ID
	it.ReleaseStalls = 0
	if p.Outcome == "failed" {
		it.ReleaseFailure, run.ReleaseFailure = p.FlagID, p.FlagID
	} else {
		it.ReleaseSignoff, it.ReleaseReporter = p.FlagID, e.Actor
		it.ReleaseVerified = p.Source == proposalRun || p.Source == ""
	}
	return nil
}
