package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

type boardApprovalVerifier struct{}

func (boardApprovalVerifier) VerifyApproval(_ context.Context, s flow.ApprovalScope) (flow.ApprovalEvidence, error) {
	return flow.ApprovalEvidence{SliceID: s.Slice.ID, ReviewID: "example-review", HeadSHA: s.Slice.PR.HeadSHA, By: s.By, AuthorType: "User", CanWrite: true, Kind: "human"}, nil
}
func seedAutoMergeHold(t *testing.T, eng *flow.Engine, existingPlan bool) {
	t.Helper()
	ok := boardRequireResult(t)
	ctx := t.Context()
	if !existingPlan {
		ok(eng.SyncBacklog(ctx, "operator", "", "", []flow.BacklogItem{{Ref: "EX-1", Title: "Example", Owner: "pat", PredictedTier: new(1)}}))
		ok(eng.StartPlan(ctx, "pat", "", "", "I1"))
		ok(eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Example slice", Repo: "example/app"}}, "pat"))
	}
	ok(eng.ApprovePlan(ctx, "pat", "", "I1", new(1)))
	ok(eng.SetMergeSettings(ctx, "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1}), AutoMergeDelay: new("10m")}))
	ok(eng.Claim(ctx, "runner", "", "runner", "", "I1.1"))
	ok(eng.Submit(ctx, "runner", "", "R1", "example-branch"))
	ok(eng.PROpened(ctx, "github", "", "I1.1", "example/app", 1, "head"))
	ok(eng.ChecksCompleted(ctx, "github", "", "I1.1", "head", true))
	ok(eng.ReadyForReview(ctx, "github", "", "I1.1"))
	ok(eng.PRApprovedWith(ctx, "github", "", "I1.1", "head", "pat", "User", true))
	ok(eng.MergeReadiness(ctx, "github", "", "I1.1", "example/app", 1, "head", "", true, ""))
}

func TestBoardSessionAutoMergeVetoSecurity(t *testing.T) {
	for _, mode := range []string{"success", "unrelated", "no session", "no csrf", "wrong origin", "forged actor", "clear refused", "expiry refused"} {
		t.Run(mode, func(t *testing.T) {
			f := newBoardFixture(t, false)
			f.cfg.ApprovalVerifier = boardApprovalVerifier{}
			eng, err := flow.NewEngine(t.Context(), f.cfg, f.storage, f.now)
			if err != nil {
				t.Fatal(err)
			}
			f.eng = eng
			f.use(f.options, false)
			seedAutoMergeHold(t, f.eng, false)
			ok := boardRequireResult(t)
			ok(f.eng.AddOwner(t.Context(), "operator", "", "default", "pat"))
			ok(f.eng.CreateWorkstream(t.Context(), "operator", "", "other", flow.PartialLimits{}))
			ok(f.eng.AddOwner(t.Context(), "operator", "", "other", "other"))
			actor := "pat"
			if mode == "unrelated" {
				actor = "other"
			}
			signed := f.signIn(actor, actor+"-sub", time.Hour)
			request := f.marked("/v1/slices/I1.1/auto-merge/veto", signed)
			request.body = `{"reason":"Please revise"}`
			want := 200
			switch mode {
			case "unrelated":
				want = 403
			case "no session":
				request.cookies = nil
				want = 401
			case "no csrf":
				request.marked = false
				want = 401
			case "wrong origin":
				request.origin = "https://wrong.example.com"
				want = 403
			case "forged actor":
				request.headers = http.Header{api.HeaderActor: []string{"other"}}
				want = 403
			case "clear refused":
				request.path += "/clear"
				want = 403
			case "expiry refused":
				request.path = "/v1/github/auto-merge-hold-expire"
				want = 403
			}
			before := f.eng.LastSeq()
			response := f.request(request)
			response.check(t, want)
			if want != 200 && before != f.eng.LastSeq() {
				t.Fatal("refused veto changed state")
			}
			if want == 200 {
				f.eng.View(func(s *flow.State) {
					sl := s.Slices["I1.1"]
					if sl.AutoMergeVeto == nil || sl.AutoMergeVeto.By != "pat" || sl.AutoMergeHold != nil || sl.Status != flow.SliceQueued {
						t.Fatal(sl)
					}
				})
			}
		})
	}
}

func checkAutoMergeRoutesRejectRunTokens(t *testing.T) {
	eng, storage := boardEngine(t)
	ok := boardRequireResult(t)
	ok(eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "EX-1", Title: "Example", Owner: "pat"}}))
	claim, err := eng.ClaimPlan(t.Context(), "pat", "", "runner", "", "I1")
	ok(claim, err)
	if claim.RunToken == "" {
		t.Fatal("missing run token")
	}
	service := api.NewService()
	service.Ready(eng, storage)
	client := api.Client{BaseURL: "http://127.0.0.1", Actor: "pat", HTTP: api.LocalHTTP(service), Token: func(context.Context) (string, error) { return claim.RunToken, nil }}
	for _, path := range []string{"/v1/slices/I1.1/auto-merge/veto", "/v1/slices/I1.1/auto-merge/veto/clear", "/v1/github/auto-merge-hold-expire"} {
		if err := client.Post(t.Context(), path, "", nil, nil); flow.CodeOf(err) != flow.CodeForbidden || !strings.Contains(err.Error(), "run token") {
			t.Fatal(path, err)
		}
	}
}

func TestAutoMergeExpiryAPI(t *testing.T) {
	cfg := operatedConfig()
	cfg.ApprovalVerifier = boardApprovalVerifier{}
	_, storage := boardEngine(t)
	now := time.Now()
	eng, err := flow.NewEngine(t.Context(), cfg, storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	seedAutoMergeHold(t, eng, false)
	svc := api.NewService()
	svc.Ready(eng, storage)
	client := api.Client{BaseURL: "http://127.0.0.1", Actor: "github", HTTP: api.LocalHTTP(svc)}
	req := api.GitHubRequest{SliceID: "I1.1", Repo: "example/app", Number: 1, HeadSHA: "head", AutoMergeHoldGen: 1}
	var result flow.Result
	if err := client.Post(t.Context(), "/v1/github/auto-merge-hold-expire", "early", req, &result); err != nil || len(result.Events) != 0 {
		t.Fatal(result, err)
	}
	now = now.Add(10 * time.Minute)
	if err := client.Post(t.Context(), "/v1/github/auto-merge-hold-expire", "due", req, &result); err != nil {
		t.Fatal(err)
	}
	eng.View(func(s *flow.State) {
		sl := s.SliceView("I1.1")
		if sl.AutoMergeHold != nil || sl.AutoMergeManualHead != "head" || sl.MergeAsk == nil {
			t.Fatal(sl)
		}
	})
	if err := client.Post(t.Context(), "/v1/github/auto-merge-hold-expire", "due", req, &result); err != nil || !result.Duplicate {
		t.Fatal(result, err)
	}
}
