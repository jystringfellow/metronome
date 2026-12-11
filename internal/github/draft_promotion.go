package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/jystringfellow/metronome/internal/flow"
)

type DraftPromoter interface {
	DraftHistory(ctx context.Context, repo string, number int) (convertedToDraft bool, err error)
	MarkReadyForReview(ctx context.Context, repo string, number int) error
}

type DraftPromotionTracker struct {
	mu        sync.Mutex
	succeeded map[string]bool
	attempted map[string]string
}

func (t *DraftPromotionTracker) begin(key, pollID string) bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.succeeded[key] || t.attempted[key] == pollID {
		return false
	}
	if t.attempted == nil {
		t.attempted = map[string]string{}
	}
	t.attempted[key] = pollID
	return true
}

func (t *DraftPromotionTracker) settle(key string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.succeeded == nil {
		t.succeeded = map[string]bool{}
	}
	t.succeeded[key] = true
	delete(t.attempted, key)
}

func draftPromotionKey(sl flow.Slice, snap *Snapshot) string {
	return fmt.Sprintf("github:%s:%s#%d:promote-draft:%s:v%d", sl.ID, snap.Repo, snap.Number, snap.HeadSHA, sl.Version)
}

func draftPromotionEligible(sl flow.Slice, snap *Snapshot, askIDs []string) bool {
	if snap == nil || !sl.MatchesPR(snap.Repo, snap.Number) || snap.State != PROpen || !snap.Draft {
		return false
	}
	if sl.PR.HeadSHA != snap.HeadSHA || !sl.PR.ChecksRecorded || !sl.PR.ChecksGreen || snap.HeadChecks != ChecksSuccess {
		return false
	}
	if sl.Adopted != nil || sl.Status != flow.SlicePROpen || sl.RunID != "" {
		return false
	}
	if sl.ReviewHold != nil || sl.MergeAsk != nil || sl.MergeHold != nil || sl.AutoMergeHold != nil || sl.AutoMergeVeto != nil {
		return false
	}
	if (sl.TriageAsk != nil && !sl.TriageAsk.Closed) || sl.AmendHold || len(askIDs) > 0 {
		return false
	}
	return true
}

func (p Poller) promoteDraft(ctx context.Context, sl flow.Slice, snap *Snapshot, review flow.ReviewSettings, askIDs []string, res *PollResult) {
	if p.Drafts == nil || review.PromoteDrafts != flow.PromoteDraftsChecksGreen || !draftPromotionEligible(sl, snap, askIDs) {
		return
	}
	key := draftPromotionKey(sl, snap)
	if !p.DraftPromotions.begin(key, res.pollID) {
		return
	}
	converted, err := p.Drafts.DraftHistory(ctx, snap.Repo, snap.Number)
	if err != nil {
		res.Notes = append(res.Notes, fmt.Sprintf("%s: draft promotion held: timeline unavailable: %s", sl.ID, err))
		return
	}
	if converted {
		p.DraftPromotions.settle(key)
		return
	}
	if err := p.Drafts.MarkReadyForReview(ctx, snap.Repo, snap.Number); err != nil {
		res.Notes = append(res.Notes, fmt.Sprintf("%s: draft promotion failed: %s", sl.ID, err))
		return
	}
	p.DraftPromotions.settle(key)
	res.Notes = append(res.Notes, fmt.Sprintf("%s: marked draft %s ready for review on green checks at %s", sl.ID, FormatPRRef(snap.Repo, snap.Number), short(snap.HeadSHA)))
}

func (g GH) DraftHistory(ctx context.Context, repo string, number int) (bool, error) {
	owner, name, _ := strings.Cut(repo, "/")
	data, err := g.call(ctx, repo, "api", "graphql", "-f", `query=query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){pullRequest(number:$number){timelineItems(itemTypes:[CONVERT_TO_DRAFT_EVENT]){totalCount}}}}`,
		"-f", "owner="+owner, "-f", "name="+name, "-F", "number="+strconv.Itoa(number))
	if err != nil {
		return false, err
	}
	var result struct {
		Data struct {
			Repository struct {
				PullRequest *struct {
					TimelineItems *struct{ TotalCount int }
				}
			}
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return false, err
	}
	pr := result.Data.Repository.PullRequest
	if pr == nil || pr.TimelineItems == nil {
		return false, fmt.Errorf("timeline for %s unavailable", FormatPRRef(repo, number))
	}
	return pr.TimelineItems.TotalCount > 0, nil
}

func (g GH) MarkReadyForReview(ctx context.Context, repo string, number int) error {
	owner, name, _ := strings.Cut(repo, "/")
	data, err := g.call(ctx, repo, "api", "graphql", "-f", `query=query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){pullRequest(number:$number){id}}}`,
		"-f", "owner="+owner, "-f", "name="+name, "-F", "number="+strconv.Itoa(number))
	if err != nil {
		return err
	}
	var lookup struct {
		Data struct {
			Repository struct {
				PullRequest *struct{ ID string }
			}
		}
	}
	if err := json.Unmarshal(data, &lookup); err != nil {
		return err
	}
	if lookup.Data.Repository.PullRequest == nil || lookup.Data.Repository.PullRequest.ID == "" {
		return fmt.Errorf("missing pull request ID for %s", FormatPRRef(repo, number))
	}
	data, err = g.call(ctx, repo, "api", "graphql", "-f", `query=mutation($id:ID!){markPullRequestReadyForReview(input:{pullRequestId:$id}){pullRequest{isDraft}}}`,
		"-f", "id="+lookup.Data.Repository.PullRequest.ID)
	if err != nil {
		return err
	}
	var result struct {
		Data struct {
			MarkPullRequestReadyForReview struct {
				PullRequest *struct{ IsDraft bool }
			}
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	if pr := result.Data.MarkPullRequestReadyForReview.PullRequest; pr == nil || pr.IsDraft {
		return fmt.Errorf("GitHub did not confirm %s left draft", FormatPRRef(repo, number))
	}
	return nil
}
