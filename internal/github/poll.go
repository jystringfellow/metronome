package github

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

type Poller struct {
	Merger                PRMerger
	MergeHost             string
	DroppedPRClosedWindow time.Duration
	DroppedPRs            *DroppedPRTracker
	ReviewCache           *ReviewCache
	BodyEditor            PRBodyEditor
	MergeFiles            MergeChangedFilesSource
	Merges                MergeSource
	Reviews               ReviewSource
	Skipped               *SkippedCommands
	Now                   func() time.Time
	PollID                func() string
	Client                *api.Client
	Source                Source
	Adopt                 PRSource
	AdoptRepos            []string
}

type ReviewCache struct {
	approved         sync.Map
	reconsiderations sync.Map
	snapshots        sync.Map
}

type mergeReconsideration struct {
	key   string
	delay time.Duration
	next  time.Time
}

type observedReviews struct {
	repo   string
	number int
	head   string
	key    string
}

func (p Poller) observeReviews(id string, snap *Snapshot) {
	if p.ReviewCache == nil {
		return
	}
	if snap == nil {
		p.ReviewCache.snapshots.Delete(id)
		return
	}
	data, _ := json.Marshal(snap)
	p.ReviewCache.snapshots.Store(id, observedReviews{snap.Repo, snap.Number, snap.HeadSHA, string(data)})
}

func (p Poller) reconsiderationKey(sl flow.Slice, board api.Board, item flow.Item, policy flow.MergeSettings, review flow.ReviewSettings, snap *Snapshot) string {
	parts := []any{sl.ID, sl.MergeAsk.ID, sl.AutoMergeHoldGen, item.ConfirmedTier, item.PlanConfirmedTier, item.Owner, item.Approver, item.Status, policy, review, snap}
	siblings := slices.Clone(board.Slices)
	slices.SortFunc(siblings, func(left, right flow.Slice) int { return strings.Compare(left.ID, right.ID) })
	for _, sibling := range siblings {
		if sibling.ItemID != sl.ItemID || sibling.Status == flow.SliceMerged || sibling.Status == flow.SliceDropped {
			continue
		}
		parts = append(parts, sibling.ID, sibling.Status, sibling.PR, sibling.Approvers, sibling.Adopted, sibling.AutoMergeHold, sibling.AutoMergeVeto, sibling.AutoMergeManualHead, sibling.Rework, sibling.AmendHold, sibling.MergeHold, sibling.MergeHoldRecheck)
		if sibling.ID != sl.ID && sibling.PR != nil && p.ReviewCache != nil {
			if value, ok := p.ReviewCache.snapshots.Load(sibling.ID); ok {
				observation := value.(observedReviews)
				if observation.repo == sibling.PR.Repo && observation.number == sibling.PR.Number && observation.head == sibling.PR.HeadSHA {
					parts = append(parts, observation.key)
				}
			}
		}
	}
	data, _ := json.Marshal(parts)
	return string(data)
}

var pollerCacheMu sync.Mutex

func (p *Poller) initReviewCache() {
	pollerCacheMu.Lock()
	defer pollerCacheMu.Unlock()
	if p.ReviewCache == nil {
		p.ReviewCache = &ReviewCache{}
	}
}

type SkippedCommands struct {
	mu   sync.Mutex
	seen map[[2]string]bool
}

func (s *SkippedCommands) first(sliceID, commentID string) bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = make(map[[2]string]bool)
	}
	key := [2]string{sliceID, commentID}
	if s.seen[key] {
		return false
	}
	s.seen[key] = true
	return true
}

type roundBoard struct {
	board api.Board
	stale bool
}

type PollResult struct {
	round                     roundBoard
	MergeHolds                int
	MergeOrdering             bool
	mergeObservations         map[string]mergeObservation
	mergeIdentities           map[mergePRKey]mergeObservation
	RequiredChecksUnavailable []string
	pollID                    string
	mergeSettings             map[string]flow.MergeSettings
	baseHeads                 map[string]string
	Recorded                  []Action
	Holds                     []flow.Event
	Held                      map[string]HeldReview
	Notes                     []string
	Errors                    []string
	Coverage                  []Coverage
	missing                   map[string]bool
	settings                  map[string]flow.ReviewSettings
	items                     map[string]flow.Item
	itemOwners                map[string]string
	permissions               map[string]bool
}

func (res *PollResult) reviewSettings(board api.Board) {
	res.settings = map[string]flow.ReviewSettings{}
	res.mergeSettings = map[string]flow.MergeSettings{}
	res.baseHeads = map[string]string{}
	res.permissions = map[string]bool{}
	res.readItemOwners(board)
	for _, ws := range board.Workstreams {
		res.settings[ws.Name] = ws.Review
		res.mergeSettings[ws.Name] = ws.Merge
		res.MergeOrdering = res.MergeOrdering || ws.Merge.LandOlderFirst
	}
}

func (res *PollResult) readItemOwners(board api.Board) {
	res.items = make(map[string]flow.Item, len(board.Items))
	res.itemOwners = make(map[string]string, len(board.Items))
	for _, item := range board.Items {
		res.itemOwners[item.ID] = item.Owner
		res.items[item.ID] = item
	}
}

func (res *PollResult) repoError(repo, context string, err error) {
	if errors.Is(err, githubapp.ErrNotInstalled) {
		key := strings.ToLower(repo)
		if !res.missing[key] {
			res.missing[key] = true
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %s; skipped this round", repo, err))
		}
		return
	}
	if context != "" {
		context += ": "
	}
	res.Errors = append(res.Errors, context+err.Error())
}

func (p *Poller) Once(ctx context.Context) (PollResult, error) {
	p.initReviewCache()
	res := p.newPollResult()
	var b api.Board
	if err := p.Client.Get(ctx, "/v1/board", &b); err != nil {
		return res, err
	}
	res.reviewSettings(b)
	res.round = roundBoard{board: b}
	if p.Adopt != nil {
		p.adoptAll(ctx, b, &res)
		if len(res.Recorded) > 0 {
			b = api.Board{}
			if err := p.Client.Get(ctx, "/v1/board", &b); err != nil {
				return res, err
			}
			res.readItemOwners(b)
		}
	}
	res.round = roundBoard{board: b}
	waiters := map[string][]dependencyWaiter{}
	byRef := map[string]flow.Item{}
	byID := map[string]flow.Item{}
	for _, it := range b.Items {
		byRef[it.Ref] = it
		byID[it.ID] = it
	}
	for _, sl := range b.Slices {
		if sl.Status == flow.SliceDropped {
			continue
		}
		for _, id := range sl.WaitsOn {
			waiters[id] = append(waiters[id], dependencyWaiter{sliceID: sl.ID})
		}
		if sl.Status != flow.SliceQueued && sl.Status != flow.SliceStalled {
			continue
		}
		for _, ref := range sl.WaitsOnItems {
			target := byRef[ref]
			for _, dep := range sl.ItemDependencies {
				if dep.Ref == ref && dep.Waiting && dep.ItemID != "" {
					target = byID[dep.ItemID]
					break
				}
			}
			for _, id := range target.Slices {
				waiters[id] = append(waiters[id], dependencyWaiter{sliceID: sl.ID, itemRef: ref})
			}
		}
	}
	for _, sl := range b.Slices {
		if sl.Status == flow.SliceDropped {
			p.followDroppedPR(ctx, sl, &res)
			continue
		}
		if !Tracked(sl) {
			continue
		}
		p.follow(ctx, sl, waiters, &res)
	}
	p.evaluateMergeHolds(ctx, b, &res)
	return res, nil
}

func (p *Poller) Follow(ctx context.Context, sliceID string) (PollResult, error) {
	var b api.Board
	p.initReviewCache()
	res := p.newPollResult()
	if err := p.Client.Get(ctx, "/v1/board", &b); err != nil {
		return res, err
	}
	res.reviewSettings(b)
	res.round = roundBoard{board: b}
	for _, sl := range b.Slices {
		if sl.ID == sliceID && sl.Status == flow.SliceDropped {
			p.followDroppedPR(ctx, sl, &res)
			break
		}
		if sl.ID == sliceID && Tracked(sl) {
			p.follow(ctx, sl, nil, &res)
			break
		}
	}
	p.evaluateMergeHolds(ctx, b, &res)
	return res, nil
}

