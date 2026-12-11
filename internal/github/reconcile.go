package github

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

type Action struct {
	reconsiderationKey string
	AdoptionText       string
	ReplyText          string
	CommandText        string
	Event              string
	RequestID          string
	Request            api.GitHubRequest
}

func (a Action) String() string {
	r := a.Request
	switch a.Event {
	case "review-approvals":
		if r.ReviewDecision == nil {
			return fmt.Sprintf("%s recorded %d eligible approvals; GitHub review decision unknown", r.SliceID, len(r.Approvals))
		}
		return fmt.Sprintf("%s recorded %d eligible approvals; GitHub review decision %s", r.SliceID, len(r.Approvals), *r.ReviewDecision)
	case "approval-withdrawn":
		return r.SliceID + " approval withdrawn: GitHub requires further review"
	case "human-review":
		return fmt.Sprintf("%s ready for human review on %s#%d", r.SliceID, r.Repo, r.Number)
	case "human-review-unready":
		return r.SliceID + " no longer ready for human review: " + r.Reason
	case "merge-ready":
		if r.Success {
			return r.SliceID + " ready to merge"
		}
		return r.SliceID + " no longer ready to merge: " + r.Reason
	case "pr-rework":
		return strings.TrimSpace(fmt.Sprintf("%s back to rework: %s at %s %s", r.SliceID, strings.ReplaceAll(r.Reason, "_", " "), short(r.HeadSHA), r.Detail))
	case "branch-update-refused":
		return r.SliceID + " " + updateRefusal(r.HeadSHA, r.BaseSHA, r.Detail)
	case "branch-update", "checks-rerun":
		return fmt.Sprintf("%s %s at %s", r.SliceID, a.Event, short(r.HeadSHA))
	case "adopted":
		return a.AdoptionText
	case "pr-opened":
		return fmt.Sprintf("%s pr-opened %s#%d at %s", r.SliceID, r.Repo, r.Number, short(r.HeadSHA))
	case "checks":
		result := "failed"
		if r.Success {
			result = "green"
		}
		return fmt.Sprintf("%s checks %s at %s", r.SliceID, result, short(r.HeadSHA))
	case "approved":
		return fmt.Sprintf("%s approved by %s at %s", r.SliceID, r.By, short(r.HeadSHA))
	case "changes-requested":
		return fmt.Sprintf("%s changes requested by %s", r.SliceID, r.By)
	case "review-rework":
		if r.Trigger == "triage" {
			return fmt.Sprintf("%s triage: %d comments need a reply or a fix", r.SliceID, len(r.Comments))
		}
		if r.Trigger == "command" {
			return fmt.Sprintf("%s rework requested by %s with %s", r.SliceID, r.By, a.CommandText)
		}
		return fmt.Sprintf("%s rework after %d quiet comments", r.SliceID, len(r.Comments))
	case "review-command":
		return fmt.Sprintf("%s review command %s by %s recorded", r.SliceID, r.Command.CommandID, r.Command.Author)
	case "review-replies":
		return a.ReplyText
	case "rework-cleared":
		text := fmt.Sprintf("%s conflict rework cleared at %s, awaiting checks and review", r.SliceID, short(r.HeadSHA))
		if r.By != "" {
			text += " by " + r.By
		}
		return text
	case "rework-fixed":
		if r.ReworkEvent != "" && (r.ReviewDecision == nil || *r.ReviewDecision == "" || *r.ReviewDecision == "APPROVED") {
			return fmt.Sprintf("%s approval restored at %s, checks green again after approval", r.SliceID, short(r.HeadSHA))
		}
		text := fmt.Sprintf("%s back in review at %s, fixed outside a run", r.SliceID, short(r.HeadSHA))
		if r.By != "" {
			text += " by " + r.By
		}
		return text
	case "merged":
		if r.By != "" {
			return fmt.Sprintf("%s merged by %s, who approves it", r.SliceID, r.By)
		}
	}
	return r.SliceID + " " + a.Event
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func Tracked(sl flow.Slice) bool {
	if sl.Status == flow.SliceDropped {
		return false
	}
	if sl.PR != nil && (len(sl.PendingReplies) > 0 || len(sl.PendingCriteriaSync) > 0) {
		return true
	}
	if sl.Branch == "" || sl.Repo == "" {
		return false
	}
	switch sl.Status {
	case flow.SliceSubmitted, flow.SlicePROpen, flow.SliceInReview, flow.SliceApproved:
		return true
	}
	return sl.PR != nil && reworking(sl.Status)
}

func reworking(status flow.SliceStatus) bool {
	switch status {
	case flow.SliceQueued, flow.SliceRunning, flow.SliceFlagged, flow.SliceStalled:
		return true
	}
	return false
}

func canMergeRework(sl flow.Slice) bool {
	return sl.Rework && (sl.Status == flow.SliceQueued || sl.Status == flow.SliceStalled || sl.Status == flow.SliceRunning)
}

func Reconcile(sl flow.Slice, snap *Snapshot) (actions []Action, notes []string) {
	return ReconcileWith(sl, snap, flow.DefaultMergeSettings())
}

func ReconcileWith(sl flow.Slice, snap *Snapshot, settings flow.MergeSettings) (actions []Action, notes []string) {
	return reconcile(sl, snap, settings, flow.DefaultReviewSettings(), false)
}

type reconcilePhase int

const (
	phaseAll reconcilePhase = iota
	phaseLifecycle
	phaseVerdicts
)

const recoveryHold = "checks green again at %s after approval; approval restore held until review data is complete"
const reviewListHold = "review list incomplete; approval and change requests held"

func reconcile(sl flow.Slice, snap *Snapshot, settings flow.MergeSettings, review flow.ReviewSettings, discovered bool) ([]Action, []string) {
	return reconcileInPhase(sl, snap, settings, review, discovered, phaseAll)
}

func reconcileInPhase(sl flow.Slice, snap *Snapshot, settings flow.MergeSettings, review flow.ReviewSettings, discovered bool, phase reconcilePhase, policies ...approvalPolicy) (actions []Action, notes []string) {
	if sl.Status == flow.SliceDropped || snap == nil || (sl.Status == flow.SliceMerged && snap.State == PRMerged) {
		return nil, nil
	}
	pr := snap.Repo + "#" + fmt.Sprint(snap.Number)
	appendNote := func(format string, args ...any) {
		notes = append(notes, sl.ID+" "+pr+": "+fmt.Sprintf(format, args...))
	}
	if snap.State == PROpen && snap.ReviewDecisionUnknown {
		appendNote("GitHub review decision unavailable; open-PR reports held, retrying next round")
		return actions, notes
	}
	base := api.GitHubRequest{SliceID: sl.ID, Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA}
	if !snap.ReviewDecisionUnknown {
		decision := snap.ReviewDecision
		base.ReviewDecision = &decision
	}
	id := func(fact string) string {
		return fmt.Sprintf("github:%s:%s:%s", sl.ID, pr, fact)
	}
	add := func(event, fact string, req api.GitHubRequest) {
		verdict := event == "approved" || event == "changes-requested" || (event == "rework-fixed" && req.ReworkEvent != "")
		if (phase == phaseLifecycle && verdict) || (phase == phaseVerdicts && !verdict) {
			return
		}
		actions = append(actions, Action{Event: event, RequestID: id(fact), Request: req})
	}
	note := func(format string, args ...any) {
		if phase != phaseVerdicts {
			appendNote(format, args...)
		}
	}
	recordVerdicts := func(green bool) {
		if phase != phaseLifecycle {
			recordReviews(sl, snap, base, green, review.CanApprove, add, appendNote, policies...)
		}
	}

	known := sl.PR != nil && sl.PR.Repo == snap.Repo && sl.PR.Number == snap.Number
	discoveredMerge := discovered && snap.State == PRMerged && discovers(sl)
	hasMergeTimes := !sl.SubmittedAt.IsZero() && !snap.MergedAt.IsZero()
	mergedAfterSubmit := hasMergeTimes && snap.MergedAt.After(sl.SubmittedAt)
	if snap.State != PROpen && !known && !(discoveredMerge && mergedAfterSubmit) {
		if discoveredMerge && hasMergeTimes {
			note("PR on branch %s merged at %s, not after this slice was submitted at %s; Metronome never recorded it for this slice; nothing recorded", sl.Branch, snap.MergedAt.Format(time.RFC3339Nano), sl.SubmittedAt.Format(time.RFC3339Nano))
		} else {
			note("the only PR on branch %s is %s, which Metronome never recorded for this slice; nothing recorded", sl.Branch, strings.ToLower(string(snap.State)))
		}
		return actions, notes
	}
	status := sl.Status
	var recorded flow.PR
	if known {
		recorded = *sl.PR
	}
	if reworking(sl.Status) {
		waiting := (sl.Status == flow.SliceQueued || sl.Status == flow.SliceStalled) && sl.Rework && known
		newReworkHead := waiting && snap.HeadSHA != sl.PR.HeadSHA
		fixable := newReworkHead && snap.HeadChecks == ChecksSuccess
		sameHeadGreen := waiting && sl.FailedHead == sl.PR.HeadSHA && snap.HeadSHA == sl.PR.HeadSHA &&
			snap.State == PROpen && !snap.Draft && snap.HeadChecks == ChecksSuccess
		if canMergeRework(sl) && known && snap.State == PRMerged && snap.MergedBy != "" {
			req := base
			req.By, req.PushedBy, req.ChecksGreen = snap.MergedBy, snap.HeadAuthor, snap.HeadChecks == ChecksSuccess
			req.MergeCommit, req.MergedAt = snap.MergeCommit, snap.MergedAt
			add("merged", "merged", req)
			if fixable && snap.HeadAuthor == "" {
				note("GitHub does not say who pushed %s; recorded without a pusher", short(snap.HeadSHA))
			}
			return actions, notes
		}
		if waiting && sl.ReworkReason == flow.ResumeConflictsWithBase && snap.State == PROpen {
			conflictHead := sl.FailedHead
			if conflictHead == "" {
				conflictHead = sl.PR.HeadSHA
			}
			if snap.Draft || snap.HeadSHA == "" || snap.HeadSHA == conflictHead {
				return actions, notes
			}
			if snap.unknown() {
				note("GitHub is still computing mergeability; retrying next round")
				return actions, notes
			}
			if snap.Mergeable != "MERGEABLE" || snap.MergeState == "DIRTY" {
				return actions, notes
			}
			req := base
			req.ExpectedHeadSHA, req.By = sl.PR.HeadSHA, snap.HeadAuthor
			add("rework-cleared", fmt.Sprintf("conflict-cleared:%s:v%d", snap.HeadSHA, sl.Version), req)
			if snap.HeadAuthor == "" {
				note("GitHub does not say who pushed %s; recorded without a pusher", short(snap.HeadSHA))
			}
			status = flow.SlicePROpen
			if recorded.HeadSHA != snap.HeadSHA {
				recorded = flow.PR{Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA}
			}
		} else {
			if fixable && snap.State == PROpen && !snap.Draft {
				req := base
				req.By = snap.HeadAuthor
				add("rework-fixed", fmt.Sprintf("fixed:%s:v%d", snap.HeadSHA, sl.Version), req)
				if snap.HeadAuthor == "" {
					note("GitHub does not say who pushed %s; recorded without a pusher", short(snap.HeadSHA))
				}
				recordVerdicts(true)
				return actions, notes
			}
			if sameHeadGreen && sl.ReworkReason == flow.ResumeChecksFailed {
				add("rework-fixed", fmt.Sprintf("fixed:%s:v%d", snap.HeadSHA, sl.Version), base)
				recordVerdicts(true)
				return actions, notes
			}
			if sameHeadGreen && sl.ReworkReason == flow.ResumeChecksFailedAfterApproval && sl.ReworkEvent != "" {
				if phase == phaseLifecycle {
					return actions, notes
				}
				switch {
				case snap.ReviewsIncomplete:
					appendNote(recoveryHold, short(snap.HeadSHA))
				case snap.unknown():
					appendNote("checks are green again at %s after approval, but GitHub is still computing mergeability; retrying next round", short(snap.HeadSHA))
				case snap.conflicting() && settings.OnConflict == "rework":
					appendNote("checks are green again at %s, but the PR conflicts with its base; approval stays withdrawn and rework stands", short(snap.HeadSHA))
				case snap.behind() && settings.OnBehind == "rework":
					appendNote("checks are green again at %s, but the PR is behind its base; approval stays withdrawn and rework stands", short(snap.HeadSHA))
				default:
					req := base
					req.ReworkEvent = sl.ReworkEvent
					add("rework-fixed", fmt.Sprintf("checks-recovered:%s:v%d", snap.HeadSHA, sl.Version), req)
				}
				return actions, notes
			}
			decision := "nothing recorded, and a person must decide, for example drop the item or reopen the work"
			switch snap.State {
			case PROpen:
				if newReworkHead && !snap.Draft && snap.HeadChecks == ChecksNone {
					note("no checks reported on %s; a slice waiting for rework returns to review only on green checks", short(snap.HeadSHA))
				}
			case PRMerged:
				if snap.MergedBy == "" {
					note("merged while the slice is %s for rework, but GitHub does not say who merged it; %s", sl.Status, decision)
				} else {
					note("merged by %s while the slice is %s for rework; Metronome does not record a merge during rework; %s", snap.MergedBy, sl.Status, decision)
				}
			case PRClosed:
				note("closed without merging while the slice is %s for rework; %s", sl.Status, decision)
			}
			return actions, notes
		}
	}
	switch snap.State {
	case PRClosed:
		note("closed without merging; nothing recorded")
		return actions, notes
	case PRMerged:
		if sl.Status == flow.SliceApproved {
			if sl.PR.HeadSHA == snap.HeadSHA {
				add("merged", "merged", api.GitHubRequest{SliceID: sl.ID, Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA, MergeCommit: snap.MergeCommit, MergedAt: snap.MergedAt})
				return actions, notes
			}
			if snap.MergedBy == "" {
				note("merged at %s, not the approved head %s, and GitHub does not say who merged it; nothing recorded", short(snap.HeadSHA), short(sl.PR.HeadSHA))
				return actions, notes
			}
		}
		switch sl.Status {
		case flow.SliceSubmitted, flow.SlicePROpen, flow.SliceInReview, flow.SliceApproved:
			if snap.MergedBy == "" {
				note("merged before approval, but GitHub does not say who merged it; nothing recorded")
				return actions, notes
			}
			if sl.Status == flow.SliceSubmitted || sl.PR.HeadSHA != snap.HeadSHA {
				add("pr-opened", fmt.Sprintf("opened:%s:v%d", snap.HeadSHA, sl.Version), base)
			}
			add("merged", "merged", api.GitHubRequest{SliceID: sl.ID, Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA, By: snap.MergedBy, MergeCommit: snap.MergeCommit, MergedAt: snap.MergedAt})
		default:
			note("merged while %s in Metronome; nothing recorded", sl.Status)
		}
		return actions, notes
	}

	if status == flow.SliceApproved && sl.PR.HeadSHA == snap.HeadSHA && !known {
		note("PR #%d on the branch is at the approved head; nothing recorded", snap.Number)
		return actions, notes
	}
	if !known || status == flow.SliceSubmitted || recorded.HeadSHA != snap.HeadSHA {
		add("pr-opened", fmt.Sprintf("opened:%s:v%d", snap.HeadSHA, sl.Version), base)
		if status == flow.SliceApproved {
			note("head moved from %s to %s after approval; recording it withdraws the approval", short(sl.PR.HeadSHA), short(snap.HeadSHA))
		}
		if status == flow.SliceSubmitted || status == flow.SliceApproved {
			status = flow.SlicePROpen
		}
		recorded = flow.PR{Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA}
	}
	mergeable := !snap.Draft && !snap.unknown() && (status == flow.SlicePROpen || status == flow.SliceInReview || status == flow.SliceApproved)
	if snap.unknown() {
		note("GitHub is still computing mergeability; retrying next round")
	}
	rework := func(reason string) {
		req := base
		req.Reason = reason
		add("pr-rework", reworkFact(sl, reason, snap.HeadSHA), req)
	}
	if mergeable && snap.conflicting() && settings.OnConflict == "rework" {
		rework(flow.ResumeConflictsWithBase)
		return actions, notes
	}
	if mergeable && snap.behind() && settings.OnBehind == "rework" && status != flow.SliceApproved {
		rework(flow.ResumeBehindBase)
		return actions, notes
	}

	if status == flow.SliceApproved && known && recorded.HeadSHA == snap.HeadSHA && !snap.ReviewsIncomplete && !snap.ReviewDecisionUnknown && snap.ReviewDecision == "REVIEW_REQUIRED" {
		req := base
		req.SliceVersion = sl.Version
		add("approval-withdrawn", fmt.Sprintf("approval-withdrawn:%s:v%d", snap.HeadSHA, sl.Version), req)
		return actions, notes
	}

	switch snap.HeadChecks {
	case ChecksSuccess, ChecksFailure:
		success := snap.HeadChecks == ChecksSuccess
		if !recorded.ChecksRecorded || recorded.ChecksGreen != success {
			req := base
			req.Success = success
			req.Ready = success && !snap.Draft
			add("checks", fmt.Sprintf("checks:%s:%s:v%d", snap.HeadSHA, snap.HeadChecks, sl.Version), req)
			recorded.ChecksRecorded, recorded.ChecksGreen = true, success
		}
		if !success && (status == flow.SlicePROpen || status == flow.SliceInReview) {
			return actions, notes
		}
	case ChecksPending:
		if status == flow.SlicePROpen && sl.ReviewHold != nil && !snap.Draft && recorded.ChecksRecorded && recorded.ChecksGreen {
			add("pr-opened", fmt.Sprintf("opened:%s:v%d", snap.HeadSHA, sl.Version), base)
		}
	case ChecksNone:
		if status != flow.SliceApproved {
			note("no checks reported on %s; a slice moves into review only on green checks", short(snap.HeadSHA))
		}
	}
	if status == flow.SliceApproved {
		if mergeable && snap.HeadChecks == ChecksFailure && settings.OnRedAfterApproval == "rework" {
			rework(flow.ResumeChecksFailedAfterApproval)
		} else if mergeable && snap.HeadChecks != ChecksFailure && snap.behind() && settings.OnBehind == "rework" {
			rework(flow.ResumeBehindBase)
		}
		return actions, notes
	}
	green := recorded.ChecksRecorded && recorded.ChecksGreen && snap.HeadChecks == ChecksSuccess

	if status == flow.SlicePROpen && green && !snap.Draft {
		add("ready-for-review", fmt.Sprintf("ready:%s:v%d", snap.HeadSHA, sl.Version), base)
		status = flow.SliceInReview
	}
	if status != flow.SliceInReview {
		return actions, notes
	}
	recordVerdicts(green)
	return actions, notes
}

func recordReviews(sl flow.Slice, snap *Snapshot, base api.GitHubRequest, green bool, canApprove func(string) bool, add func(string, string, api.GitHubRequest), note func(string, ...any), policies ...approvalPolicy) {
	if snap.ReviewsIncomplete {
		note(reviewListHold)
		return
	}
	latest := latestVerdicts(snap.Reviews, sl.Approvers)
	held := false
	for _, r := range latest {
		if r.State == ReviewChangesRequested && r.CommitSHA == snap.HeadSHA {
			if reviewAlreadyActedOn(sl, r.ID) {
				held = true
				note("change request from %s was already acted on; waiting for another review", r.Author)
				continue
			}
			add("changes-requested", "review:"+r.ID, api.GitHubRequest{SliceID: sl.ID, By: r.Author})
			return
		}
	}
	if held {
		return
	}
	if snap.ReviewDecisionUnknown || (snap.ReviewDecision != "" && snap.ReviewDecision != "APPROVED") {
		note("waiting for GitHub review approval")
		return
	}
	var selected *api.GitHubRequest
	selectedFact, best := "", -1
	for _, r := range latest {
		if r.State != ReviewApproved {
			continue
		}
		if sl.PR != nil && !sl.PR.ApprovalWithdrawnAt.IsZero() && !r.SubmittedAt.After(sl.PR.ApprovalWithdrawnAt) {
			continue
		}
		if r.CommitSHA != snap.HeadSHA {
			note("approval by %s is for %s, not the head %s", r.Author, short(r.CommitSHA), short(snap.HeadSHA))
			continue
		}
		kind, allowed, canWrite := eligibleApproval(sl, r, canApprove, policies...)
		if !allowed {
			note("approval by %s does not count: identity is not eligible under the current review and merge policy", r.Author)
			continue
		}
		if !green {
			note("approved by %s but checks on %s are not green", r.Author, short(snap.HeadSHA))
			return
		}
		req := base
		req.By, req.AuthorType, req.AuthorCanWrite = r.Author, reviewAuthorType(r), canWrite
		rank := 0
		if kind == "human" {
			rank = 2
		} else if kind == "delegate" {
			rank = 1
		}
		if rank > best {
			selected, selectedFact, best = &req, fmt.Sprintf("review:%s:v%d", r.ID, sl.Version), rank
		}
	}
	if selected != nil {
		add("approved", selectedFact, *selected)
	}
}

type approvalPolicy struct {
	item     flow.Item
	merge    flow.MergeSettings
	review   flow.ReviewSettings
	canWrite func(string) (bool, error)
	// Unknown or unread required-review evidence cannot authorize a delegate.
	requiredReviewReady bool
}

func reviewAuthorType(r Review) string {
	if r.AuthorPerson {
		return "User"
	}
	if r.AuthorBot {
		return "Bot"
	}
	return ""
}

func latestVerdicts(reviews []Review, approvers []string) []Review {
	sorted := slices.Clone(reviews)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].SubmittedAt.Before(sorted[j].SubmittedAt) })
	byAuthor := map[string]Review{}
	for _, r := range sorted {
		if len(approvers) > 0 && !slices.Contains(approvers, r.Author) {
			continue
		}
		switch r.State {
		case ReviewApproved, ReviewChangesRequested, ReviewDismissed:
			byAuthor[r.Author] = r
		}
	}
	var out []Review
	for _, r := range byAuthor {
		if r.State != ReviewDismissed {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Author < out[j].Author })
	return out
}

