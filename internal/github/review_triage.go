package github

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

type feedbackAssessment struct {
	Known              bool
	Comments, Overflow []flow.ReviewComment
	IDs                []string
	Omitted            int
	HasThreads         bool
	LatestID           string
	LatestAt           time.Time
	Command            *Action
}

func (f feedbackAssessment) pending() bool { return len(f.Comments) > 0 }

func assessFeedback(sl flow.Slice, settings flow.ReviewSettings, owner string, snap *Snapshot, read *ActivityRead, now time.Time, canWrite func(string) (bool, error), cover approvalCover) (feedbackAssessment, error) {
	var result feedbackAssessment
	complete, err := ReviewActivityComplete(snap, read)
	known := complete.Readiness == ReadinessReady && !snap.ReviewsIncomplete && read.stage == readFull
	if !known && !feedbackPagesComplete(snap, read) {
		return result, err
	}
	activity := *read.Activity
	activity.Threads = nil
	activity.Conversation = nil
	activity.ReviewBodies = nil
	anchor, _, _ := reviewTriggerFloor(sl)
	if !sl.PR.TriageSince.IsZero() {
		anchor = sl.PR.TriageSince
	}
	eligible := func(c Comment) (bool, error) {
		if slices.Contains(sl.ReviewHandled, c.ID) || !c.CreatedAt.After(anchor) || strings.TrimSpace(c.Body) == "" {
			return false, nil
		}
		return Counted(c, settings, sl, &activity, canWrite)
	}
	latest := func(c Comment) {
		if c.CreatedAt.After(result.LatestAt) || (c.CreatedAt.Equal(result.LatestAt) && c.ID > result.LatestID) {
			result.LatestAt, result.LatestID = c.CreatedAt, c.ID
		}
	}
	for _, thread := range read.Activity.Threads {
		opener, err := unansweredOpener(thread, settings, sl, owner, snap, read.Activity, canWrite)
		if err != nil {
			return result, err
		}
		if opener == nil {
			continue
		}
		latest(*opener)
		for _, c := range thread.Comments {
			counted, err := Counted(c, settings, sl, read.Activity, canWrite)
			if err != nil {
				return result, err
			}
			if counted && strings.TrimSpace(c.Body) != "" {
				latest(c)
			}
		}
		activity.Threads = append(activity.Threads, thread)
		result.HasThreads = true
	}
	for _, c := range read.Activity.Conversation {
		if cover.coversConversation(c, settings) {
			continue
		}
		ok, err := eligible(c)
		if err != nil {
			return result, err
		}
		if ok {
			activity.Conversation = append(activity.Conversation, c)
			latest(c)
		}
	}
	for _, r := range read.Activity.ReviewBodies {
		matched, _ := commandBody(r.Body, settings.Command)
		if r.State == ReviewApproved && !matched {
			continue
		}
		ok, err := eligible(r.Comment)
		if err != nil {
			return result, err
		}
		if ok {
			activity.ReviewBodies = append(activity.ReviewBodies, r)
			latest(r.Comment)
		}
	}
	entries, _, err := collectReviewEntries(sl, settings, &activity, canWrite, reviewEntryScope{head: snap.HeadSHA, floor: anchor, cover: cover})
	if err != nil {
		return result, err
	}
	rankReviewEntries(entries)
	for _, entry := range entries {
		result.IDs = append(result.IDs, entry.comment.ID)
	}
	result.Comments, result.Overflow, result.Omitted = reviewBrief(entries, false, nil)
	commandSlice := sl
	if sl.Status == flow.SlicePROpen {
		_, commandFloor, _ := reviewTriggerFloor(sl)
		commandSlice.ReviewCommands = slices.DeleteFunc(slices.Clone(sl.ReviewCommands), func(c flow.RecordedCommand) bool { return !c.CreatedAt.After(commandFloor) })
	}
	noQuiet := settings
	noQuiet.QuietSeconds = 0
	noQuiet.ChangesRequested = false
	commandActivity := *read.Activity
	commandActivity.Truncated = false
	commandSnap := *snap
	commandSnap.ReviewsIncomplete = false
	commandActivity.ReviewBodies = slices.DeleteFunc(slices.Clone(read.Activity.ReviewBodies), func(r ReviewBody) bool {
		matched, _ := commandBody(r.Body, settings.Command)
		return r.State == ReviewApproved && !matched
	})
	result.Command, _, _, err = reviewTrigger(commandSlice, noQuiet, &commandActivity, &commandSnap, now, canWrite, owner, approvalCover{})
	if err != nil {
		return result, err
	}
	result.Known = known
	return result, nil
}