func (p Poller) newPollResult() PollResult {
	res := PollResult{missing: map[string]bool{}, Held: map[string]HeldReview{}, mergeObservations: map[string]mergeObservation{},
		mergeIdentities: map[mergePRKey]mergeObservation{}}
	if p.PollID != nil {
		res.pollID = p.PollID()
	} else {
		var id [8]byte
		rand.Read(id[:])
		res.pollID = hex.EncodeToString(id[:])
	}
	return res
}

type dependencyWaiter struct{ sliceID, itemRef string }

func discovers(sl flow.Slice) bool {
	return sl.Status == flow.SliceSubmitted && sl.PR == nil && sl.Adopted == nil && !sl.Rework && sl.Repo != "" && sl.Branch != ""
}

func branchScope(sl flow.Slice) BranchPRScope {
	return BranchPRScope{Since: sl.ClaimedAt(), Head: sl.SubmittedHead}
}

// A rework submission can change Branch while PR still identifies the previous branch's PR.
// Its number and repositories remain authoritative; adoption always keeps its exact branch.
func checkRecordedForkHead(sl flow.Slice, pr *PullRequest, repo string, number int) error {
	if pr.Number != number {
		return fmt.Errorf("PR %s returned number %d", FormatPRRef(repo, number), pr.Number)
	}
	branch := sl.Branch
	if sl.Adopted == nil && sl.Status == flow.SliceSubmitted && pr.HeadRef != "" {
		branch = pr.HeadRef
	}
	return CheckForkHead(pr, sl.Repo, sl.PushRepo, branch)
}