func eligibleApproval(sl flow.Slice, r Review, canApprove func(string) bool, policies ...approvalPolicy) (kind string, allowed, canWrite bool) {
	kind, allowed = "", canApprove(r.Author)
	if len(policies) > 0 {
		policy := policies[0]
		if r.AuthorPerson && policy.canWrite != nil && policy.review.CanApprove(r.Author) &&
			((policy.item.PlanConfirmedTier && policy.merge.AutoTierAllowed(policy.item.ConfirmedTier)) || policy.merge.ApproverMatches(r.Author) || sl.AutoMergeVeto != nil) {
			value, err := policy.canWrite(r.Author)
			canWrite = value && err == nil
		}
		kind, allowed = policy.merge.ApprovalKind(policy.item, policy.review, sl.Approvers, r.Author, reviewAuthorType(r), canWrite)
		if allowed && kind == "delegate" && len(policy.review.RequiredAIReviewers) > 0 && !policy.requiredReviewReady {
			allowed = false
		}
	}
	if sl.AutoMergeVeto != nil && kind != "human" {
		allowed = false
	}
	return
}

func countedApproval(sl flow.Slice, snap *Snapshot, r Review, policy approvalPolicy) bool {
	if r.State != ReviewApproved || r.CommitSHA != snap.HeadSHA {
		return false
	}
	_, allowed, _ := eligibleApproval(sl, r, policy.review.CanApprove, policy)
	return allowed
}

