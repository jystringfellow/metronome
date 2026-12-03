package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

const AttemptGrace = 15 * time.Minute

func (snap *Snapshot) unknown() bool {
	return snap.Mergeable == "UNKNOWN" || snap.MergeState == "UNKNOWN"
}
func (snap *Snapshot) conflicting() bool { return snap.Mergeable == "CONFLICTING" }
func (snap *Snapshot) behind() bool {
	return snap.Mergeable == "MERGEABLE" && snap.MergeState == "BEHIND"
}

func (snap *Snapshot) reviewBlocker(approvers []string) string {
	approved := false
	for _, review := range latestVerdicts(snap.Reviews, approvers) {
		switch review.State {
		case ReviewChangesRequested:
			return "no longer ready: changes requested by " + review.Author
		case ReviewApproved:
			approved = approved || review.CommitSHA == snap.HeadSHA
		}
	}
	if !approved {
		return "no longer ready: no approving review on the head"
	}
	return ""
}

func (snap *Snapshot) readyToMerge(approvers []string) bool {
	return snap.mergeReadiness(approvers).Readiness == ReadinessReady
}

func (snap *Snapshot) mergeReadiness(approvers []string) HumanReviewResult {
	switch {
	case snap.State == PRMerged:
		return reviewNotReady("PR merged")
	case snap.State == PRClosed:
		return reviewNotReady("PR closed without merging")
	case snap.State != PROpen:
		return reviewNotReady("no longer ready: PR is not open")
	case snap.Draft || snap.MergeState == "DRAFT":
		return reviewNotReady("no longer ready: PR is a draft")
	case snap.conflicting() || snap.MergeState == "DIRTY":
		return reviewNotReady("no longer ready: merge conflict")
	case snap.MergeState == "BEHIND":
		return reviewNotReady("no longer ready: behind its base")
	case snap.MergeState == "BLOCKED":
		return reviewNotReady("no longer ready: GitHub blocks the merge")
	case snap.HeadChecks == ChecksFailure:
		return reviewNotReady("no longer ready: checks failed")
	case snap.HeadChecks != ChecksSuccess:
		return reviewNotReady("no longer ready: checks are not green")
	case snap.ReviewsIncomplete:
		return HumanReviewResult{ReadinessUnknown, "review list incomplete"}
	}
	if blocker := snap.reviewBlocker(approvers); blocker != "" {
		return reviewNotReady(blocker)
	}
	if snap.unknown() {
		return HumanReviewResult{ReadinessUnknown, "GitHub is still computing mergeability"}
	}
	if snap.Mergeable != "MERGEABLE" {
		return reviewNotReady("no longer ready: PR is not mergeable")
	}
	switch snap.MergeState {
	case "CLEAN", "HAS_HOOKS", "UNSTABLE":
		return HumanReviewResult{Readiness: ReadinessReady}
	default:
		return reviewNotReady("no longer ready: merge state unavailable")
	}
}

type MergeSource interface {
	UpdateBranch(context.Context, string, int, string) error
	RerunFailedChecks(context.Context, string, string, RerunScope) error
}

func (g GH) UpdateBranch(ctx context.Context, repo string, number int, head string) error {
	_, err := g.call(ctx, repo, "api", "-X", "PUT", fmt.Sprintf("repos/%s/pulls/%d/update-branch", repo, number), "-f", "expected_head_sha="+head)
	return err
}