func (p Poller) follow(ctx context.Context, sl flow.Slice, waiters map[string][]dependencyWaiter, res *PollResult) {
	current, err := p.cachedSlice(ctx, res, sl.ID)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return
	}
	sl = current
	if sl.OnLegacyFeedbackFloor() {
		sl = p.moveToAnyTime(ctx, sl, res)
	}
	res.reviewHeld(sl)
	defer func() {
		hold, held := res.Held[sl.ID]
		if owner, known := res.itemOwners[sl.ItemID]; held && known && owner == "" {
			hold.Ownerless = true
			res.Held[sl.ID] = hold
			res.Notes = append(res.Notes, sl.ID+": no item owner can receive a reply ask")
		}
	}()
	var coverage reviewCoverage
	read := ActivityRead{coverage: &coverage}
	target := api.GitHubRequest{SliceID: sl.ID, TargetHead: sl.ReviewAskHead, PollID: res.pollID}
	if len(sl.ReviewAsks) > 0 && sl.PR != nil {
		target.TargetRepo, target.TargetNumber = sl.PR.Repo, sl.PR.Number
		for _, ask := range sl.ReviewAsks {
			target.AskIDs = append(target.AskIDs, ask.ID)
		}
	}
	var snap *Snapshot
	var reconciled bool
	deferred := res.mergeSettings[sl.Workstream].LandOlderFirst || sl.MergeHold != nil || sl.MergeHoldRecheck
	if deferred {
		id := sl.ID
		defer func() {
			res.mergeObservations[id] = mergeObservation{snap: snap, err: err, read: read, reconciled: reconciled}
		}()
	}
	var discovered bool
	replacement := false
	finder, canDiscover := p.Source.(BranchPRFinder)
	fork := sl.PushRepo != "" && !strings.EqualFold(sl.PushRepo, sl.Repo)
	if fork {
		var pr *PullRequest
		if sl.PR != nil || sl.Adopted != nil {
			if p.Adopt == nil {
				err = fmt.Errorf("recorded fork PR lookup is unavailable")
			} else {
				number := 0
				repo := sl.Repo
				if sl.PR != nil {
					number = sl.PR.Number
					repo = sl.PR.Repo
				}
				if sl.Adopted != nil {
					number = sl.Adopted.Number
					repo = sl.Adopted.Repo
				}
				pr, err = p.Adopt.PR(ctx, repo, number)
				if err == nil && pr != nil {
					err = checkRecordedForkHead(sl, pr, repo, number)
				}
			}
			if deferred && sl.PR != nil {
				res.cacheMergeIdentity(sl, pr, err)
			}
			if err == nil && pr != nil && sl.Adopted == nil && sl.Status == flow.SliceSubmitted && pr.HeadRef != sl.Branch {
				if deferred && pr.State == PROpen {
					// The new branch cannot retire a still-open recorded blocker or reset its age.
					snap = &pr.Snapshot
					res.Notes = append(res.Notes, fmt.Sprintf("%s: recorded PR %s is still open; waiting for closure before discovering the new branch", sl.ID, FormatPRRef(pr.Repo, pr.Number)))
					return
				}
				if !deferred && pr.State != PRMerged {
					pr = nil
				}
			}
		}
		if err == nil && sl.Adopted == nil && (pr == nil && (!deferred || sl.PR == nil) || pr != nil && pr.State == PRClosed) {
			forkFinder, ok := p.Source.(ForkPRFinder)
			if !ok {
				err = fmt.Errorf("fork PR lookup is unavailable")
			} else {
				var replacement *PullRequest
				replacement, err = forkFinder.ForkPR(ctx, sl.Repo, sl.PushRepo, sl.Branch, false, branchScope(sl))
				var stale *StaleBranchPRError
				if errors.As(err, &stale) {
					res.Notes = append(res.Notes, sl.ID+": "+stale.Error())
					err = nil
				}
				if err == nil && replacement != nil {
					err = CheckForkHead(replacement, sl.Repo, sl.PushRepo, sl.Branch)
				}
				if err == nil && (pr == nil || (replacement != nil && replacement.State == PROpen)) {
					pr, discovered = replacement, true
				}
			}
		}
		if pr != nil {
			snap = &pr.Snapshot
		}
		replacement = discovered && sl.PR != nil && snap != nil && snap.State == PROpen && !matchesMergePR(sl, snap)
	} else if sl.Adopted != nil && p.Adopt != nil {
		var pr *PullRequest
		pr, err = p.Adopt.PR(ctx, sl.Adopted.Repo, sl.Adopted.Number)
		if pr != nil {
			snap = &pr.Snapshot
		}
	} else if canDiscover && discovers(sl) {
		var pr *PullRequest
		pr, err = finder.BranchPR(ctx, sl.Repo, sl.Branch, branchScope(sl))
		var stale *StaleBranchPRError
		if errors.As(err, &stale) {
			res.Notes = append(res.Notes, sl.ID+": "+stale.Error())
			return
		}
		var mismatch *BranchRepoMismatchError
		if errors.As(err, &mismatch) {
			res.Notes = append(res.Notes, sl.ID+": "+mismatch.Error())
			return
		}
		if pr != nil {
			snap, discovered = &pr.Snapshot, true
		}
	} else {
		snap, err = p.Source.PRForBranch(ctx, sl.Repo, sl.Branch)
	}
	if err != nil {
		repo := sl.Repo
		if sl.Adopted != nil && p.Adopt != nil {
			repo = sl.Adopted.Repo
		}
		res.repoError(repo, sl.ID, err)
		return
	}
	if !fork && p.Adopt != nil && sl.Adopted == nil && sl.PR != nil && (deferred || canMergeRework(sl)) && !matchesMergePR(sl, snap) {
		var pr *PullRequest
		pr, err = p.Adopt.PR(ctx, sl.PR.Repo, sl.PR.Number)
		var observed *Snapshot
		if deferred {
			observed = res.cacheMergeIdentity(sl, pr, err).snap
		}
		if err != nil {
			res.repoError(sl.PR.Repo, fmt.Sprintf("%s %s#%d", sl.ID, sl.PR.Repo, sl.PR.Number), err)
			return
		}
		if deferred {
			if observed == nil {
				return
			}
			switch observed.State {
			case PROpen, PRMerged:
				snap, discovered = observed, false
			case PRClosed:
				replacement = snap != nil && snap.State == PROpen
				if !replacement {
					snap, discovered = observed, false
				}
			default:
				return
			}
		} else if pr != nil && pr.State == PRMerged {
			snap = &pr.Snapshot
		}
	}
	if deferred && !replacement && sl.PR != nil && snap != nil && !matchesMergePR(sl, snap) {
		return
	}
	if reader, ok := p.Source.(RequiredCheckReader); ok && snap != nil && snap.State == PROpen {
		if err := reader.RequiredChecks(ctx, snap); err != nil {
			ref := FormatPRRef(snap.Repo, snap.Number)
			if !slices.Contains(res.RequiredChecksUnavailable, ref) {
				res.RequiredChecksUnavailable = append(res.RequiredChecksUnavailable, ref)
				res.Notes = append(res.Notes, fmt.Sprintf("%s: required-check data unavailable for %s; counting every check this round: %s", sl.ID, ref, mergeDetail(err.Error())))
			}
		} else if len(snap.NonRequiredFailing) > 0 {
			res.Notes = append(res.Notes, fmt.Sprintf("%s: non-required checks failing on %s (no rework, no re-run): %s",
				sl.ID, short(snap.HeadSHA), mergeDetail(strings.Join(snap.NonRequiredFailing, ", "))))
		}
	}
	settings := res.mergeSettings[sl.Workstream].Normalized()
	review, exists := res.settings[sl.Workstream]
	if !exists {
		review = flow.DefaultReviewSettings()
	}
	if snap != nil {
		copy := *snap
		snap = &copy
		if !snap.ReviewsIncomplete {
			coverage.snapshotAt = p.now()
		}
		defer p.reportCoverage(ctx, sl, snap, &coverage, res)
	}
	defer func() { p.observeReviews(sl.ID, snap) }()
	if len(target.AskIDs) > 0 {
		defer p.withdrawHumanReview(ctx, target, snap, review, settings, &read, res)
	}
	var triageCurrent bool
	sl, triageCurrent = p.endTriageAsk(ctx, sl, snap, res)
	if !triageCurrent {
		return
	}
	sl = p.syncCriteria(ctx, sl, snap, &read, res)
	if snap != nil && snap.State == PROpen && sl.Status == flow.SliceApproved && sl.MatchesPR(snap.Repo, snap.Number) && sl.PR.HeadSHA == snap.HeadSHA && !snap.ReviewDecisionUnknown && snap.ReviewDecision == "REVIEW_REQUIRED" {
		p.readActivity(ctx, snap, &read, readFull)
		p.completeReviews(ctx, snap, &read, &coverage)
		if read.Truncated || read.Err != nil {
			snap.ReviewDecisionUnknown = true
		}
	}
	actions, notes := reconcileInPhase(sl, snap, settings, review, discovered, phaseLifecycle)
	res.Notes = append(res.Notes, notes...)
	open := snap != nil && snap.State == PROpen
	var held *Action
	for index, action := range actions {
		if action.Event == "ready-for-review" {
			held = &action
			actions = actions[:index]
			break
		}
	}
	capture := func(stage readStage) {
		if p.Reviews != nil && open && sl.TracksReviewCommands(snap.Repo, snap.Number) {
			if read.capturedStage == readNone || (read.capturedStage == readFirst && stage == readFull) {
				sl = p.captureCommands(ctx, sl, snap, review, &read, stage, false, res)
			}
		}
	}
	refresh := func() bool {
		current, err := p.cachedSlice(ctx, res, sl.ID)
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
			return false
		}
		sl = current
		res.reviewHeld(sl)
		return true
	}
	observed := sl
	capture(readFirst)
	for i := range actions {
		if actions[i].Event == "approval-withdrawn" {
			actions[i].Request.SliceVersion = sl.Version
			actions[i].RequestID = fmt.Sprintf("github:%s:%s#%d:approval-withdrawn:%s:v%d", sl.ID, snap.Repo, snap.Number, snap.HeadSHA, sl.Version)
		}
	}
	merged, ok := p.recordActions(ctx, actions, res)
	if ok && observed.ReviewHold != nil && !p.endReviewHold(ctx, observed, snap, res) {
		return
	}
	admitted := false
	if held != nil {
		if ok {
			sl, admitted = p.holdReadyForReview(ctx, sl, snap, review, *held, &read, res)
		} else {
			res.Notes = append(res.Notes, sl.ID+": ready for review held: could not record PR or checks")
		}
	}
	if ok && snap == nil && p.Reviews != nil && len(sl.PendingReplies) > 0 {
		res.Notes = append(res.Notes, sl.ID+": PR unavailable; review replies deferred")
	}
	wroteReplies := false
	if ok && snap != nil && held == nil {
		needsCurrent := p.Reviews != nil && len(sl.PendingReplies) > 0
		if open {
			needsCurrent = (p.Reviews != nil || len(snap.Reviews) > 0 || snap.ReviewsIncomplete || len(target.AskIDs) > 0) &&
				(len(actions) > 0 || len(sl.PendingReplies) > 0)
		}
		if needsCurrent && !refresh() {
			return
		}
		capture(readFull)
		if p.Reviews != nil && len(sl.PendingReplies) > 0 && (read.capturedStage == readNone || read.captured) {
			if p.postReplies(ctx, sl, snap, &read, res) {
				wroteReplies = true
				read = ActivityRead{coverage: &coverage, reported: read.reported}
			}
			if !refresh() {
				return
			}
		}
	}
	if ok && open {
		if !refresh() {
			return
		}
		if held == nil && len(actions) == 0 && !snap.Draft && snap.HeadChecks == ChecksNone && matchesReviewHoldPR(sl, snap) && sl.PR.ChecksRecorded && sl.PR.ChecksGreen {
			p.observeReviewHold(ctx, sl, snap, review, &read, res)
		}
		sameHead := sl.MatchesPR(snap.Repo, snap.Number) && sl.PR.HeadSHA == snap.HeadSHA
		inReview := (held == nil || admitted) && sameHead && sl.Status == flow.SliceInReview
		approved := sameHead && sl.Status == flow.SliceApproved
		recovering := sameHead && sameHeadRecovery(sl, snap)
		heldThreads := sameHead && sl.Status == flow.SlicePROpen && sl.ReviewHold != nil && sl.ReviewHold.Kind == flow.ReviewHoldThreads
		usesReviews := sameHead && (heldThreads || inReview || recovering || sl.Status == flow.SliceApproved || (sl.MergeAsk != nil || sl.AutoMergeHold != nil) || len(target.AskIDs) != 0)
		if p.Reviews != nil && ((approved && !snap.Draft) || heldThreads || inReview || (recovering && sl.TracksReviewCommands(snap.Repo, snap.Number)) || (wroteReplies && usesReviews)) {
			capture(readFull)
			p.readActivity(ctx, snap, &read, readFull)
		}
		if usesReviews {
			p.completeReviews(ctx, snap, &read, &coverage)
		}
		if !refresh() {
			return
		}
		if !snap.Draft {
			p.triage(ctx, sl, snap, review, &read, res)
			if !refresh() {
				return
			}
		}
		inReview = (held == nil || admitted) && sameHead && sl.Status == flow.SliceInReview
		approved = sameHead && sl.Status == flow.SliceApproved
		approvedChangeRequest := approved && review.ChangesRequested && p.approvedChangeRequest(ctx, sl, snap, review, &read, res)
		if p.Reviews != nil && approvedChangeRequest {
			p.readActivity(ctx, snap, &read, readFull)
			p.completeReviews(ctx, snap, &read, &coverage)
		}
		if p.Reviews != nil && (inReview || approvedChangeRequest) {
			if read.captured || approvedChangeRequest {
				decision := EvaluateHumanReview(sl, review, settings, snap, &read, p.now(), p.canWrite(ctx, snap.Repo, res), res.items[sl.ItemID])
				if approvedChangeRequest && !snap.ReviewDecisionUnknown && decision.Err == nil && !snap.ReviewsIncomplete && p.ReviewCache != nil && read.Activity != nil && read.Activity.Viewer != "" && read.stage == readFull && !read.Truncated && read.Err == nil && !read.Activity.Truncated && len(read.Activity.Gaps) == 0 && read.Activity.HeadSHA == snap.HeadSHA {
					p.ReviewCache.approved.Store(sl.ID, approvedReviewRead{key: approvedReviewKey(sl, snap, review), activity: Activity{ReviewDecision: read.Activity.ReviewDecision, ReviewDecisionUnknown: read.Activity.ReviewDecisionUnknown, HeadSHA: read.Activity.HeadSHA, Visibility: read.Activity.Visibility, Viewer: read.Activity.Viewer, ReviewBodies: slices.Clone(read.Activity.ReviewBodies)}})
				}
				p.reportHumanReview(sl, snap, &read, decision, res)
				if decision.Approvals != nil && decision.Err == nil && decision.Verdict == nil {
					p.recordActions(ctx, []Action{*decision.Approvals}, res)
				}
				if decision.Verdict != nil {
					p.recordActions(ctx, []Action{*decision.Verdict}, res)
				} else if decision.AskEligible && len(target.AskIDs) == 0 {
					p.raiseHumanReview(ctx, sl, snap, review, res)
				}
			}
		} else if inReview || recovering {
			observed := *snap
			if recovering && p.Reviews != nil && sl.TracksReviewCommands(snap.Repo, snap.Number) && (read.Truncated || !read.captured) {
				observed.ReviewsIncomplete = true
			}
			verdicts, verdictNotes := reconcileInPhase(sl, &observed, settings, review, false, phaseVerdicts, approvalPolicy{
				item: res.items[sl.ItemID], merge: settings, review: review, canWrite: p.canWrite(ctx, snap.Repo, res),
				requiredReviewReady: HumanReviewReadiness(review, settings, &observed, &read).Readiness == ReadinessReady,
			})
			if inReview {
				if partial := partialApprovals(sl, &observed, approvalPolicy{item: res.items[sl.ItemID], merge: settings, review: review, canWrite: p.canWrite(ctx, snap.Repo, res), requiredReviewReady: HumanReviewReadiness(review, settings, &observed, &read).Readiness == ReadinessReady}); partial != nil && !slices.ContainsFunc(verdicts, func(a Action) bool { return a.Event == "changes-requested" }) {
					p.recordActions(ctx, []Action{*partial}, res)
				}
			}
			res.Notes = append(res.Notes, verdictNotes...)
			p.recordActions(ctx, verdicts, res)
		}
	}
	if snap != nil && snap.State != PROpen && !merged {
		for _, waiter := range waiters[sl.ID] {
			dependency := sl.ID + ", whose"
			if waiter.itemRef != "" {
				dependency = "item " + waiter.itemRef + ", whose slice " + sl.ID
			}
			res.Notes = append(res.Notes, fmt.Sprintf("%s cannot be claimed: it waits on %s PR %s#%d is %s on GitHub but not merged in Metronome; a person must decide", waiter.sliceID, dependency, snap.Repo, snap.Number, strings.ToLower(string(snap.State))))
		}
	}
	if ok && snap != nil && snap.State == PROpen && !snap.Draft && !snap.unknown() && (snap.behind() || snap.HeadChecks == ChecksFailure) {
		current, err := p.cachedSlice(ctx, res, sl.ID)
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
			return
		}
		p.mergeEffects(ctx, current, snap, settings, res, &read)
	}
	reconciled = ok && !merged && !replacement
	if !deferred && !merged && (sl.MergeAsk != nil || sl.AutoMergeHold != nil || (ok && snap != nil && !read.Truncated && snap.readyToMerge(sl.Approvers))) {
		p.recordMergeReadiness(ctx, sl.ID, snap, review, &read, false, res)
	}
}

