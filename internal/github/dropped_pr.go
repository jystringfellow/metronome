package github

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func (p Poller) followDroppedPR(ctx context.Context, sl flow.Slice, res *PollResult) {
	if sl.PR == nil {
		return
	}
	req := flow.DroppedPRObservation{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number}
	if sl.DroppedPRMerged != nil && *sl.DroppedPRMerged == req {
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
		diagnostic(err)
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
	case PROpen, PRClosed:
		return
	case PRMerged:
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