func feedbackPagesComplete(snap *Snapshot, read *ActivityRead) bool {
	if read == nil || read.Activity == nil || read.stage != readFull {
		return false
	}
	activity := *read.Activity
	if (read.Truncated || activity.Truncated) && len(activity.Gaps) == 0 {
		return false
	}
	for _, gap := range activity.Gaps {
		if gap.Part != "reviews" {
			return false
		}
	}
	activity.Truncated, activity.Gaps = false, nil
	feedbackRead := *read
	feedbackRead.Activity, feedbackRead.Truncated = &activity, false
	complete, _ := ReviewActivityComplete(snap, &feedbackRead)
	return complete.Readiness == ReadinessReady
}

func (p Poller) feedback(ctx context.Context, sl flow.Slice, snap *Snapshot, read *ActivityRead, res *PollResult) feedbackAssessment {
	if p.Reviews == nil || sl.PR == nil || snap == nil {
		return feedbackAssessment{}
	}
	p.readActivity(ctx, snap, read, readFull)
	settings, ok := res.settings[sl.Workstream]
	if !ok {
		settings = flow.DefaultReviewSettings()
	}
	canWrite := p.canWrite(ctx, snap.Repo, res)
	cover := feedbackCover(sl, snap, read, res.items[sl.ItemID], res.mergeSettings[sl.Workstream], settings, canWrite)
	f, err := assessFeedback(sl, settings, res.itemOwners[sl.ItemID], snap, read, p.now(), canWrite, cover)
	if err != nil {
		res.Notes = append(res.Notes, sl.ID+": review feedback unavailable: "+err.Error())
		f.Known = false
	}
	return f
}

func (p Poller) triage(ctx context.Context, sl flow.Slice, snap *Snapshot, settings flow.ReviewSettings, read *ActivityRead, res *PollResult) {
	eligible := sl.Status == flow.SliceApproved || (sl.Status == flow.SlicePROpen && sl.ReviewHold != nil && sl.ReviewHold.Kind == flow.ReviewHoldThreads && sl.ReviewHold.ThreadsCurrent)
	if sl.PR == nil || !sl.PR.ChecksRecorded || !sl.PR.ChecksGreen || (snap != nil && snap.HeadChecks == ChecksFailure) {
		if sl.Status == flow.SlicePROpen {
			p.commandRework(ctx, sl, snap, read, res)
		}
		return
	}
	if !eligible || snap == nil || snap.State != PROpen || snap.Draft || !matchesMergeHead(sl, snap) {
		return
	}
	if sl.Status == flow.SliceApproved && settings.ChangesRequested && p.approvedChangeRequest(ctx, sl, snap, settings, read, res) {
		return
	}
	f := p.feedback(ctx, sl, snap, read, res)
	if !f.Known {
		return
	}
	if sl.Status == flow.SlicePROpen {
		f.Command = nil
	}
	if !f.pending() && f.Command == nil {
		if sl.TriageAsk != nil && !sl.TriageAsk.Closed {
			p.clearTriageAsk(ctx, sl, res)
		}
		return
	}
	gen := sl.ReviewHoldGen
	if f.Command != nil {
		f.Command.Request.ReviewHoldGen = &gen
		p.recordActionsAcknowledged(ctx, []Action{*f.Command}, snap, read, res)
		return
	}
	if settings.QuietSeconds == 0 {
		ask := flow.TriageAskRequest{SliceID: sl.ID, ExpectedVersion: new(sl.Version), ReviewHoldGen: &gen, TriageAsk: flow.TriageAsk{Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA, HasThreads: f.HasThreads, LatestCommentID: f.LatestID}}
		ask.CommentIDs = slices.Clone(f.IDs)
		if sl.TriageAsk != nil && !sl.TriageAsk.Closed {
			ask.FlagID = sl.TriageAsk.FlagID
			ask.ExpectedLatestCommentID = sl.TriageAsk.LatestCommentID
		}
		var out flow.Result
		id := fmt.Sprintf("github:%s:triage-ask:v%d:%s", sl.ID, sl.Version, f.LatestID)
		if err := p.trackerPost(ctx, "/v1/github/triage-ask", id, ask, &out, res); err != nil {
			res.Errors = append(res.Errors, err.Error())
		} else {
			res.Notes = append(res.Notes, out.Notes...)
			if !out.Duplicate && len(out.Events) > 0 {
				p.acknowledge(ctx, snap, read.Activity, append(slices.Clone(f.Comments), f.Overflow...), nil, res)
			}
		}
		return
	}
	deadline := f.LatestAt.Add(time.Duration(settings.QuietSeconds) * time.Second)
	if p.now().Before(deadline) {
		res.Notes = append(res.Notes, fmt.Sprintf("%s: comments need a reply or a fix; triage after %s", sl.ID, deadline.Format(time.RFC3339)))
		return
	}
	req := api.GitHubRequest{SliceID: sl.ID, Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA, Trigger: "triage", Comments: f.Comments, Overflow: f.Overflow, OverflowOmitted: f.Omitted, RunnerNotes: collectRunnerNotes(sl, read.Activity), ReviewHoldGen: &gen}
	if _, ok := p.preflight(ctx, sl, res); !ok {
		return
	}
	p.recordActionsAcknowledged(ctx, []Action{{Event: "review-rework", RequestID: fmt.Sprintf("github:%s:triage:%s:v%d", sl.ID, f.LatestID, sl.Version), Request: req}}, snap, read, res)
}

