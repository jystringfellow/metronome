package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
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
}

func (p ReleaseSettings) Validate() error {
	switch p.ClaimTiers {
	case "2_and_3", "all", "none":
		return nil
	default:
		return fail(CodeInvalid, "release claim_tiers must be 2_and_3, all or none")
	}
}

func (ws Workstream) ReleaseSettings() ReleaseSettings {
	if ws.Release == nil {
		return ReleaseSettings{ClaimTiers: "2_and_3"}
	}
	return *ws.Release
}

type releaseSettingsSet struct {
	Workstream string          `json:"workstream"`
	Settings   ReleaseSettings `json:"settings"`
}

func (e *Engine) SetReleaseSettings(ctx context.Context, actor, requestID, workstream string, settings ReleaseSettings) (Result, error) {
	return e.manage(ctx, actor, requestID, workstream, func(d *decider, ws *Workstream) error {
		return d.setReleaseSettings(ws, settings)
	})
}

// SeedReleaseSettings applies trusted serve startup config and is not exposed over HTTP.
func (e *Engine) SeedReleaseSettings(ctx context.Context, actor string, settings map[string]ReleaseSettings) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot seed workstream release settings")
	}
	d := e.newDecider(e.clock(), actor, "")
	for _, name := range slices.Sorted(maps.Keys(settings)) {
		ws := d.s.Workstreams[name]
		if ws == nil {
			return Result{}, errUnknown("workstream", name)
		}
		if err := d.setReleaseSettings(ws, settings[name]); err != nil {
			return Result{}, err
		}
	}
	return e.commit(ctx, d)
}

func (d *decider) setReleaseSettings(ws *Workstream, settings ReleaseSettings) error {
	if err := settings.Validate(); err != nil {
		return err
	}
	if settings != ws.ReleaseSettings() {
		d.emit(EvWorkstreamReleaseSet, releaseSettingsSet{Workstream: ws.Name, Settings: settings})
	}
	return nil
}

func (d *decider) releaseRequired(it *Item) bool {
	switch d.s.Workstreams[it.Workstream].ReleaseSettings().ClaimTiers {
	case "none":
		return false
	case "all":
		return true
	default:
		return it.needsRelease()
	}
}

type ReleaseWait struct {
	Kind       string `json:"kind"`
	RunID      string `json:"run_id,omitempty"`
	Runner     string `json:"runner,omitempty"`
	FlagID     string `json:"flag_id,omitempty"`
	Owner      string `json:"owner,omitempty"`
	Dispatcher string `json:"dispatcher,omitempty"`
	Text       string `json:"text"`
}

func DispatcherReleaseWait(name string) *ReleaseWait {
	return &ReleaseWait{Kind: "dispatcher", Dispatcher: name, Text: fmt.Sprintf("Waiting for release dispatcher %s to claim it", name)}
}