// moveToAnyTime records the one forward-only event that puts an open slice with a pre-change PR record onto the
// any-time feedback rule, then re-reads the slice so this round already applies the rule. The request ID is fixed
// per slice and PR, so concurrent pollers and restarts collapse into one event.
func (p Poller) moveToAnyTime(ctx context.Context, sl flow.Slice, res *PollResult) flow.Slice {
	action := Action{Event: "feedback-any-time", RequestID: fmt.Sprintf("github:%s:%s#%d:feedback-any-time", sl.ID, sl.PR.Repo, sl.PR.Number),
		Request: api.GitHubRequest{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number}}
	var out flow.Result
	if err := p.trackerPost(ctx, "/v1/github/"+action.Event, action.RequestID, action.Request, &out, res); err != nil {
		res.Errors = append(res.Errors, action.String()+": "+err.Error())
		return sl
	}
	if !out.Duplicate && len(out.Events) > 0 {
		res.Recorded = append(res.Recorded, action)
	}
	if current, err := p.cachedSlice(ctx, res, sl.ID); err == nil {
		return current
	}
	return sl
}

func (p Poller) holdReadyForReview(ctx context.Context, sl flow.Slice, snap *Snapshot, settings flow.ReviewSettings, held Action, read *ActivityRead, res *PollResult) (flow.Slice, bool) {
	note := func(reason string) {
		res.Notes = append(res.Notes, sl.ID+": ready for review held: "+reason)
	}
	var owner string
	fetched := false
	refresh := func() bool {
		fetched = res.round.stale
		current, board, err := p.cachedSliceBoard(ctx, res, sl.ID)
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
			note("slice unavailable")
			return false
		}
		sl = current
		owner = board.ItemOwner(sl.ItemID)
		res.reviewHeld(sl)
		return true
	}
	matches := func() bool { return matchesReviewHoldPR(sl, snap) }
	if !refresh() {
		return sl, false
	}
	if !matches() {
		note("slice PR or state changed")
		return sl, false
	}
	if tracking := sl.CommandTracking; !sl.ReworkCycle && !(sl.TracksReviewCommands(snap.Repo, snap.Number) && tracking != nil && !tracking.Since.IsZero()) {
		before := sl
		current, ok := sl, true
		if !fetched {
			current, ok = p.preflight(ctx, sl, res)
		}
		if !ok || current.Version != before.Version || current.CommandTrackGen != before.CommandTrackGen {
			return current, false
		}
		if !current.ReworkCycle && current.TracksReviewCommands(snap.Repo, snap.Number) && current.CommandTracking != nil && !current.CommandTracking.Since.IsZero() {
			note("command tracking changed before setup")
			return current, false
		}
		sl = current
		req := held.Request
		if !sl.Rework && sl.PR.ReadySince.IsZero() {
			floor := req
			floor.Success, floor.Ready = true, true
			id := fmt.Sprintf("github:%s:%s#%d:ready-since:%s:v%d", sl.ID, snap.Repo, snap.Number, snap.HeadSHA, sl.Version)
			if !p.postCaptureAction(ctx, Action{Event: "checks", RequestID: id, Request: floor}, res) {
				note("could not record the ready time")
				return sl, false
			}
			current, ok = p.preflight(ctx, sl, res)
			if !ok || current.CommandTrackGen != sl.CommandTrackGen {
				return current, false
			}
			sl = current
		}
		req.Held = true
		id := fmt.Sprintf("github:%s:%s#%d:commands-held", sl.ID, snap.Repo, snap.Number)
		if sl.CommandTrackGen > 0 {
			id += fmt.Sprintf(":%d", sl.CommandTrackGen)
		}
		if !p.postCaptureAction(ctx, Action{Event: "review-commands-tracked", RequestID: id, Request: req}, res) {
			note("could not start command tracking")
			return sl, false
		}
		if !refresh() {
			return sl, false
		}
	}
	if !matches() {
		note("slice PR or state changed")
		return sl, false
	}
	if p.Reviews == nil {
		note("no review source")
		p.writeReviewHold(ctx, sl, sl.ReviewHoldGen, "", flow.ReviewHoldUnknown, "no review source", nil, res)
		return sl, false
	}
	sl = p.captureCommands(ctx, sl, snap, settings, read, readFull, true, res)
	if matches() && len(sl.PendingReplies) > 0 && read.heldCaptured && read.Activity != nil && read.Activity.HeadSHA != "" && read.Activity.HeadSHA == snap.HeadSHA {
		before := len(res.Recorded)
		wrote := p.postReplies(ctx, sl, snap, read, res)
		if wrote {
			*read = ActivityRead{coverage: read.coverage, reported: read.reported}
		}
		if (wrote || len(res.Recorded) > before) && !refresh() {
			return sl, false
		}
		if wrote && matches() {
			sl = p.captureCommands(ctx, sl, snap, settings, read, readFull, true, res)
		}
	}
	if !refresh() {
		return sl, false
	}
	if !matches() {
		note("slice PR or state changed")
		return sl, false
	}
	if sl.KeptApprovalHead != "" {
		p.completeReviews(ctx, snap, read, read.coverage)
		if sl.KeptApprovalHead != snap.HeadSHA || snap.ReviewsIncomplete {
			note("standing approval requires complete reviews on its original head")
			return sl, false
		}
		held.Request.ReviewDecision = new(snap.ReviewDecision)
		held.Request.ChangesRequested = slices.ContainsFunc(latestVerdicts(snap.Reviews, sl.Approvers), func(r Review) bool { return r.State == ReviewChangesRequested && r.CommitSHA == snap.HeadSHA })
	}
	admitNewWork := func(current flow.Slice, settled HumanReviewResult) bool {
		if current.KeptApprovalHead == "" || !flow.IsReviewThreadsReason(settled.Reason) {
			return false
		}
		if !held.Request.ChangesRequested && !slices.ContainsFunc(current.ReviewCommands, func(cmd flow.RecordedCommand) bool { return cmd.CarriedBy == "" }) {
			return false
		}
		_, err := UnansweredThreads(settings, current, owner, snap, read, p.canWrite(ctx, snap.Repo, res))
		p.reportHoldScanError(current, snap, read, err, res)
		return err == nil
	}
	settled, err := ReviewEntrySettled(settings, sl, owner, snap, read, p.canWrite(ctx, snap.Repo, res))
	p.reportHoldScanError(sl, snap, read, err, res)
	if settled.Readiness != ReadinessReady && !admitNewWork(sl, settled) {
		note(settled.Reason)
		p.recordReviewBlocker(ctx, sl, owner, snap, settings, read, settled, res)
		return sl, false
	}
	current, ok := p.preflight(ctx, sl, res)
	if !ok || !matchesReviewHoldPR(current, snap) {
		return current, false
	}
	settled, err = ReviewEntrySettled(settings, current, res.round.board.ItemOwner(current.ItemID), snap, read, p.canWrite(ctx, snap.Repo, res))
	p.reportHoldScanError(current, snap, read, err, res)
	if settled.Readiness != ReadinessReady && !admitNewWork(current, settled) {
		note(settled.Reason)
		return current, false
	}
	sl = current
	held.Request.ReviewHoldGen = &read.holdGen
	if _, ok := p.recordActions(ctx, []Action{held}, res); !ok {
		note("could not record review entry")
		return sl, false
	}
	if !refresh() {
		return sl, false
	}
	return sl, true
}