func partialApprovals(sl flow.Slice, snap *Snapshot, policy approvalPolicy) *Action {
	if sl.Status != flow.SliceInReview || sl.PR == nil || snap.ReviewsIncomplete || snap.ReviewDecisionUnknown ||
		(snap.ReviewDecision != "REVIEW_REQUIRED" && snap.ReviewDecision != "CHANGES_REQUESTED") {
		return nil
	}
	var approvals []string
	for _, r := range latestVerdicts(snap.Reviews, sl.Approvers) {
		if countedApproval(sl, snap, r, policy) {
			approvals = append(approvals, strings.ToLower(r.Author))
		}
	}
	slices.Sort(approvals)
	approvals = slices.Compact(approvals)
	if (len(approvals) == 0 && len(sl.PR.Approvals) == 0 && sl.PR.ReviewDecision == "") || (slices.Equal(approvals, sl.PR.Approvals) && snap.ReviewDecision == sl.PR.ReviewDecision) {
		return nil
	}
	decision := snap.ReviewDecision
	return &Action{Event: "review-approvals", RequestID: fmt.Sprintf("github:%s:%s#%d:approvals:%s:v%d", sl.ID, snap.Repo, snap.Number, snap.HeadSHA, sl.Version),
		Request: api.GitHubRequest{SliceID: sl.ID, Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA, Approvals: approvals, ReviewDecision: &decision}}
}