func (p Poller) commandRework(ctx context.Context, sl flow.Slice, snap *Snapshot, read *ActivityRead, res *PollResult) {
	if sl.PR == nil || snap == nil || snap.State != PROpen || snap.Draft || !matchesMergeHead(sl, snap) || !sl.TracksReviewCommands(snap.Repo, snap.Number) {
		return
	}
	if !slices.ContainsFunc(sl.ReviewCommands, func(cmd flow.RecordedCommand) bool { return pendingRecordedCommand(sl, cmd.CommandID) }) {
		return
	}
	if slices.ContainsFunc(sl.PendingReplies, func(pending flow.PendingReplies) bool {
		return pending.Repo == snap.Repo && pending.Number == snap.Number
	}) {
		return
	}
	f := p.feedback(ctx, sl, snap, read, res)
	if !f.Known || f.Command == nil || (read.capturedStage != readNone && !read.captured) || !pendingRecordedCommand(sl, f.Command.Request.CommandID) {
		return
	}
	gen := sl.ReviewHoldGen
	f.Command.Request.ReviewHoldGen = &gen
	p.recordActionsAcknowledged(ctx, []Action{*f.Command}, snap, read, res)
}

func pendingRecordedCommand(sl flow.Slice, id string) bool {
	if id == "" || slices.Contains(sl.CarriedCommands, id) || slices.Contains(sl.ReviewHandled, id) || reviewAlreadyActedOn(sl, id) {
		return false
	}
	return slices.ContainsFunc(sl.ReviewCommands, func(cmd flow.RecordedCommand) bool {
		return cmd.CommandID == id && cmd.CarriedBy == "" && sl.MatchesPR(cmd.Repo, cmd.Number)
	})
}

func (p Poller) clearTriageAsk(ctx context.Context, sl flow.Slice, res *PollResult) {
	req := flow.TriageAskRequest{SliceID: sl.ID, ExpectedVersion: new(sl.Version), TriageAsk: *sl.TriageAsk}
	var out flow.Result
	if err := p.trackerPost(ctx, "/v1/github/triage-ask-cleared", fmt.Sprintf("github:%s:triage-clear:%s:%s", sl.ID, req.FlagID, req.LatestCommentID), req, &out, res); err != nil {
		res.Errors = append(res.Errors, err.Error())
	}
}

func (p Poller) endTriageAsk(ctx context.Context, sl flow.Slice, snap *Snapshot, res *PollResult) (flow.Slice, bool) {
	ask := sl.TriageAsk
	if ask == nil || ask.Closed {
		return sl, true
	}
	if snap == nil || snap.Repo != ask.Repo || snap.Number != ask.Number {
		if p.Adopt == nil {
			return sl, true
		}
		pr, err := p.Adopt.PR(ctx, ask.Repo, ask.Number)
		if err != nil {
			res.repoError(ask.Repo, sl.ID, err)
			return sl, false
		}
		snap = nil
		if pr != nil {
			snap = &pr.Snapshot
			if snap.Repo != ask.Repo || snap.Number != ask.Number {
				return sl, true
			}
		}
	}
	if snap != nil && !(snap.State == PRClosed || snap.State == PRMerged || (snap.State == PROpen && (snap.Draft || (snap.HeadSHA != "" && snap.HeadSHA != ask.HeadSHA)))) {
		return sl, true
	}
	before := len(res.Errors)
	p.clearTriageAsk(ctx, sl, res)
	if len(res.Errors) != before {
		return sl, false
	}
	current, err := p.cachedSlice(ctx, res, sl.ID)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return sl, false
	}
	return current, true
}