func (p Poller) canWrite(ctx context.Context, repo string, res *PollResult) func(string) (bool, error) {
	return CachedReviewPermission(ctx, p.Reviews, repo, res.permissions)
}

func CachedReviewPermission(ctx context.Context, source ReviewSource, repo string, permissions map[string]bool) func(string) (bool, error) {
	return func(login string) (bool, error) {
		key := strings.ToLower(repo + "/" + login)
		if value, ok := permissions[key]; ok {
			return value, nil
		}
		if source == nil {
			return false, fmt.Errorf("review permission source unavailable")
		}
		value, err := source.CanWrite(ctx, repo, login)
		if err == nil {
			permissions[key] = value
		}
		return value, err
	}
}

func (p Poller) postCaptureAction(ctx context.Context, action Action, res *PollResult) bool {
	var out flow.Result
	if err := p.trackerPost(ctx, "/v1/github/"+action.Event, action.RequestID, action.Request, &out, res); err != nil {
		var status *api.StatusError
		if errors.As(err, &status) && status.Code == http.StatusConflict {
			res.Notes = append(res.Notes, action.Request.SliceID+": "+err.Error())
		} else {
			res.Errors = append(res.Errors, action.Request.SliceID+": "+err.Error())
		}
		return false
	}
	if action.Event == "review-command" && !out.Duplicate && len(out.Events) > 0 {
		res.Recorded = append(res.Recorded, action)
	}
	return true
}

func (p Poller) captureCommands(ctx context.Context, sl flow.Slice, snap *Snapshot, settings flow.ReviewSettings, read *ActivityRead, stage readStage, includeResolved bool, res *PollResult) flow.Slice {
	read.capturedStage, read.captured, read.heldCaptured = stage, false, false
	base := api.GitHubRequest{SliceID: sl.ID, Repo: snap.Repo, Number: snap.Number}
	if tracking := sl.CommandTracking; tracking == nil || tracking.Repo != snap.Repo || tracking.Number != snap.Number || tracking.Since.IsZero() {
		id := fmt.Sprintf("github:%s:%s#%d:commands-tracked", sl.ID, snap.Repo, snap.Number)
		if sl.CommandTrackGen > 0 {
			id += fmt.Sprintf(":%d", sl.CommandTrackGen)
		}
		if !p.postCaptureAction(ctx, Action{Event: "review-commands-tracked", RequestID: id, Request: base}, res) {
			read.captureWriteFailed = true
			return sl
		}
		current, err := p.cachedSlice(ctx, res, sl.ID)
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
			read.captureWriteFailed = true
			return sl
		}
		sl = current
		if !sl.TracksReviewCommands(snap.Repo, snap.Number) || sl.CommandTracking == nil || sl.CommandTracking.Since.IsZero() {
			read.captureWriteFailed = true
			return sl
		}
	}
	read.pinHold(sl)
	p.readActivity(ctx, snap, read, stage)
	read.capturedStage = read.stage
	if read.Activity == nil || (read.Err != nil && !read.Activity.Truncated) {
		return sl
	}
	commands, err := commandsToRecord(sl, settings, read.Activity, includeResolved, p.canWrite(ctx, snap.Repo, res))
	if err != nil {
		if !read.reported {
			res.repoError(snap.Repo, sl.ID, err)
			read.reported = true
		}
		return sl
	}
	for _, cmd := range commands {
		req := base
		req.Command = &cmd
		id := fmt.Sprintf("github:%s:pr:command-seen:%s", sl.ID, cmd.CommandID)
		if !p.postCaptureAction(ctx, Action{Event: "review-command", RequestID: id, Request: req}, res) {
			read.captureWriteFailed = true
			return sl
		}
	}
	if len(commands) > 0 {
		current, err := p.cachedSlice(ctx, res, sl.ID)
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
			read.captureWriteFailed = true
			return sl
		}
		sl = current
	}
	read.captured = true
	read.heldCaptured = includeResolved
	return sl
}

