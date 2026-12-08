package github

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

type mergeObservation struct {
	snap       *Snapshot
	err        error
	read       ActivityRead
	reconciled bool
}

type mergePRKey struct {
	repo   string
	number int
}

type mergePathKey struct {
	mergePRKey
	head string
}

func matchesMergePR(sl flow.Slice, snap *Snapshot) bool {
	return sl.PR != nil && snap != nil && sl.PR.Repo == snap.Repo && sl.PR.Number == snap.Number
}

func matchesMergeHead(sl flow.Slice, snap *Snapshot) bool {
	return matchesMergePR(sl, snap) && snap.HeadSHA != "" && sl.PR.HeadSHA == snap.HeadSHA
}

func mergeBlockerKnown(snap *Snapshot) bool {
	if snap == nil || snap.State != PROpen || snap.unknown() {
		return false
	}
	if snap.conflicting() || snap.MergeState == "DIRTY" {
		return true
	}
	switch snap.MergeState {
	case "BEHIND", "BLOCKED", "CLEAN", "DRAFT", "HAS_HOOKS", "UNSTABLE":
		return snap.Mergeable == "MERGEABLE"
	}
	return false
}

func (p Poller) mergeFilesSource() MergeChangedFilesSource {
	if p.MergeFiles != nil {
		return p.MergeFiles
	}
	if source, ok := p.Source.(MergeChangedFilesSource); ok {
		return source
	}
	source, _ := p.Adopt.(MergeChangedFilesSource)
	return source
}

func (res *PollResult) cacheMergeIdentity(sl flow.Slice, pr *PullRequest, err error) mergeObservation {
	observation := mergeObservation{err: err}
	if err == nil && pr != nil && matchesMergePR(sl, &pr.Snapshot) {
		observation.snap = &pr.Snapshot
	}
	res.mergeIdentities[mergePRKey{sl.PR.Repo, sl.PR.Number}] = observation
	return observation
}

