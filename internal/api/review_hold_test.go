package api_test

import (
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func reviewHoldBoardFixture(t *testing.T) (*flow.Engine, flow.RecordReviewHoldRequest) {
	t.Helper()
	eng, _ := boardEngine(t)
	ok := boardRequireResult(t)
	ctx := t.Context()
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Example work", Owner: "pat",
		Slices: []flow.SliceSpec{{Title: "Example slice", Repo: "acme/app"}}}}))
	ok(eng.StartPlan(ctx, "pat", "", "default", "I1"))
	ok(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	ok(eng.Claim(ctx, "runner", "", "runner", "", "I1.1"))
	ok(eng.Submit(ctx, "runner", "", "R1", "example"))
	ok(eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 7, "head-a"))
	ok(eng.ChecksCompleted(ctx, "github", "", "I1.1", "head-a", true))
	return eng, flow.RecordReviewHoldRequest{
		ReviewHoldTarget: flow.ReviewHoldTarget{SliceID: "I1.1", Repo: "acme/app", Number: 7, Head: "head-a"},
		ActivityHead:     "head-a", Kind: "threads", Reason: flow.ReviewThreadsReason,
		Threads: []flow.HeldThread{{ID: "T1", URL: "https://example.com/acme/app/pull/7#comment-1", Path: "app.go", Line: 12}},
	}
}

func TestReviewHoldHTTPFenceAndManualEntry(t *testing.T) {
	eng, record := reviewHoldBoardFixture(t)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: api.LocalHTTP(api.Handler(eng))}
	var out flow.Result
	ctx := t.Context()
	clear := flow.ClearReviewHoldRequest{ReviewHoldTarget: record.ReviewHoldTarget, ObservedState: "closed", Reason: "PR closed"}
	before := eng.LastSeq()
	if err := client.Post(ctx, "/v1/github/review-hold-cleared", clear.RequestID(), clear, &out); err != nil || len(out.Events) != 0 || eng.LastSeq() != before {
		t.Fatal(out, err)
	}
	if err := client.Post(ctx, "/v1/github/review-hold", record.RequestID(), record, &out); err != nil || len(out.Events) != 1 {
		t.Fatal(out, err)
	}
	zero := 0
	ready := api.GitHubRequest{SliceID: record.SliceID, Repo: record.Repo, Number: record.Number, HeadSHA: record.Head, ReviewHoldGen: &zero}
	if err := client.Post(ctx, "/v1/github/ready-for-review", "", ready, nil); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatal(err)
	}
	ready.ReviewHoldGen = nil
	if err := client.Post(ctx, "/v1/github/ready-for-review", "", ready, &out); err != nil || len(out.Events) != 1 || out.Events[0].Type != flow.EvPRReadyForReview {
		t.Fatal(out, err)
	}
	if sl := getReviewReadBoard(t, client).Slices[0]; sl.ReviewHold != nil || sl.ReviewHoldGen != 2 || sl.Status != flow.SliceInReview {
		t.Fatal(sl)
	}
}