func (p Poller) recordMergeReadiness(ctx context.Context, sliceID string, snap *Snapshot, settings flow.ReviewSettings, read *ActivityRead, holdEvaluated bool, res *PollResult) {
	sl, board, err := p.cachedSliceBoard(ctx, res, sliceID)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return
	}
	if p.Merger != nil && sl.AutoMergeHold != nil && !p.now().Before(sl.AutoMergeHold.ExpiresAt) {
		p.executeAutoMerge(ctx, sl, res)
		return
	}
	candidate := func(sl flow.Slice, board api.Board, holdEvaluated bool) *Action {
		if sl.PR == nil {
			return nil
		}
		var item flow.Item
		var policy flow.MergeSettings
		review := settings
		for _, it := range board.Items {
			if it.ID == sl.ItemID {
				item = it
			}
		}
		for _, ws := range board.Workstreams {
			if ws.Name == sl.Workstream {
				policy, review = ws.Merge, ws.Review
			}
		}
		_, gated := res.mergeObservations[sliceID]
		if gated && ((!holdEvaluated && (sl.MergeHold != nil || sl.MergeHoldRecheck)) || !matchesMergeHead(sl, snap)) {
			return nil
		}
		if !gated || !res.mergeSettings[sl.Workstream].LandOlderFirst {
			for _, ws := range board.Workstreams {
				if ws.Name == sl.Workstream && ws.Merge.LandOlderFirst {
					return mergeAskWithdrawal(sl, "merge hold evaluation deferred after settings change")
				}
			}
		}
		req := api.GitHubRequest{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA}
		if snap == nil || snap.Repo != req.Repo || snap.Number != req.Number {
			req.Reason = "PR not found"
		} else {
			readiness := snap.mergeReadiness(sl.Approvers)
			req.HeadSHA, req.URL = snap.HeadSHA, snap.WebURL
			if readiness.Readiness == ReadinessNotReady {
				req.Reason = readiness.Reason
			} else {
				known := readiness.Readiness == ReadinessReady
				if p.Reviews == nil || (sl.MergeAsk == nil && sl.AutoMergeHold == nil && (!known || sl.Status != flow.SliceApproved)) {
					return nil
				}
				p.readActivity(ctx, snap, read, readFull)
				settled, err := ReviewSettled(review, sl, board.ItemOwner(sl.ItemID), snap, read, p.canWrite(ctx, snap.Repo, res))
				f, feedbackErr := assessFeedback(sl, review, board.ItemOwner(sl.ItemID), snap, read, p.now(), p.canWrite(ctx, snap.Repo, res))
				if feedbackErr != nil {
					err = feedbackErr
				}
				if (f.pending() || f.Command != nil || sl.KeptApprovalHead != "" || (sl.TriageAsk != nil && !sl.TriageAsk.Closed)) && settled.Readiness != ReadinessNotReady {
					settled = reviewNotReady("review comments need a reply or a fix")
				} else if !f.Known && settled.Readiness != ReadinessNotReady {
					settled = unknown("review feedback incomplete")
				}
				if err != nil {
					if read.Err == nil && !read.reported {
						res.repoError(snap.Repo, sl.ID, err)
						read.reported = true
					}
					return nil
				}
				switch {
				case settled.Readiness == ReadinessNotReady:
					req.Reason = "no longer ready: " + settled.Reason
				case settled.Readiness == ReadinessReady && known:
					req.Success = true
				default:
					return nil
				}
			}
		}
		autoMergeReviewed := slices.ContainsFunc(board.Slices, func(sibling flow.Slice) bool {
			return sibling.ItemID == sl.ItemID && sibling.AutoMergeHoldGen > 0
		})
		if req.Success && ((autoMergeReviewed && item.PlanConfirmedTier && policy.AutoTierAllowed(item.ConfirmedTier)) ||
			(sl.LastAutoMergeAttempt != nil && sl.LastAutoMergeAttempt.HeadSHA == req.HeadSHA)) {
			if err := p.itemLiveMergeReadiness(ctx, item, board, policy, review); err != nil {
				if !errors.Is(err, errAutoMergeUnready) {
					res.Notes = append(res.Notes, sl.ID+": merge readiness held: "+err.Error())
					return nil
				}
				req.Success, req.Reason = false, errAutoMergeUnready.Error()
			}
		}
		if req.Success && sl.AutoMergeHold != nil {
			hold := sl.AutoMergeHold
			if sl.Status != flow.SliceApproved || !matchesMergeHead(sl, snap) || hold.HeadSHA != req.HeadSHA || hold.Generation != sl.AutoMergeHoldGen || sl.AutoMergeVeto != nil || sl.AutoMergeManualHead == req.HeadSHA || !item.PlanConfirmedTier || !policy.AutoTierAllowed(item.ConfirmedTier) || item.Status == flow.ItemDropped || item.Status == flow.ItemDone {
				return nil
			}
			if !p.now().Before(hold.ExpiresAt) {
				req.AutoMergeHoldGen = hold.Generation
				return &Action{Event: "auto-merge-hold-expire", RequestID: fmt.Sprintf("github:%s:hold-expire:%d", sl.ID, hold.Generation), Request: req}
			}
			return nil
		}
		prefix := fmt.Sprintf("github:%s:%s#%d:", req.SliceID, req.Repo, req.Number)
		var fact string
		var reconsiderationKey string
		switch {
		case req.Success && (sl.MergeAsk == nil && sl.AutoMergeHold == nil) && sl.Status == flow.SliceApproved:
			after := sl.LastMergeAskID
			if after == "" {
				after = "none"
			}
			fact = fmt.Sprintf("merge-ready:%s:after:%s:hold-gen:%d", req.HeadSHA, after, sl.AutoMergeHoldGen)
		case req.Success && sl.MergeAsk != nil && sl.Status == flow.SliceApproved:
			if !item.PlanConfirmedTier || !policy.AutoTierAllowed(item.ConfirmedTier) || sl.Adopted != nil || sl.AutoMergeVeto != nil || sl.AutoMergeManualHead == req.HeadSHA {
				return nil
			}
			fact = fmt.Sprintf("merge-ready:%s:ask:%s:hold-gen:%d:poll:%s", req.HeadSHA, sl.MergeAsk.ID, sl.AutoMergeHoldGen, res.pollID)
			if p.ReviewCache != nil {
				reconsiderationKey = p.reconsiderationKey(sl, board, item, policy, review, snap)
				if value, ok := p.ReviewCache.reconsiderations.Load(sl.ID); ok {
					entry := value.(mergeReconsideration)
					if entry.key == reconsiderationKey && p.now().Before(entry.next) {
						return nil
					}
				}
			}
		case !req.Success && (sl.MergeAsk != nil || sl.AutoMergeHold != nil):
			if sl.MergeAsk != nil {
				fact = "merge-unready:" + sl.MergeAsk.ID
			} else {
				if sl.AutoMergeHoldAsk != nil {
					req.AfterAskID = sl.AutoMergeHoldAsk.ID
					req.HeadSHA = sl.PR.HeadSHA
				}
				fact = fmt.Sprintf("merge-unready:%s:hold-gen:%d", req.HeadSHA, sl.AutoMergeHoldGen)
			}
		default:
			return nil
		}
		return &Action{Event: "merge-ready", RequestID: prefix + fact, Request: req, reconsiderationKey: reconsiderationKey}
	}
	// A successful hold evaluation can return no events when housekeeping
	// already expired it. Consider readiness for preflight without changing the
	// cached board; the fresh candidate must independently confirm no hold.
	action := candidate(sl, board, holdEvaluated)
	if action == nil {
		return
	}
	current, ok := p.preflight(ctx, sl, res)
	if !ok {
		return
	}
	next := candidate(current, res.round.board, false)
	if next == nil || next.Event != action.Event || next.RequestID != action.RequestID {
		return
	}
	if sl.MergeAsk != nil && (current.MergeAsk == nil || sl.MergeAsk.ID != current.MergeAsk.ID) {
		return
	}
	if sl.AutoMergeHoldAsk != nil && (current.AutoMergeHoldAsk == nil || sl.AutoMergeHoldAsk.ID != current.AutoMergeHoldAsk.ID) {
		return
	}
	p.recordActions(ctx, []Action{*next}, res)
}

// Cached reads share the round's board; writes invalidate it only on uncertain or
// eventful outcomes. Preflight reads remain explicit at guarded action boundaries.
func (p Poller) cachedSlice(ctx context.Context, res *PollResult, id string) (flow.Slice, error) {
	sl, _, err := p.cachedSliceBoard(ctx, res, id)
	return sl, err
}

func (p Poller) cachedSliceBoard(ctx context.Context, res *PollResult, id string) (flow.Slice, api.Board, error) {
	if res.round.stale {
		return p.freshSlice(ctx, res, id)
	}
	return boardSlice(res.round.board, id)
}

func boardSlice(board api.Board, id string) (flow.Slice, api.Board, error) {
	for _, sl := range board.Slices {
		if sl.ID == id {
			return sl, board, nil
		}
	}
	return flow.Slice{}, board, fmt.Errorf("slice %s no longer available", id)
}

