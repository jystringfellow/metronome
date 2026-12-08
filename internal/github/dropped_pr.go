package github

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func (p Poller) followDroppedPR(ctx context.Context, sl flow.Slice, res *PollResult) {
	if sl.PR == nil || res.missing[strings.ToLower(sl.PR.Repo)] {
		return
	}
	req := flow.DroppedPRObservation{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number}
	if sl.DroppedPRMerged != nil && *sl.DroppedPRMerged == req {
		return
	}
	if !p.DroppedPRs.due(req, p.now()) {
		return
	}
	ref := FormatPRRef(sl.PR.Repo, sl.PR.Number)
	diagnostic := func(err error) {
		res.Errors = append(res.Errors, fmt.Sprintf("%s: dropped slice %s retained PR %s: %s", sl.ItemID, sl.ID, ref, err))
	}
	if !ValidRepo(sl.PR.Repo) || sl.PR.Number <= 0 {
		diagnostic(fmt.Errorf("invalid PR identity"))
		return
	}
	source := p.Adopt
	if source == nil {
		source, _ = p.Source.(PRSource)
	}
	if source == nil {
		diagnostic(fmt.Errorf("exact PR lookup is unavailable"))
		return
	}
	pr, err := source.PR(ctx, sl.PR.Repo, sl.PR.Number)
	if err != nil {
		res.repoError(sl.PR.Repo, fmt.Sprintf("%s: dropped slice %s retained PR %s", sl.ItemID, sl.ID, ref), err)
		return
	}
	if pr == nil {
		diagnostic(fmt.Errorf("PR lookup returned no result"))
		return
	}
	if !strings.EqualFold(pr.Repo, sl.PR.Repo) || pr.Number != sl.PR.Number {
		diagnostic(fmt.Errorf("PR lookup returned a different identity"))
		return
	}
	switch pr.State {
	case PROpen:
		p.DroppedPRs.clear(req)
		return
	case PRClosed:
		window := p.DroppedPRClosedWindow
		if window == 0 {
			window = DefaultDroppedPRClosedWindow
		}
		p.DroppedPRs.closed(req, pr, p.now(), window)
		return
	case PRMerged:
		p.DroppedPRs.clear(req)
	default:
		diagnostic(fmt.Errorf("unknown PR state %q", pr.State))
		return
	}
	var result flow.Result
	err = p.Client.Post(ctx, "/v1/github/dropped-pr-merged", flow.DroppedPRMergedID(req), api.GitHubRequest{SliceID: sl.ID, Repo: req.Repo, Number: req.Number}, &result)
	if err != nil {
		diagnostic(err)
		return
	}
	if result.Duplicate {
		return
	}
	detail := ""
	if pr.MergeCommit != "" {
		detail += " at commit " + pr.MergeCommit
	}
	if !pr.MergedAt.IsZero() {
		detail += " on " + pr.MergedAt.UTC().Format(time.RFC3339)
	}
	res.Notes = append(res.Notes, fmt.Sprintf("%s: dropped slice %s retained PR %s merged on GitHub%s; item owner must reconcile shipped code", sl.ItemID, sl.ID, ref, detail))
}

// DefaultDroppedPRClosedWindow bounds observations of an inactive closed retained PR.
const DefaultDroppedPRClosedWindow = 7 * 24 * time.Hour

// DroppedPRTracker keeps closed retained-PR polling state for one poller process.
// Its zero value is ready for use. A nil tracker disables back-off and retirement.
type DroppedPRTracker struct {
	mu        sync.Mutex
	closedPRs map[flow.DroppedPRObservation]droppedPRClosed
}

type droppedPRClosed struct {
	baseline  time.Time
	timestamp time.Time
	next      time.Time
	delay     time.Duration
	retired   bool
}

func (t *DroppedPRTracker) due(key flow.DroppedPRObservation, now time.Time) bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	state := t.closedPRs[key]
	return !state.retired && !now.Before(state.next)
}

func (t *DroppedPRTracker) clear(key flow.DroppedPRObservation) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.closedPRs, key)
}

func (t *DroppedPRTracker) closed(key flow.DroppedPRObservation, pr *PullRequest, now time.Time, window time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closedPRs == nil {
		t.closedPRs = make(map[flow.DroppedPRObservation]droppedPRClosed)
	}
	state, exists := t.closedPRs[key]
	if state.retired {
		return
	}
	timestamp := pr.ClosedAt
	if pr.UpdatedAt.After(timestamp) {
		timestamp = pr.UpdatedAt
	}
	if !exists || timestamp.After(state.timestamp) {
		baseline := timestamp
		if baseline.IsZero() || baseline.After(now) {
			baseline = now
		}
		// Remember the source timestamp separately: an unchanged future timestamp
		// must not move the clamped baseline on every observation.
		state = droppedPRClosed{baseline: baseline, timestamp: timestamp}
	}
	deadline := state.baseline.Add(window)
	if !now.Before(deadline) {
		state.retired = true
	} else {
		if state.delay == 0 {
			state.delay = 5 * time.Minute
		} else {
			state.delay *= 2
		}
		if state.delay > 24*time.Hour {
			state.delay = 24 * time.Hour
		}
		state.next = now.Add(state.delay)
		if state.next.After(deadline) {
			state.next = deadline
		}
	}
	t.closedPRs[key] = state
}