func (p Poller) evaluateMergeHolds(ctx context.Context, initial api.Board, res *PollResult) {
	count := func(board api.Board) {
		res.MergeHolds = 0
		for _, sl := range board.Slices {
			if sl.MergeHold != nil {
				res.MergeHolds++
			}
		}
	}
	count(initial)
	if len(res.mergeObservations) == 0 && !slices.ContainsFunc(initial.Slices, func(sl flow.Slice) bool {
		return sl.PR != nil && (sl.MergeHold != nil || sl.MergeHoldRecheck)
	}) {
		return
	}
	board, err := p.roundBoard(ctx, res)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		for _, sl := range initial.Slices {
			if _, followed := res.mergeObservations[sl.ID]; followed {
				p.withdrawMergeAsk(ctx, sl, "merge hold evaluation unavailable", res)
			}
		}
		return
	}
	count(board)
	res.reviewSettings(board)
	items := map[string]flow.ItemStatus{}
	for _, it := range board.Items {
		items[it.ID] = it.Status
	}
	terminal := func(sl flow.Slice) bool {
		return sl.Status == flow.SliceMerged || sl.Status == flow.SliceDropped || items[sl.ItemID] == flow.ItemDone || items[sl.ItemID] == flow.ItemDropped
	}
	for _, sl := range board.Slices {
		if sl.PR != nil && terminal(sl) && (sl.MergeHold != nil || sl.MergeHoldRecheck) {
			p.recordMergeHold(ctx, sl, nil, "held PR is terminal", res)
		}
	}
	ordered := slices.DeleteFunc(slices.Clone(board.Slices), func(sl flow.Slice) bool { return sl.PR == nil || terminal(sl) })
	slices.SortFunc(ordered, func(left, right flow.Slice) int {
		if flow.OlderPR(&left, &right) {
			return -1
		}
		if flow.OlderPR(&right, &left) {
			return 1
		}
		return 0
	})
	blockerObservation := func(sl flow.Slice) *Snapshot {
		if obs := res.mergeObservations[sl.ID]; obs.err == nil && matchesMergePR(sl, obs.snap) {
			return obs.snap
		}
		key := mergePRKey{sl.PR.Repo, sl.PR.Number}
		if prior, seen := res.mergeIdentities[key]; seen {
			return prior.snap
		}
		if p.Adopt != nil {
			pr, err := p.Adopt.PR(ctx, key.repo, key.number)
			if err == nil && pr != nil && sl.PushRepo != "" && !strings.EqualFold(sl.PushRepo, sl.Repo) {
				err = checkRecordedForkHead(sl, pr, key.repo, key.number)
			}
			if err != nil {
				res.repoError(key.repo, sl.ID, err)
			}
			return res.cacheMergeIdentity(sl, pr, err).snap
		}
		return nil
	}
	source := p.mergeFilesSource()
	type pathObservation struct {
		count int
		paths map[string]bool
	}
	complete := map[mergePathKey]pathObservation{}
	paths := func(snap *Snapshot) (map[string]bool, error) {
		if source == nil || snap.HeadSHA == "" || snap.ChangedFiles == nil || *snap.ChangedFiles < 0 {
			return nil, nil
		}
		key := mergePathKey{mergePRKey{snap.Repo, snap.Number}, snap.HeadSHA}
		count := *snap.ChangedFiles
		if cached, seen := complete[key]; seen {
			if cached.count != count {
				return nil, nil
			}
			return cached.paths, nil
		}
		changed, truncated, err := source.PRMergeChangedPaths(ctx, snap.Repo, snap.Number, snap.HeadSHA, count)
		if err != nil {
			res.repoError(snap.Repo, FormatPRRef(snap.Repo, snap.Number)+" changed paths", err)
		}
		if err != nil || truncated || changed == nil {
			return nil, err
		}
		set := make(map[string]bool, len(changed))
		for _, path := range changed {
			if path == "" || strings.ContainsRune(path, 0) {
				return nil, nil
			}
			set[path] = true
		}
		if len(set) < count || (count == 0 && len(set) != 0) {
			return nil, nil
		}
		complete[key] = pathObservation{count: count, paths: set}
		return set, nil
	}
	for index, sl := range ordered {
		obs, followed := res.mergeObservations[sl.ID]
		if !followed || (sl.Status != flow.SlicePROpen && sl.Status != flow.SliceInReview && sl.Status != flow.SliceApproved &&
			sl.MergeHold == nil && !sl.MergeHoldRecheck && sl.MergeAsk == nil && sl.AutoMergeHold == nil) {
			continue
		}
		if obs.err != nil || !obs.reconciled || !matchesMergeHead(sl, obs.snap) || obs.snap.State != PROpen || obs.snap.unknown() {
			p.withdrawMergeAsk(ctx, sl, "current PR observation unavailable for merge hold evaluation", res)
			continue
		}
		reason := "older PR no longer blocks this head"
		var blocker *flow.Slice
		unsafe := false
		var currentPathsErr error
		if res.mergeSettings[sl.Workstream].LandOlderFirst {
			for _, older := range ordered[:index] {
				if older.Workstream != sl.Workstream || older.PR.Repo != sl.PR.Repo || older.PR.Number == sl.PR.Number {
					continue
				}
				snap := blockerObservation(older)
				rework := older.Rework && older.ReworkReason == flow.ResumeConflictsWithBase
				if snap != nil && (snap.State == PRMerged || snap.State == PRClosed) {
					continue
				}
				if !mergeBlockerKnown(snap) {
					unsafe, reason = true, fmt.Sprintf("older PR #%d observation unavailable", older.PR.Number)
					blocker = &older
					break
				}
				if !rework && !snap.conflicting() && snap.MergeState != "DIRTY" {
					continue
				}
				olderPaths, _ := paths(snap)
				currentPaths, err := paths(obs.snap)
				currentPathsErr = err
				if olderPaths == nil || currentPaths == nil {
					unsafe, blocker, reason = true, &older, "complete head-pinned changed paths unavailable"
					break
				}
				for path := range currentPaths {
					if olderPaths[path] {
						unsafe, blocker, reason = true, &older, "changed paths overlap"
						break
					}
				}
				if unsafe {
					break
				}
			}
		}
		if unsafe {
			bypass := false
			if blocker != nil {
				before := len(res.Notes)
				ok := p.recordMergeHold(ctx, sl, blocker, reason, res)
				bypass = ok && slices.Contains(res.Notes[before:], flow.MergeHoldBypassed)
				if ok && !bypass {
					continue
				}
			}
			if !bypass || (currentPathsErr != nil && !errors.Is(currentPathsErr, ErrMergePathsUnavailable)) {
				p.withdrawMergeAsk(ctx, sl, reason, res)
				continue
			}
		} else if (sl.MergeHold != nil || sl.MergeHoldRecheck) && !p.recordMergeHold(ctx, sl, nil, reason, res) {
			p.withdrawMergeAsk(ctx, sl, "merge hold lift could not be recorded", res)
			continue
		}
		review, ok := res.settings[sl.Workstream]
		if !ok {
			review = flow.DefaultReviewSettings()
		}
		if sl.MergeAsk != nil || sl.AutoMergeHold != nil || (!obs.read.Truncated && obs.snap.readyToMerge(sl.Approvers)) {
			p.recordMergeReadiness(ctx, sl.ID, obs.snap, review, &obs.read, true, res)
		}
	}
	final, err := p.roundBoard(ctx, res)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return
	}
	count(final)
}