func (p Poller) freshSlice(ctx context.Context, res *PollResult, id string) (flow.Slice, api.Board, error) {
	var board api.Board
	if err := p.Client.Get(ctx, "/v1/board", &board); err != nil {
		res.round.stale = true
		return flow.Slice{}, board, err
	}
	res.round = roundBoard{board: board}
	return boardSlice(board, id)
}

func sameRecordedPR(a, b flow.Slice) bool {
	if a.PR == nil || b.PR == nil {
		return a.PR == nil && b.PR == nil
	}
	return a.PR.Repo == b.PR.Repo && a.PR.Number == b.PR.Number && a.PR.HeadSHA == b.PR.HeadSHA && a.PR.HeadSeenAt.Equal(b.PR.HeadSeenAt)
}

// preflight preserves the existing read-to-write window; it is not an atomic fence.
func (p Poller) preflight(ctx context.Context, sl flow.Slice, res *PollResult) (flow.Slice, bool) {
	current, _, err := p.freshSlice(ctx, res, sl.ID)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return sl, false
	}
	if !sameRecordedPR(sl, current) || sl.Status != current.Status {
		res.Notes = append(res.Notes, sl.ID+": slice changed before action; deferred")
		return current, false
	}
	return current, true
}

func (p Poller) trackerPost(ctx context.Context, path, id string, req any, out *flow.Result, res *PollResult) error {
	err := p.Client.Post(ctx, path, id, req, out)
	if err != nil || (!out.Duplicate && len(out.Events) > 0) {
		res.round.stale = true
	}
	return err
}

func (p Poller) recordActions(ctx context.Context, actions []Action, res *PollResult) (merged, ok bool) {
	for _, action := range actions {
		var out flow.Result
		if err := p.trackerPost(ctx, "/v1/github/"+action.Event, action.RequestID, action.Request, &out, res); err != nil {
			var status *api.StatusError
			var conflict *flow.Error
			if action.Event == "ready-for-review" && action.Request.ReviewHoldGen != nil && errors.As(err, &conflict) &&
				conflict.Code == flow.CodeConflict && conflict.Message == flow.ReviewHoldGenerationConflict {
				res.Notes = append(res.Notes, action.String()+": "+err.Error())
				return merged, false
			}
			if action.Event == "human-review" && errors.As(err, &status) && status.Code == http.StatusConflict {
				res.Notes = append(res.Notes, action.String()+": "+err.Error())
				continue
			}
			res.Errors = append(res.Errors, action.String()+": "+err.Error())
			return merged, false
		}
		if action.Event == "human-review" || action.Event == "merge-hold" {
			res.Notes = append(res.Notes, out.Notes...)
		}
		if out.Duplicate && (action.Event == "merge-hold" || action.Event == "merge-hold-lifted") {
			return merged, false
		}
		if out.Duplicate && action.Event == "changes-requested" {
			res.Notes = append(res.Notes, action.Request.SliceID+": the change request from "+action.Request.By+" on this head was already acted on; waiting for them to review again")
		}
		if out.Duplicate && action.Event == "pr-rework" {
			res.Notes = append(res.Notes, action.String()+": already acted on at this head")
		}
		if !out.Duplicate && len(out.Events) > 0 {
			res.Recorded = append(res.Recorded, action)
		}
		if action.reconsiderationKey != "" && p.ReviewCache != nil && !out.Duplicate {
			id := action.Request.SliceID
			if len(out.Events) > 0 {
				p.ReviewCache.reconsiderations.Delete(id)
			} else {
				delay := time.Minute
				if value, ok := p.ReviewCache.reconsiderations.Load(id); ok {
					entry := value.(mergeReconsideration)
					if entry.key == action.reconsiderationKey {
						delay = min(entry.delay*2, time.Hour)
					}
				}
				p.ReviewCache.reconsiderations.Store(id, mergeReconsideration{action.reconsiderationKey, delay, p.now().Add(delay)})
			}
		}
		if action.Event == "merged" {
			merged = true
		}
	}
	return merged, true
}

func (p Poller) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p Poller) reportHumanReview(sl flow.Slice, snap *Snapshot, read *ActivityRead, decision HumanReviewEvaluation, res *PollResult) {
	res.Notes = append(res.Notes, decision.Notes...)
	if decision.Err != nil && read.Err == nil && !read.reported {
		res.repoError(snap.Repo, sl.ID, decision.Err)
		read.reported = true
	}
	for _, command := range decision.Skipped {
		if !p.Skipped.first(command.SliceID, command.ID) {
			continue
		}
		ref := command.URL
		if ref == "" {
			ref = command.ID
		}
		res.Notes = append(res.Notes, fmt.Sprintf("%s: review command %s by %s at %s is at or before the %s cutoff (%s); not acted on",
			command.SliceID, ref, command.Author, command.CreatedAt.UTC().Format(time.RFC3339Nano), command.Cutoff, command.CutoffAt.UTC().Format(time.RFC3339Nano)))
	}
}

func (p Poller) adoptAll(ctx context.Context, b api.Board, res *PollResult) {
	known := map[string]string{}
	for _, sl := range b.Slices {
		if sl.PR != nil {
			known[FormatPRRef(sl.PR.Repo, sl.PR.Number)] = sl.ID
		}
	}
	adopt := func(req api.AdoptRequest) {
		ref := FormatPRRef(req.Repo, req.Number)
		id := "github:adopt:" + ref
		if req.ItemID != "" {
			id = "github:adopt:" + req.ItemID + ":" + ref
		}
		action, notes, err := p.AdoptOne(ctx, req, id)
		res.Notes = append(res.Notes, notes...)
		if err != nil {
			var refusal *flow.Error
			if errors.As(err, &refusal) && (refusal.Code == flow.CodeConflict || refusal.Code == flow.CodeInvalid || refusal.Code == flow.CodeNoCapacity) {
				res.Notes = append(res.Notes, err.Error())
			} else {
				res.Errors = append(res.Errors, err.Error())
			}
			return
		}
		if action != nil {
			res.Recorded = append(res.Recorded, *action)
			known[ref] = action.Request.SliceID
		}
	}
	for _, it := range b.Items {
		if it.Status != flow.ItemReady || len(it.PRs) == 0 {
			continue
		}
		var candidates []*PullRequest
		var check int64
		prechecked := it.PRsComplete
		if prechecked {
			var proceed bool
			it, candidates, check, proceed = p.observeSourcePRs(ctx, it, res)
			if !proceed {
				continue
			}
		}
		failed := false
		for _, ref := range it.PRs {
			if id := known[ref]; id != "" {
				res.Notes = append(res.Notes, fmt.Sprintf("%s (%s) names %s, which slice %s already follows; a person must decide", it.ID, it.Ref, ref, id))
				failed = true
				break
			}
			if prechecked {
				continue
			}
			repo, num, err := ParsePRRef(ref)
			if err != nil {
				res.Errors = append(res.Errors, err.Error())
				failed = true
				break
			}
			pr, err := p.Adopt.PR(ctx, repo, num)
			if err != nil {
				res.repoError(repo, it.ID, err)
				failed = true
				break
			}
			candidates = append(candidates, pr)
		}
		if failed {
			continue
		}
		pr, err := ChooseSourcePR(candidates)
		if err != nil {
			res.Notes = append(res.Notes, it.ID+": "+err.Error())
			continue
		}
		if !adoptableHead(b.Forks, pr) {
			res.Notes = append(res.Notes, FormatPRRef(pr.Repo, pr.Number)+" comes from a fork; runners cannot push to it; not adopted")
			continue
		}
		adopt(api.AdoptRequest{ItemID: it.ID, Workstream: it.Workstream, Repo: pr.Repo, Number: pr.Number, HeadRepo: pr.HeadRepo, Branch: pr.HeadRef, HeadSHA: pr.HeadSHA, Author: pr.Author, PRCheck: check})
	}
	seen := map[string]bool{}
	for _, repo := range p.AdoptRepos {
		for _, ws := range b.Workstreams {
			if ws.AdoptLabel == "" {
				continue
			}
			prs, err := p.Adopt.LabelledPRs(ctx, repo, ws.AdoptLabel)
			if err != nil {
				res.repoError(repo, "", err)
				continue
			}
			for _, entry := range prs {
				ref := FormatPRRef(repo, entry.Number)
				if known[ref] != "" || seen[ref] {
					continue
				}
				seen[ref] = true
				matches := 0
				for _, stream := range b.Workstreams {
					if stream.AdoptLabel != "" {
						for _, label := range entry.Labels {
							if strings.EqualFold(label, stream.AdoptLabel) {
								matches++
								break
							}
						}
					}
				}
				if matches > 1 {
					res.Notes = append(res.Notes, ref+" has multiple workstream adoption labels; a person must decide")
					continue
				}
				if entry.CrossRepository && b.Forks[strings.ToLower(repo)] == "" {
					res.Notes = append(res.Notes, ref+" is labelled "+ws.AdoptLabel+" but comes from a fork; runners cannot push to it; not adopted")
					continue
				}
				pr, err := p.Adopt.PR(ctx, repo, entry.Number)
				if err != nil {
					res.repoError(repo, "", err)
					continue
				}
				if pr != nil && !adoptableHead(b.Forks, pr) {
					res.Notes = append(res.Notes, ref+" comes from a fork; runners cannot push to it; not adopted")
					continue
				}
				req, err := AdoptionFor(pr)
				if err != nil {
					res.Notes = append(res.Notes, err.Error())
					continue
				}
				req.Workstream = ws.Name
				adopt(req)
			}
		}
	}
}

