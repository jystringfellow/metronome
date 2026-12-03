package api_test

import (
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func humanReviewFixture(t *testing.T) (*flow.Engine, api.GitHubRequest) {
	t.Helper()
	ctx := t.Context()
	eng, err := flow.NewEngine(ctx, operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ok := boardRequireResult(t)
	ok(eng.SyncBacklog(ctx, "pat", "backlog", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	ok(eng.StartPlan(ctx, "pat", "start", "", "I1"))
	ok(eng.ProposePlan(ctx, "pat", "propose", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, "merger"))
	ok(eng.ApprovePlan(ctx, "merger", "plan-approved", "I1", new(int)))
	ok(eng.Claim(ctx, "runner", "claim", "runner", "", "I1.1"))
	ok(eng.Submit(ctx, "runner", "submit", "R1", "export"))
	ok(eng.PROpened(ctx, "github", "opened", "I1.1", "acme/app", 7, "head-a"))
	ok(eng.ChecksCompleted(ctx, "github", "checks", "I1.1", "head-a", true))
	ok(eng.ReadyForReview(ctx, "github", "review", "I1.1"))
	reviewers := []string{"ai", "other-ai"}
	ok(eng.SetReviewSettings(ctx, "operator", "review-settings", "default", flow.PartialReviewSettings{RequiredAIReviewers: &reviewers}))
	return eng, api.GitHubRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: "head-a", URL: "https://example.com/acme/app/pull/7", Reviewers: reviewers}
}

func humanReviewKey(req api.GitHubRequest) string {
	return flow.HumanReviewRaiseID(req.SliceID, req.Repo, req.Number, req.HeadSHA, req.Reviewers, req.AfterAskID)
}

func TestHumanReviewAskAPI(t *testing.T) {
	eng, req := humanReviewFixture(t)
	server := httptest.NewServer(api.Handler(eng))
	defer server.Close()
	ctx := t.Context()
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "github"}
	const raise = "/v1/github/human-review"
	const withdraw = "/v1/github/human-review-unready"
	postOK := func(path, key string, body any) flow.Result {
		t.Helper()
		var out flow.Result
		if err := client.Post(ctx, path, key, body, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	assertRejected := func(path, key string, body any, want flow.ErrorCode) {
		t.Helper()
		before := len(eng.EventsAfter(0, 0))
		if err := client.Post(ctx, path, key, body, nil); flow.CodeOf(err) != want || len(eng.EventsAfter(0, 0)) != before {
			t.Fatalf("got %v, want %s with no event", err, want)
		}
	}
	key := humanReviewKey(req)
	first := postOK(raise, key, req)
	retry := postOK(raise, key, req)
	if first.Duplicate || len(first.Events) != 1 || first.Events[0].Type != flow.EvFlagRaised || !retry.Duplicate || !reflect.DeepEqual(first.Events, retry.Events) {
		t.Fatal(first, retry)
	}
	for _, reviewers := range [][]string{{"other-ai"}, {"ai,other-ai"}} {
		changed := req
		changed.Reviewers = reviewers
		assertRejected(raise, key, changed, flow.CodeInvalid)
	}
	stale := req
	stale.AfterAskID = "F999"
	assertRejected(raise, humanReviewKey(stale), stale, flow.CodeConflict)
	assertRejected(withdraw, "not-the-request-id", api.GitHubRequest{ObservedState: "open"}, flow.CodeInvalid)
	assertRejected("/v1/flags", "manual-raise", api.FlagRequest{Subject: flow.Subject{Kind: flow.SubjectSlice, ID: req.SliceID}, Ask: flow.AskReview, Question: "Review"}, flow.CodeInvalid)
	postOK("/v1/tick", "tick", nil)
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil || len(board.Slices) != 1 || len(board.Flags) != 1 {
		t.Fatal(board, err)
	}
	flag := board.Flags[0]
	sl := board.Slices[0]
	if flag.Ask != flow.AskReview || sl.Status != flow.SliceInReview || sl.PR == nil || sl.PR.Repo != req.Repo ||
		sl.PR.Number != req.Number || sl.PR.HeadSHA != req.HeadSHA || sl.LastReviewAskID != flag.ID || sl.ReviewAskHead != req.HeadSHA ||
		len(sl.ReviewAsks) != 1 || sl.ReviewAsks[0].ID != flag.ID {
		t.Fatal(sl, flag)
	}
	var inbox []flow.Flag
	if err := client.Get(ctx, "/v1/inbox/pat", &inbox); err != nil || len(inbox) != 1 || inbox[0].ID != flag.ID || !strings.Contains(inbox[0].Question, req.URL) {
		t.Fatal(inbox, err)
	}
	client.Actor = "pat"
	assertRejected("/v1/flags/"+flag.ID+"/resolve", "manual-answer", api.AnswerRequest{Answer: "Done"}, flow.CodeConflict)
	client.Actor = "operator"
	postOK("/v1/workstreams/default/review", "reconfigured", api.ReviewSettingsRequest{RequiredAIReviewers: &[]string{"new-ai"}})
	client.Actor = "github"
	stale = req
	stale.AfterAskID = flag.ID
	assertRejected(raise, humanReviewKey(stale), stale, flow.CodeConflict)
	stale.Reviewers = []string{"new-ai"}
	stale.AfterAskID = ""
	assertRejected(raise, humanReviewKey(stale), stale, flow.CodeConflict)
}