func (g GH) RerunFailedChecks(ctx context.Context, repo, head string, scope RerunScope) error {
	data, err := g.call(ctx, repo, "api", "-X", "GET", "repos/"+repo+"/actions/runs", "-f", "head_sha="+head, "-f", "per_page=100")
	if err != nil {
		return err
	}
	var response struct {
		Runs []struct {
			ID         int64  `json:"id"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"workflow_runs"`
		Total int `json:"total_count"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return err
	}
	if response.Total > len(response.Runs) {
		return errors.New("incomplete GitHub Actions run list")
	}
	found := false
	for _, run := range response.Runs {
		if scope.Scoped && !slices.Contains(scope.Runs, run.ID) {
			continue
		}
		if run.Status != "completed" || run.Conclusion == "success" || run.Conclusion == "neutral" || run.Conclusion == "skipped" {
			continue
		}
		found = true
		if _, err := g.call(ctx, repo, "api", "-X", "POST", fmt.Sprintf("repos/%s/actions/runs/%d/rerun-failed-jobs", repo, run.ID)); err != nil {
			return err
		}
	}
	if !found {
		if scope.Scoped {
			return fmt.Errorf("no failed GitHub Actions run of a required check on %s to re-run", head)
		}
		return fmt.Errorf("no failed GitHub Actions run on %s to re-run", head)
	}
	return nil
}

type Step struct {
	Kind        string
	Reason      string
	Detail      string
	RecordRerun bool
}

func MergeStep(sl flow.Slice, snap *Snapshot, settings flow.MergeSettings, now time.Time) Step {
	if snap == nil || snap.State != PROpen || snap.Draft || snap.unknown() || (snap.conflicting() && settings.OnConflict == "rework") || sl.PR == nil || sl.PR.HeadSHA != snap.HeadSHA || sl.PR.Repo != snap.Repo || sl.PR.Number != snap.Number {
		return Step{}
	}
	if sl.Status != flow.SlicePROpen && sl.Status != flow.SliceInReview && sl.Status != flow.SliceApproved {
		return Step{}
	}
	if sl.Status == flow.SliceApproved && snap.HeadChecks == ChecksFailure {
		if settings.OnRedAfterApproval != "rerun_then_rework" {
			return Step{}
		}
		attempt := sl.ChecksRerun
		if attempt == nil || attempt.HeadSHA != snap.HeadSHA {
			if len(snap.Unrerunnable) > 0 {
				return Step{Kind: "rework", Reason: flow.ResumeChecksFailedAfterApproval, Detail: "re-run not possible: " + strings.Join(snap.Unrerunnable, ", ") + " are not GitHub Actions runs", RecordRerun: true}
			}
			return Step{Kind: "rerun"}
		}
		if snap.FailedAt.After(attempt.FailedAt) {
			return Step{Kind: "rework", Reason: flow.ResumeChecksFailedAfterApproval, Detail: "failed again after re-run"}
		}
		if now.Sub(attempt.At) >= AttemptGrace {
			return Step{Kind: "rework", Reason: flow.ResumeChecksFailedAfterApproval, Detail: "re-run reported no new result within 15m"}
		}
		return Step{Kind: "wait", Detail: "waiting for re-run result"}
	}
	if snap.behind() && settings.OnBehind == "update" {
		attempt := sl.BranchUpdate
		if attempt == nil || attempt.HeadSHA != snap.HeadSHA {
			return Step{Kind: "update"}
		}
		if now.Sub(attempt.At) >= AttemptGrace {
			return Step{Kind: "rework", Reason: flow.ResumeBranchUpdateFailed, Detail: "GitHub accepted the update but the head did not move within 15m"}
		}
		return Step{Kind: "wait", Detail: "waiting for branch update"}
	}
	return Step{}
}

func mergeDetail(text string) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, githubapp.Redact(text))
	if len(text) > 500 {
		text = text[:500]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	return text
}

func (p Poller) mergeEffects(ctx context.Context, sl flow.Slice, snap *Snapshot, settings flow.MergeSettings, res *PollResult) {
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	step := MergeStep(sl, snap, settings, now)
	if step.Kind == "" {
		return
	}
	if step.Kind == "wait" {
		res.Notes = append(res.Notes, sl.ID+": "+step.Detail)
		return
	}
	base := api.GitHubRequest{SliceID: sl.ID, Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA}
	prefix := fmt.Sprintf("github:%s:%s#%d:", sl.ID, snap.Repo, snap.Number)
	rework := func(reason, detail string) {
		req := base
		req.Reason, req.Detail = reason, mergeDetail(detail)
		p.recordActions(ctx, []Action{{Event: "pr-rework", RequestID: prefix + reworkFact(sl, reason, snap.HeadSHA), Request: req}}, res)
	}
	if step.Kind == "rework" && !step.RecordRerun {
		rework(step.Reason, step.Detail)
		return
	}
	event, reason := "branch-update", flow.ResumeBranchUpdateFailed
	kind := step.Kind
	if step.RecordRerun {
		kind = "rerun"
	}
	if kind == "rerun" {
		event, reason = "checks-rerun", flow.ResumeChecksFailedAfterApproval
		// Record all-check timing so a later round in either mode needs a newer failure.
		base.FailedAt = snap.rerunBaseline()
	}
	action := Action{Event: event, RequestID: prefix + kind + ":" + snap.HeadSHA, Request: base}
	var out flow.Result
	if err := p.Client.Post(ctx, "/v1/github/"+event, action.RequestID, base, &out); err != nil {
		var refusal *flow.Error
		if !errors.As(err, &refusal) || refusal.Code != flow.CodeConflict {
			res.Errors = append(res.Errors, action.String()+": "+err.Error())
		}
		return
	}
	if out.Duplicate || len(out.Events) == 0 {
		return
	}
	res.Recorded = append(res.Recorded, action)
	var err error
	switch {
	case step.RecordRerun:
		err = errors.New(step.Detail)
	case p.Merges == nil:
		err = errors.New("GitHub merge actions unavailable")
	case step.Kind == "update":
		err = p.Merges.UpdateBranch(ctx, snap.Repo, snap.Number, snap.HeadSHA)
	default:
		err = p.Merges.RerunFailedChecks(ctx, snap.Repo, snap.HeadSHA, snap.RerunScope)
	}
	if err != nil {
		rework(reason, err.Error())
	}
}

func reworkFact(sl flow.Slice, reason, head string) string {
	fact := "rework:" + reason + ":" + head
	if reason == flow.ResumeChecksFailedAfterApproval {
		fact += fmt.Sprintf(":v%d", sl.Version)
	}
	return fact
}