func adoptableHead(forks map[string]string, pr *PullRequest) bool {
	return ValidRepo(pr.HeadRepo) && ((!pr.CrossRepository && strings.EqualFold(pr.Repo, pr.HeadRepo)) || strings.EqualFold(forks[strings.ToLower(pr.Repo)], pr.HeadRepo))
}

func (p Poller) observeSourcePRs(ctx context.Context, it flow.Item, res *PollResult) (flow.Item, []*PullRequest, int64, bool) {
	notedMissing := map[string]bool{}
	for attempt := 0; attempt < 2; attempt++ {
		var candidates []*PullRequest
		req := api.PRObservationRequest{ItemID: it.ID, Check: it.PRCheck}
		adoptCheck := it.PRCheck
		fetchFailed := false
		allTerminal := true
		for _, ref := range it.PRs {
			repo, number, err := ParsePRRef(ref)
			if err != nil {
				res.Errors = append(res.Errors, err.Error())
				fetchFailed = true
				continue
			}
			pr, err := p.Adopt.PR(ctx, repo, number)
			if err != nil {
				res.repoError(repo, it.ID, err)
				fetchFailed = true
				continue
			}
			if pr == nil {
				req.Unknown = true
				adoptCheck = 0
				if !notedMissing[ref] {
					res.Notes = append(res.Notes, fmt.Sprintf("%s (%s): GitHub could not resolve %s; earlier-work planning blocked", it.ID, it.Ref, ref))
					notedMissing[ref] = true
				}
				continue
			}
			if pr.UpdatedAt.IsZero() || pr.State == "" {
				fetchFailed = true
				continue
			}
			obs := flow.PRObservation{Ref: ref, State: strings.ToUpper(string(pr.State)), UpdatedAt: pr.UpdatedAt}
			allTerminal = allTerminal && obs.Terminal()
			req.Observations = append(req.Observations, obs)
			candidates = append(candidates, pr)
		}
		req.Unknown = req.Unknown || fetchFailed
		if req.Unknown {
			req.Observations = nil
		}
		err := p.Client.Post(ctx, "/v1/github/observe-prs", "", req, nil)
		if err == nil {
			return it, candidates, adoptCheck, !fetchFailed && !allTerminal
		}
		if flow.CodeOf(err) != flow.CodeConflict {
			res.Errors = append(res.Errors, it.ID+": "+err.Error())
			return it, nil, 0, false
		}
		if attempt == 0 {
			var board api.Board
			if err := p.Client.Get(ctx, "/v1/board", &board); err != nil {
				res.Errors = append(res.Errors, it.ID+": "+err.Error())
				return it, nil, 0, false
			}
			index := slices.IndexFunc(board.Items, func(item flow.Item) bool { return item.ID == it.ID })
			if index >= 0 && board.Items[index].Status == flow.ItemReady && board.Items[index].PRsComplete {
				it = board.Items[index]
				continue
			}
			res.Notes = append(res.Notes, fmt.Sprintf("%s (%s): PR observation conflicted and the item is no longer Ready with a complete PR list; adoption skipped", it.ID, it.Ref))
			return it, nil, 0, false
		}
	}
	res.Notes = append(res.Notes, fmt.Sprintf("%s (%s): PR observation conflicted twice; adoption skipped this round", it.ID, it.Ref))
	return it, nil, 0, false
}

func (p Poller) AdoptOne(ctx context.Context, req api.AdoptRequest, requestID string) (*Action, []string, error) {
	var out flow.Result
	if err := p.Client.Post(ctx, "/v1/github/adopt", requestID, req, &out); err != nil {
		return nil, nil, err
	}
	for _, ev := range out.Events {
		if ev.Type != flow.EvPRAdopted {
			continue
		}
		var data struct {
			Workstream string `json:"workstream"`
			Owner      string `json:"owner"`
			Item       string `json:"item_id"`
			Slice      string `json:"slice_id"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			return nil, nil, err
		}
		if out.Duplicate {
			return nil, []string{FormatPRRef(req.Repo, req.Number) + " is already followed by slice " + data.Slice}, nil
		}
		return &Action{Event: "adopted", Request: api.GitHubRequest{SliceID: data.Slice, Repo: req.Repo, Number: req.Number, By: req.Author}, AdoptionText: fmt.Sprintf("%s adopted as %s (slice %s) in workstream %s, owned by %s", FormatPRRef(req.Repo, req.Number), data.Item, data.Slice, data.Workstream, data.Owner)}, out.Notes, nil
	}
	return nil, out.Notes, nil
}

func (p Poller) roundBoard(ctx context.Context, res *PollResult) (api.Board, error) {
	if res.round.stale {
		var board api.Board
		if err := p.Client.Get(ctx, "/v1/board", &board); err != nil {
			return board, err
		}
		res.round = roundBoard{board: board}
	}
	return res.round.board, nil
}

type approvedReviewRead struct {
	key      string
	activity Activity
}

func approvedReviewKey(sl flow.Slice, snap *Snapshot, settings flow.ReviewSettings) string {
	data, _ := json.Marshal([]any{sl.ID, snap.Repo, snap.Number, snap.HeadSHA, snap.UpdatedAt, snap.ReviewDecision, snap.ReviewDecisionUnknown, snap.Reviews, settings, sl.Approvers, sl.ReviewReplies, sl.CriteriaSyncComments})
	return string(data)
}

func (p Poller) approvedChangeRequest(ctx context.Context, sl flow.Slice, snap *Snapshot, settings flow.ReviewSettings, read *ActivityRead, res *PollResult) bool {
	activity := read.Activity
	if activity == nil && p.ReviewCache != nil {
		if cached, ok := p.ReviewCache.approved.Load(sl.ID); ok {
			value := cached.(approvedReviewRead)
			if !snap.ReviewDecisionUnknown && value.key == approvedReviewKey(sl, snap, settings) {
				activity = &value.activity
			}
		}
	}
	return slices.ContainsFunc(latestVerdicts(snap.Reviews, sl.Approvers), func(verdict Review) bool {
		if verdict.State != ReviewChangesRequested || verdict.CommitSHA != snap.HeadSHA {
			return false
		}
		if activity == nil || activity.HeadSHA != snap.HeadSHA {
			return true
		}
		for _, body := range activity.ReviewBodies {
			if body.ID == verdict.ID && body.Author.Login == verdict.Author && body.CommitSHA == verdict.CommitSHA && body.State == verdict.State {
				counted, err := Counted(body.Comment, settings, sl, activity, p.canWrite(ctx, snap.Repo, res))
				return counted || err != nil
			}
		}
		return true
	})
}