type approvalCover struct {
	at        time.Time
	approvers map[string]bool
}

func coverFor(sl flow.Slice, snap *Snapshot, activity *Activity, policy approvalPolicy) approvalCover {
	if !policy.review.ApprovalCoversBotSummaries || snap == nil {
		return approvalCover{}
	}
	enriched := *snap
	enrichReviewAuthors(&enriched, activity)
	cover := approvalCover{approvers: map[string]bool{}}
	for _, r := range latestVerdicts(enriched.Reviews, nil) {
		if r.CommitSHA != enriched.HeadSHA {
			continue
		}
		if r.State == ReviewChangesRequested {
			return approvalCover{}
		}
		if r.State == ReviewApproved && requiredAIReviewer(policy.review, r.Author) && r.SubmittedAt.After(cover.at) {
			cover.at = r.SubmittedAt
		}
	}
	for _, r := range latestVerdicts(enriched.Reviews, sl.Approvers) {
		if !(countedApproval(sl, &enriched, r, policy) && coverTrusted(sl, r, policy)) && !recordedDelegateCover(sl, &enriched, r, policy) {
			continue
		}
		cover.approvers[flow.NormalizeBotLogin(r.Author)] = true
		if r.SubmittedAt.After(cover.at) {
			cover.at = r.SubmittedAt
		}
	}
	if cover.at.IsZero() {
		return approvalCover{}
	}
	return cover
}

