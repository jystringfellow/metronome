package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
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
	for _, path := range []string{"/v1/github/auto-merge-start", "/v1/github/auto-merge-result", "/v1/slices/I1.1/auto-merge/veto", "/v1/slices/I1.1/auto-merge/veto/clear", "/v1/github/auto-merge-hold-expire"} {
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
	for _, field := range []string{"repo", "number", "head", "generation"} {
		stale := req
		switch field {
		case "repo":
			stale.Repo = "example/other"
		case "number":
			stale.Number++
		case "head":
			stale.HeadSHA = "old-head"
		case "generation":
			stale.AutoMergeHoldGen++
		}
		before := eng.LastSeq()
		if err := client.Post(t.Context(), "/v1/github/auto-merge-hold-expire", "stale-"+field, stale, &result); err != nil || len(result.Events) != 0 || eng.LastSeq() != before {
			t.Fatal("stale expiry changed state", field, result, err)
		}
	}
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

func TestAutoMergeVetoAndClearAPIAuthority(t *testing.T) {
	for _, role := range []struct{ name, actor string }{
		{"item owner", "pat"},
		{"item approver", "plan-approver"},
		{"slice approver", "review-approver"},
		{"workstream owner", "stream-owner"},
		{"operator", "operator"},
		{"unrelated", "outsider"},
	} {
		t.Run(role.name, func(t *testing.T) {
			cfg := operatedConfig()
			cfg.ApprovalVerifier = boardApprovalVerifier{}
			_, storage := boardEngine(t)
			now := time.Now()
			eng, err := flow.NewEngine(t.Context(), cfg, storage, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			ok, ctx := boardRequireResult(t), t.Context()
			ok(eng.AddOwner(ctx, "operator", "", "default", "stream-owner"))
			ok(eng.SyncBacklog(ctx, "operator", "", "", []flow.BacklogItem{{Ref: "EX-1", Title: "Example", Owner: "pat", PredictedTier: new(1)}}))
			ok(eng.StartPlan(ctx, "pat", "", "", "I1"))
			ok(eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "example/app", Approvers: []string{"review-approver"}}}, "plan-approver"))
			ok(eng.ApprovePlan(ctx, "plan-approver", "", "I1", new(1)))
			ok(eng.SetMergeSettings(ctx, "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1})}))
			ok(eng.Claim(ctx, "runner", "", "runner", "", "I1.1"))
			ok(eng.Submit(ctx, "runner", "", "R1", "example-branch"))
			ok(eng.PROpened(ctx, "github", "", "I1.1", "example/app", 1, "head"))
			ok(eng.ChecksCompleted(ctx, "github", "", "I1.1", "head", true))
			ok(eng.ReadyForReview(ctx, "github", "", "I1.1"))
			ok(eng.PRApprovedWith(ctx, "github", "", "I1.1", "head", "review-approver", "User", true))
			ok(eng.MergeReadiness(ctx, "github", "", "I1.1", "example/app", 1, "head", "", true, ""))
			eng.View(func(s *flow.State) {
				if sl := s.SliceView("I1.1"); sl.AutoMergeHold == nil || sl.AutoMergeHoldAsk == nil {
					t.Fatal("fixture did not establish an auto-merge hold", sl)
				}
			})
			server := httptest.NewServer(api.Handler(eng))
			t.Cleanup(server.Close)
			state := func() []byte {
				t.Helper()
				var data []byte
				eng.View(func(s *flow.State) {
					data, err = json.Marshal(s)
				})
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			post := func(actor, path, key, body string, want int) flow.Result {
				t.Helper()
				before, seq := state(), eng.LastSeq()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set(api.HeaderActor, actor)
				req.Header.Set(api.HeaderRequestID, key)
				resp, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != want {
					t.Fatalf("%s by %s: got %d, want %d: %s (%v)", path, actor, resp.StatusCode, want, data, err)
				}
				var result flow.Result
				if want == http.StatusOK {
					if err := json.Unmarshal(data, &result); err != nil {
						t.Fatal(err)
					}
				}
				if want != http.StatusOK || result.Duplicate {
					if eng.LastSeq() != seq || !bytes.Equal(before, state()) {
						t.Fatal("refusal or duplicate changed state/events", path)
					}
				}
				return result
			}
			const path = "/v1/slices/I1.1/auto-merge/veto"
			const body = `{"reason":"Please revise"}`
			actor := role.actor
			if role.name == "unrelated" {
				post(actor, path, "refused-veto", body, http.StatusForbidden)
				post("pat", path, "owner-veto", body, http.StatusOK)
				post(actor, path+"/clear", "refused-clear", `{}`, http.StatusForbidden)
				return
			}
			post(actor, path, "blank-reason", `{"reason":""}`, http.StatusBadRequest)
			post(actor, path, "whitespace-reason", `{"reason":" \t\n "}`, http.StatusBadRequest)
			veto := post(actor, path, "veto-1", body, http.StatusOK)
			eng.View(func(s *flow.State) {
				sl := s.SliceView("I1.1")
				if sl.AutoMergeVeto == nil || sl.AutoMergeVeto.By != actor || sl.AutoMergeVeto.Reason != "Please revise" || sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.PR.ApprovedSHA != "" || sl.Status != flow.SliceQueued || sl.ReworkReason != flow.ResumeAutoMergeVeto {
					t.Fatal("veto did not withdraw approval and queue rework", sl)
				}
			})
			if retry := post(actor, path, "veto-1", body, http.StatusOK); !retry.Duplicate || !reflect.DeepEqual(veto.Events, retry.Events) {
				t.Fatal("veto retry did not return original events", veto, retry)
			}
			post(actor, path, "veto-1", `{"reason":"A different reason"}`, http.StatusConflict)
			clear := post(actor, path+"/clear", "clear-1", `{}`, http.StatusOK)
			if len(clear.Events) != 1 || clear.Events[0].Type != flow.EvAutoMergeVetoCleared {
				t.Fatal("clear did not record its lifecycle event", clear)
			}
			eng.View(func(s *flow.State) {
				sl := s.SliceView("I1.1")
				if sl.AutoMergeVeto != nil || sl.PR.ApprovedSHA != "" || sl.PR.ApprovedKind != "" || sl.Status != flow.SliceQueued || sl.AutoMergeHold != nil || sl.MergeAsk != nil {
					t.Fatal("clear restored approval or readiness", sl)
				}
			})
			if retry := post(actor, path+"/clear", "clear-1", `{}`, http.StatusOK); !retry.Duplicate || !reflect.DeepEqual(clear.Events, retry.Events) {
				t.Fatal("clear retry did not return original events", clear, retry)
			}
		})
	}
}

type autoMergeVerifierFunc func(context.Context, flow.ApprovalScope) (flow.ApprovalEvidence, error)

func (f autoMergeVerifierFunc) VerifyApproval(ctx context.Context, scope flow.ApprovalScope) (flow.ApprovalEvidence, error) {
	return f(ctx, scope)
}

func TestAutoMergeApprovalOutageAPI(t *testing.T) {
	for _, command := range []string{"merge-ready", "approved", "approved without caller evidence"} {
		t.Run(command, func(t *testing.T) {
			unavailable := false
			cfg := operatedConfig()
			cfg.ApprovalVerifier = autoMergeVerifierFunc(func(ctx context.Context, scope flow.ApprovalScope) (flow.ApprovalEvidence, error) {
				if unavailable {
					return flow.ApprovalEvidence{}, errors.New("GitHub unavailable")
				}
				return (boardApprovalVerifier{}).VerifyApproval(ctx, scope)
			})
			eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			seedAutoMergeHold(t, eng, false)
			ok := boardRequireResult(t)
			ok(eng.MergeReadiness(t.Context(), "github", "", "I1.1", "example/app", 1, "head", "", false, "retry"))
			head := "head"
			if command != "merge-ready" {
				ok(eng.VetoAutoMerge(t.Context(), "pat", "", "I1.1", "Please revise"))
				head = "new-head"
				ok(eng.ReworkFixed(t.Context(), "github", "", "I1.1", "example/app", 1, head, "runner"))
			}
			if command == "approved without caller evidence" {
				ok(eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{}), Approvers: new([]string{"pat"})}))
			}
			unavailable = true
			server := httptest.NewServer(api.Handler(eng))
			defer server.Close()
			client := api.Client{BaseURL: server.URL, Actor: "github"}
			req := api.GitHubRequest{SliceID: "I1.1", Repo: "example/app", Number: 1, HeadSHA: head, Success: true, By: "pat", AuthorType: "User", AuthorCanWrite: true}
			path := "/v1/github/" + command
			if command == "approved without caller evidence" {
				path, req.AuthorCanWrite = "/v1/github/approved", false
			}
			before := eng.LastSeq()
			err = client.Post(t.Context(), path, "retry", req, nil)
			if flow.CodeOf(err) != "internal" || eng.LastSeq() != before || eng.Seen("retry") {
				t.Fatal("outage must retry without events", err)
			}
			unavailable = false
			req.AuthorCanWrite = true
			if err = client.Post(t.Context(), path, "retry", req, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAutoMergeAttemptAPI(t *testing.T) {
	cfg := operatedConfig()
	cfg.ApprovalVerifier = boardApprovalVerifier{}
	storage := store.NewMemory()
	now := time.Now()
	eng, err := flow.NewEngine(t.Context(), cfg, storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	seedAutoMergeHold(t, eng, false)
	svc := api.NewService()
	svc.Ready(eng, storage)
	client := api.Client{BaseURL: "http://127.0.0.1", Actor: "github", HTTP: api.LocalHTTP(svc)}
	var sl flow.Slice
	eng.View(func(s *flow.State) { sl = s.SliceView("I1.1") })
	hold := sl.AutoMergeHold
	req := flow.AutoMergeStart{SliceID: sl.ID, Repo: hold.Repo, Number: hold.Number, HoldID: sl.AutoMergeHoldAsk.ID, Generation: hold.Generation, HeadSHA: hold.HeadSHA, AttemptID: "nonce", Method: "merge"}
	var out flow.Result
	refused := func(t *testing.T, requestID string, request flow.AutoMergeStart) {
		t.Helper()
		before := eng.LastSeq()
		var response flow.Result
		err := client.Post(t.Context(), "/v1/github/auto-merge-start", requestID, request, &response)
		var status *api.StatusError
		if !errors.As(err, &status) || status.Code != http.StatusConflict || eng.LastSeq() != before || eng.Seen(requestID) {
			t.Fatal("invalid start must return 409 without recording events", response, err)
		}
	}
	refused(t, "early", req)
	now = hold.ExpiresAt
	for _, field := range []string{"hold", "head", "generation", "repo", "number", "nonce", "method"} {
		t.Run(field, func(t *testing.T) {
			stale := req
			switch field {
			case "hold":
				stale.HoldID = "wrong"
			case "head":
				stale.HeadSHA = "wrong"
			case "generation":
				stale.Generation++
			case "repo":
				stale.Repo = "example/other"
			case "number":
				stale.Number++
			case "nonce":
				stale.AttemptID = ""
			case "method":
				stale.Method = "invalid"
			}
			refused(t, "stale-"+field, stale)
		})
	}
	if err = client.Post(t.Context(), "/v1/github/auto-merge-start", "start", req, &out); err != nil || len(out.Events) != 1 || out.Events[0].Type != flow.EvAutoMergeAttempted {
		t.Fatal(out, err)
	}
	eng.View(func(s *flow.State) { sl = s.SliceView(sl.ID) })
	if sl.AutoMergeHold.AttemptID != req.AttemptID || sl.AutoMergeManualHead != req.HeadSHA {
		t.Fatal(sl)
	}
	if err = client.Post(t.Context(), "/v1/github/auto-merge-start", "start", req, &out); err != nil || !out.Duplicate {
		t.Fatal(out, err)
	}
	result := flow.AutoMergeResult{AutoMergeStart: req, Outcome: "succeeded", MergeDetails: flow.MergeDetails{MergeCommit: strings.Repeat("a", 40)}}
	if err = client.Post(t.Context(), "/v1/github/auto-merge-result", "result", result, &out); err != nil {
		t.Fatal(err)
	}
	eng.View(func(s *flow.State) { sl = s.SliceView(sl.ID) })
	if sl.Status != flow.SliceMerged || sl.AutoMergeHold != nil || sl.LastAutoMergeAttempt.Outcome != "succeeded" {
		t.Fatal(sl)
	}
}