func (s *State) releaseWait(it *Item) *ReleaseWait {
	if it.Status == ItemAwaitingRelease {
		used, limit := s.StageUsage(it.Workstream).Release, s.Workstreams[it.Workstream].Limits.Release
		return &ReleaseWait{Kind: "slot", Text: fmt.Sprintf("Waiting for a Release slot (%d of %d in use)", used, limit)}
	}
	if !it.HoldsRelease {
		return nil
	}
	for _, id := range it.Slices {
		if s.Slices[id].Status != SliceMerged {
			return nil
		}
	}
	if run := s.Runs[it.ReleaseRunID]; run != nil && !run.Closed {
		return &ReleaseWait{Kind: "run", RunID: run.ID, Runner: run.RunnerID, Text: fmt.Sprintf("Release run %s by %s", run.ID, run.RunnerID)}
	}
	if flag := s.Flags[it.ReleaseSignoff]; flag != nil && !flag.Closed {
		return &ReleaseWait{Kind: "verify", FlagID: flag.ID, Owner: flag.Owner, Text: fmt.Sprintf("Verify ask %s waiting on %s", flag.ID, flag.Owner)}
	}
	if flag := s.Flags[it.ReleaseFailure]; flag != nil && !flag.Closed {
		return &ReleaseWait{Kind: "failure", FlagID: flag.ID, Owner: flag.Owner, Text: fmt.Sprintf("Release failure ask %s waiting on %s", flag.ID, flag.Owner)}
	}
	if flags := s.openFlagsFor(Subject{Kind: SubjectItem, ID: it.ID}); len(flags) > 0 {
		flag := flags[0]
		return &ReleaseWait{Kind: "ask", FlagID: flag.ID, Owner: flag.Owner, Text: fmt.Sprintf("Ask %s waiting on %s blocks automatic release claims", flag.ID, flag.Owner)}
	}
	dispatchers := s.Workstreams[it.Workstream].Dispatchers
	for _, name := range slices.Sorted(maps.Keys(dispatchers)) {
		if dispatchers[name].Stage == "release" {
			return DispatcherReleaseWait(name)
		}
	}
	return &ReleaseWait{Kind: "unclaimed", Text: "No release runner is dispatching for this workstream"}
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
			for _, sl := range d.s.itemSlices(it.ID) {
				if sl.Status != SliceMerged {
					return fail(CodeConflict, "slice %s of item %s has not merged", sl.ID, it.ID)
				}
			}
			if it.ReleaseRunID != "" {
				return fail(CodeConflict, "item %s has release run %s", it.ID, it.ReleaseRunID)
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
		var it *Item
		if req.Item != "" {
			it = d.s.Items[req.Item]
			if it == nil {
				return errUnknown("item", req.Item)
			}
			if err := eligible(it); err != nil {
				return err
			}
		} else {
			var candidates []*Item
			for _, candidate := range d.s.Items {
				if eligible(candidate) == nil {
					candidates = append(candidates, candidate)
				}
			}
			if len(candidates) == 0 {
				return fail(CodeNoWork, "no eligible release items")
			}
			sort.Slice(candidates, func(i, j int) bool {
				a, b := candidates[i], candidates[j]
				if aBand, bBand := releaseClaimBand(a), releaseClaimBand(b); aBand != bBand {
					return aBand < bBand
				}
				if a.Rank != b.Rank {
					return a.Rank < b.Rank
				}
				return a.ID < b.ID
			})
			it = candidates[0]
		}
		runID := d.nextRunID()
		if f := d.s.Flags[it.ReleaseFailure]; f != nil && !f.Closed {
			d.emit(EvFlagResolved, flagResolved{FlagID: f.ID, Answer: "superseded by release claim " + runID, Resolution: flagClosedWithoutAnswer})
		}
		runAs, assignedTo, assignedBy := d.s.claimIdentity(it)
		d.emit(EvReleaseClaimed, itemClaimed{TokenHash: d.issueRunToken(runID), RunAs: runAs, AssignedTo: assignedTo, AssignedBy: assignedBy, Workstream: it.Workstream, RunID: runID, ItemID: it.ID, RunnerID: req.Runner, LeaseUntil: d.now.Add(d.cfg.Lease)})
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
	RunID  string `json:"run_id"`
	ItemID string `json:"item_id"`
	FlagID string `json:"flag_id,omitempty"`
	Source string `json:"source,omitempty"`
	ReleaseReport
}

type ReleaseOutcome struct {
	ReleaseReport
	At time.Time `json:"at"`
}

type releaseDone struct {
	ItemID  string `json:"item_id"`
	By      string `json:"by"`
	RunID   string `json:"run_id,omitempty"`
	Signoff string `json:"signoff,omitempty"`
}

func (e *Engine) ReportRelease(ctx context.Context, actor, requestID, runID string, report ReleaseReport) (Result, error) {
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		r, err := d.openRun(runID)
		if err != nil {
			return err
		}
		if r.Stage != "release" {
			return fail(CodeConflict, "run %s is not a release run", r.ID)
		}
		if err := report.Validate(); err != nil {
			return err
		}
		it := d.s.Items[r.ItemID]
		var flag flagRaised
		if report.Outcome == "failed" {
			report.Summary, report.Evidence = "", ""
			flag.Ask = AskDecide
			flag.Question = fmt.Sprintf("Release of %s failed: %s", it.ID, report.Reason)
		} else {
			report.Reason = ""
			if it.needsRelease() {
				flag.Ask = AskVerify
				flag.Question = fmt.Sprintf("Release of %s reported: %s (%s). Answer %q to finish; other answers are refused.", it.ID, report.Summary, report.Evidence, SignoffAnswer)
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
		d.emit(EvRunClosed, runClosed{RunID: r.ID, Reason: CloseReported})
		if flag.Ask != "" {
			d.emit(EvFlagRaised, flag)
		} else {
			d.finishRelease(it, r.ID, "")
		}
		return nil
	})
}

func (d *decider) finishRelease(it *Item, runID, signoff string) {
	d.emit(EvReleaseDone, releaseDone{ItemID: it.ID, By: d.actor, RunID: runID, Signoff: signoff})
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
	h := ReleaseHistory{Attempts: []ReleaseAttempt{}}
	it := s.Items[itemID]
	if it == nil {
		return h, false
	}
	for _, run := range s.Runs {
		if run.Stage != "release" || run.ItemID != it.ID || !run.Closed {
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
	return h, true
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