// A legacy approval with no kind covers only on a slice with named approvers or from a login with write access.
func coverTrusted(sl flow.Slice, r Review, policy approvalPolicy) bool {
	kind, _, _ := eligibleApproval(sl, r, policy.review.CanApprove, policy)
	if kind != "" || len(sl.Approvers) > 0 {
		return true
	}
	if !r.AuthorPerson || policy.canWrite == nil {
		return false
	}
	write, err := policy.canWrite(r.Author)
	return write && err == nil
}

// A delegate approval Metronome already recorded at this head keeps covering while the head is briefly not ready; merge counting is unchanged.
func recordedDelegateCover(sl flow.Slice, snap *Snapshot, r Review, policy approvalPolicy) bool {
	if policy.requiredReviewReady || sl.PR == nil || sl.PR.ApprovedKind != "delegate" || sl.PR.ApprovedSHA != snap.HeadSHA || !strings.EqualFold(sl.PR.ApprovedBy, r.Author) {
		return false
	}
	policy.requiredReviewReady = true
	return countedApproval(sl, snap, r, policy)
}

func feedbackCover(sl flow.Slice, snap *Snapshot, read *ActivityRead, item flow.Item, merge flow.MergeSettings, review flow.ReviewSettings, canWrite func(string) (bool, error)) approvalCover {
	if !review.ApprovalCoversBotSummaries || snap == nil {
		return approvalCover{}
	}
	var activity *Activity
	ready := false
	if read != nil {
		activity = read.Activity
		ready = HumanReviewReadiness(review, merge, snap, read).Readiness == ReadinessReady
	}
	return coverFor(sl, snap, activity, approvalPolicy{item: item, merge: merge, review: review, canWrite: canWrite, requiredReviewReady: ready})
}

func requiredAIReviewer(settings flow.ReviewSettings, login string) bool {
	login = flow.NormalizeBotLogin(login)
	return slices.ContainsFunc(settings.RequiredAIReviewers, func(reviewer string) bool { return flow.NormalizeBotLogin(reviewer) == login })
}

func (c approvalCover) coversConversation(comment Comment, settings flow.ReviewSettings) bool {
	if c.at.IsZero() || comment.CreatedAt.After(c.at) {
		return false
	}
	if matched, _ := commandBody(comment.Body, settings.Command); matched {
		return false
	}
	return comment.Author.Bot || strings.HasSuffix(strings.ToLower(comment.Author.Login), "[bot]") || requiredAIReviewer(settings, comment.Author.Login)
}

func (c approvalCover) coversApprovedBody(review ReviewBody, settings flow.ReviewSettings, head string) bool {
	if c.at.IsZero() || review.State != ReviewApproved || review.CommitSHA != head {
		return false
	}
	if matched, _ := commandBody(review.Body, settings.Command); matched {
		return false
	}
	return requiredAIReviewer(settings, review.Author.Login) || c.approvers[flow.NormalizeBotLogin(review.Author.Login)]
}
