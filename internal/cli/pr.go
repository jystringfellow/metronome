package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func (a *app) prFooter(ctx context.Context, workstream string) (string, error) {
	var streams []flow.WorkstreamView
	if err := a.client.Get(ctx, "/v1/workstreams", &streams); err != nil {
		return "", err
	}
	for _, stream := range streams {
		if stream.Name == workstream {
			return stream.Review.PRFooter, nil
		}
	}
	return "", fmt.Errorf("workstream %q not found while reading PR footer", workstream)
}

func (a *app) reuseBranchPR(ctx context.Context, repo, branch string) (bool, error) {
	pr, err := a.prs.PRForBranch(ctx, repo, branch)
	return a.reusePR(repo, branch, pr, err)
}

func (a *app) reusePR(repo, branch string, pr *github.Snapshot, err error) (bool, error) {
	if err != nil || pr == nil {
		return false, err
	}
	switch pr.State {
	case github.PROpen:
		fmt.Fprintf(a.errOut, "metronome run: PR %s#%d is already open for branch %s; not opening another\n", repo, pr.Number, branch)
		return true, nil
	case github.PRClosed, github.PRMerged:
		return false, fmt.Errorf("PR %s#%d is %s; not opening another for branch %s", repo, pr.Number, pr.State, branch)
	default:
		return false, fmt.Errorf("unknown PR state %q", pr.State)
	}
}

func prHead(b brief, branch string) string {
	if b.Slice.PushRepo != "" && !strings.EqualFold(b.Slice.PushRepo, b.Slice.Repo) {
		owner, _, _ := strings.Cut(b.Slice.PushRepo, "/")
		return owner + ":" + branch
	}
	return branch
}

func (a *app) openSubmittedPR(ctx context.Context, b brief, branch string, summary io.Reader, options runOptions) error {
	text, err := io.ReadAll(io.LimitReader(summary, maxPRSummary+1))
	if err != nil {
		return err
	}
	if a.unsafeArtifact(string(text)) {
		return fmt.Errorf("PR summary contained a credential")
	}
	var live brief
	if err := a.client.Get(ctx, "/v1/runs/"+escapePathSegment(b.Claim.RunID)+"/brief", &live); err != nil {
		return fmt.Errorf("read current criteria before opening PR: %w", err)
	}
	claimedPush, livePush := b.Slice.PushRepo, live.Slice.PushRepo
	if claimedPush == "" {
		claimedPush = b.Slice.Repo
	}
	if livePush == "" {
		livePush = live.Slice.Repo
	}
	if live.Claim.RunID != b.Claim.RunID || live.Slice.ID != b.Slice.ID || live.Slice.Repo != b.Slice.Repo || !strings.EqualFold(livePush, claimedPush) {
		return fmt.Errorf("live brief identity changed")
	}
	if live.Slice.Status == flow.SliceDropped {
		return fmt.Errorf("slice %s is dropped; refusing to open a PR", live.Slice.ID)
	}
	b = live
	repo := b.Slice.Repo
	if !github.ValidRepo(repo) {
		return fmt.Errorf("invalid repository %q", repo)
	}
	footer, err := a.prFooter(ctx, b.Claim.Workstream)
	if err != nil {
		return err
	}
	head := prHead(b, branch)
	headRepo := ""
	reuse := func() (bool, error) { return a.reuseBranchPR(ctx, repo, branch) }
	if b.Slice.PushRepo != "" && !strings.EqualFold(b.Slice.PushRepo, repo) {
		if !github.ValidRepo(b.Slice.PushRepo) {
			return fmt.Errorf("invalid push repository %q", b.Slice.PushRepo)
		}
		headRepo = b.Slice.PushRepo
		finder, ok := a.prs.(github.ForkPRFinder)
		if !ok {
			return fmt.Errorf("fork PR lookup is unavailable")
		}
		reuse = func() (bool, error) {
			pr, err := finder.ForkPR(ctx, repo, b.Slice.PushRepo, branch, true)
			if err != nil || pr == nil {
				return false, err
			}
			return a.reusePR(repo, head, &pr.Snapshot, nil)
		}
	}
	if found, err := reuse(); found || err != nil {
		return err
	}
	base := options.prBase
	if base == "" {
		base, err = a.prOpener.DefaultBranch(ctx, repo)
		if err != nil {
			return err
		}
	}

	pr := github.NewPR{Title: prTitle(b), Body: prBody(b, branch, string(text), footer), Base: base, Head: head, HeadRepo: headRepo, Draft: options.draft}
	number, url, err := a.prOpener.CreatePR(ctx, repo, pr)
	if errors.Is(err, github.ErrPRRejected) {
		if found, lookupErr := reuse(); found || lookupErr != nil {
			return lookupErr
		}
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(a.errOut, "metronome run: opened PR %s#%d for run %s on branch %s: %s\n", repo, number, b.Claim.RunID, branch, url)
	return nil
}

func criteriaBodyEditor(source any) github.PRBodyEditor {
	editor, _ := source.(github.PRBodyEditor)
	return editor
}