func (p Poller) recordMergeHold(ctx context.Context, sl flow.Slice, blocker *flow.Slice, reason string, res *PollResult) bool {
	current, ok := p.preflight(ctx, sl, res)
	if !ok || current.Version != sl.Version {
		return false
	}
	if blocker != nil {
		// A hold depends on two recorded PRs. Fence the blocker as well as the
		// target, then check the target again in that same dependency view.
		if _, ok := p.preflight(ctx, *blocker, res); !ok {
			return false
		}
		latest, _, err := boardSlice(res.round.board, sl.ID)
		if err != nil || !sameRecordedPR(current, latest) || current.Status != latest.Status || current.Version != latest.Version {
			return false
		}
		current = latest
		for _, ws := range res.round.board.Workstreams {
			if ws.Name == sl.Workstream && !ws.Merge.LandOlderFirst {
				return false
			}
		}
	}
	sl = current
	req := api.GitHubRequest{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, SliceVersion: sl.Version, Reason: reason}
	event := "merge-hold-lifted"
	if blocker != nil {
		event = "merge-hold"
		req.WaitsOnSlice, req.WaitsOnPR = blocker.ID, blocker.PR.Number
	}
	id := fmt.Sprintf("github:%s:%s#%d:%s:%s:%s", sl.ID, sl.PR.Repo, sl.PR.Number, event, sl.PR.HeadSHA, res.pollID)
	_, ok = p.recordActions(ctx, []Action{{Event: event, RequestID: id, Request: req}}, res)
	return ok
}

func mergeAskWithdrawal(sl flow.Slice, reason string) *Action {
	ask := sl.MergeAsk
	if ask == nil {
		ask = sl.AutoMergeHoldAsk
	}
	if ask == nil || sl.PR == nil {
		return nil
	}
	req := api.GitHubRequest{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, AfterAskID: ask.ID, Reason: reason}
	id := fmt.Sprintf("github:%s:%s#%d:merge-unready:%s", sl.ID, sl.PR.Repo, sl.PR.Number, ask.ID)
	return &Action{Event: "merge-ready", RequestID: id, Request: req}
}

func (p Poller) withdrawMergeAsk(ctx context.Context, sl flow.Slice, reason string, res *PollResult) {
	action := mergeAskWithdrawal(sl, reason)
	if action == nil {
		return
	}
	p.recordActions(ctx, []Action{*action}, res)
}
