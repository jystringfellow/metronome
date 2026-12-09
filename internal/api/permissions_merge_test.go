package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

type permissionApprovalVerifier struct{ calls int }

func (v *permissionApprovalVerifier) VerifyApproval(c context.Context, s flow.ApprovalScope) (flow.ApprovalEvidence, error) {
	v.calls++
	return (boardApprovalVerifier{}).VerifyApproval(c, s)
}

func TestAutoMergeAttemptPermissionHTTP(t *testing.T) {
	issuer := oidctest.New(t)
	for _, phase := range []string{"start", "succeeded", "failed", "unknown", "recovery"} {
		for _, actor := range []string{"visitor", "sam", "lee", "owner", "operator", "service", "token"} {
			t.Run(phase+"/"+actor, func(t *testing.T) {
				cfg := flow.DefaultConfig()
				cfg.Lease = time.Hour
				cfg.Operators = []string{"operator"}
				verifier := &permissionApprovalVerifier{}
				cfg.ApprovalVerifier = verifier
				storage := store.NewMemory()
				now := time.Now()
				eng, err := flow.NewEngine(t.Context(), cfg, storage, func() time.Time { return now })
				if err != nil {
					t.Fatal(err)
				}
				must := boardRequireResult(t)
				seedAutoMergeHold(t, eng, false)
				must(eng.AddOwner(t.Context(), "operator", "", "default", "owner"))
				must(eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
				must(eng.CreateWorkstream(t.Context(), "operator", "", "other", flow.PartialLimits{}))
				must(eng.AddCollaborator(t.Context(), "operator", "", "other", "lee"))
				must(eng.SyncBacklog(t.Context(), "operator", "", "other", []flow.BacklogItem{{Ref: "EX-2", Title: "Other", Owner: "operator"}}))
				claim, err := eng.ClaimPlan(t.Context(), "operator", "", "planner", "other", "I2")
				must(claim, err)
				now = now.Add(10 * time.Minute)
				var start flow.AutoMergeStart
				eng.View(func(st *flow.State) {
					sl := st.SliceView("I1.1")
					start = flow.AutoMergeStart{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, HoldID: sl.AutoMergeHoldAsk.ID, Generation: sl.AutoMergeHold.Generation, AttemptID: "attempt", Method: "merge"}
				})
				if phase != "start" {
					must(eng.StartAutoMerge(t.Context(), "github", "seed-start", start))
				}
				cfg.SignIn = true
				eng, err = flow.NewEngine(t.Context(), cfg, storage, func() time.Time { return now })
				if err != nil {
					t.Fatal(err)
				}
				now = now.Add(flow.AutoMergeRecoveryDelay)
				svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}}})
				svc.Ready(eng, storage)
				path := "/v1/github/auto-merge-start"
				var payload any = start
				if phase != "start" {
					outcome := phase
					if phase == "recovery" {
						outcome = "unknown"
					}
					path = "/v1/github/auto-merge-result"
					payload = flow.AutoMergeResult{AutoMergeStart: start, Outcome: outcome, Recover: phase == "recovery"}
				}
				body, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				token := claim.RunToken
				if actor != "token" {
					token = oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": actor + "-id", "preferred_username": actor})
				}
				post := func() (flow.Result, int) {
					t.Helper()
					if actor == "service" {
						var result flow.Result
						client := api.Client{BaseURL: "http://local", HTTP: api.LocalHTTP(svc), Actor: actor}
						err := client.Post(t.Context(), path, "permission", payload, &result)
						if err != nil {
							t.Fatal(err)
						}
						return result, 200
					}
					req := httptest.NewRequest("POST", path, strings.NewReader(string(body)))
					req.Header.Set("Authorization", "Bearer "+token)
					req.Header.Set(api.HeaderRequestID, "permission")
					rec := httptest.NewRecorder()
					svc.ServeHTTP(rec, req)
					var result flow.Result
					if rec.Code == 200 {
						if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
							t.Fatal(err)
						}
					}
					if rec.Code == 403 && !strings.Contains(rec.Body.String(), "operator") && !strings.Contains(rec.Body.String(), "role") && !strings.Contains(rec.Body.String(), "run token") {
						t.Fatal(rec.Body)
					}
					return result, rec.Code
				}
				before, reads := eng.LastSeq(), verifier.calls
				var state []byte
				eng.View(func(st *flow.State) { state, _ = json.Marshal(st) })
				result, code := post()
				if actor != "operator" && actor != "service" {
					var after []byte
					eng.View(func(st *flow.State) { after, _ = json.Marshal(st) })
					if code != http.StatusForbidden || len(result.Events) != 0 || eng.LastSeq() != before || string(state) != string(after) || verifier.calls != reads {
						t.Fatalf("denial: code %d events %v reads %d -> %d", code, result.Events, reads, verifier.calls)
					}
					return
				}
				if code != 200 || len(result.Events) == 0 {
					t.Fatal(code, result)
				}
				result, code = post()
				if code != 200 || !result.Duplicate {
					t.Fatal("retry", code, result)
				}
				if actor == "operator" {
					cfg.Operators = nil
					eng, err = flow.NewEngine(t.Context(), cfg, storage, func() time.Time { return now })
					if err != nil {
						t.Fatal(err)
					}
					svc.Ready(eng, storage)
					before, reads = eng.LastSeq(), verifier.calls
					_, code = post()
					if code != 403 || eng.LastSeq() != before || verifier.calls != reads {
						t.Fatal("revoked replay", code)
					}
				}
			})
		}
	}
}

type permissionReviewReader struct{ calls int }

func (r *permissionReviewReader) LiveReviewEntries(context.Context, flow.ReviewScope) ([]flow.ReviewComment, error) {
	r.calls++
	return []flow.ReviewComment{{ID: "live", Kind: "thread", URL: "https://example.com/review"}}, nil
}

func TestSubmitHeadPermissionBeforeLiveReadHTTP(t *testing.T) {
	issuer := oidctest.New(t)
	for _, replies := range []bool{false, true} {
		for _, caller := range []string{"visitor", "lee", "revoked token", "sam", "token", "dispatcher-local"} {
			t.Run(caller+"/replies="+map[bool]string{false: "no", true: "yes"}[replies], func(t *testing.T) {
				cfg := flow.DefaultConfig()
				cfg.Operators = []string{"operator"}
				cfg.ApprovalVerifier = boardApprovalVerifier{}
				storage := store.NewMemory()
				eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
				if err != nil {
					t.Fatal(err)
				}
				must := boardRequireResult(t)
				seedAutoMergeHold(t, eng, false)
				must(eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
				must(eng.CreateWorkstream(t.Context(), "operator", "", "other", flow.PartialLimits{}))
				must(eng.AddCollaborator(t.Context(), "operator", "", "other", "lee"))
				var version int
				eng.View(func(st *flow.State) { version = st.Slices["I1.1"].Version })
				must(eng.PRApprovalWithdrawn(t.Context(), "github", "", "I1.1", "example/app", 1, "head", version, new("REVIEW_REQUIRED")))
				must(eng.ReviewReworkWith(t.Context(), "github", "", "I1.1", "head", "comments", "rev", []flow.ReviewComment{{ID: "stored", Kind: "conversation", Text: "Please revise"}}, flow.ReviewOverflow{Omitted: 1}))
				c, actor := t.Context(), "sam"
				if caller == "dispatcher-local" {
					c = flow.WithDispatcher(flow.WithLocalLoop(c), flow.DispatcherRef{Workstream: "default", Name: "executor", Origin: "config"})
					actor = "service"
				}
				claim, err := eng.Claim(c, actor, "claim", "runner", "", "I1.1")
				must(claim, err)
				run, _ := flow.ClaimFrom(claim)
				eng.View(func(st *flow.State) {
					scope, ok := st.Runs[run.RunID].History.ReviewScope()
					if !ok || !scope.Live {
						t.Fatal("fixture requires live review scope")
					}
				})
				if caller == "revoked token" {
					must(eng.RemoveCollaborator(t.Context(), "operator", "", "default", "sam"))
				}
				cfg.SignIn = true
				eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
				if err != nil {
					t.Fatal(err)
				}
				svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}}})
				reader := &permissionReviewReader{}
				svc.Reviews(reader)
				svc.Ready(eng, storage)
				head := strings.Repeat("ab", 20)
				payload := api.SubmitRequest{Branch: "example-branch", Head: head}
				if replies {
					payload.Replies = []flow.ReviewReply{{Comment: "live", Addressed: true}}
				}
				path := "/v1/runs/" + run.RunID + "/submit"
				before := eng.LastSeq()
				if caller == "dispatcher-local" {
					client := api.Client{BaseURL: "http://local", HTTP: api.LocalHTTP(svc), Actor: actor}
					if err := client.Post(t.Context(), path, "submit", payload, nil); err != nil {
						t.Fatal(err)
					}
				} else {
					token := claim.RunToken
					if caller != "token" && caller != "revoked token" {
						token = oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": caller + "-id", "preferred_username": caller})
					}
					body, err := json.Marshal(payload)
					if err != nil {
						t.Fatal(err)
					}
					req := httptest.NewRequest("POST", path, strings.NewReader(string(body)))
					req.Header.Set("Authorization", "Bearer "+token)
					rec := httptest.NewRecorder()
					svc.ServeHTTP(rec, req)
					if caller == "visitor" || caller == "lee" || caller == "revoked token" {
						if rec.Code != 403 || eng.LastSeq() != before || reader.calls != 0 {
							t.Fatal(rec.Code, rec.Body, reader.calls)
						}
						return
					}
					if rec.Code != 200 {
						t.Fatal(rec.Code, rec.Body)
					}
				}
				eng.View(func(st *flow.State) {
					if st.Slices["I1.1"].SubmittedHead != head {
						t.Fatal("head not recorded")
					}
				})
				if replies && reader.calls != 1 || !replies && reader.calls != 0 {
					t.Fatal("live reads", reader.calls)
				}
			})
		}
	}
}

func TestTriageReportingPermissionHTTP(t *testing.T) {
	issuer := oidctest.New(t)
	for _, endpoint := range []string{"triage-ask", "triage-ask-cleared"} {
		for _, actor := range []string{"visitor", "sam", "lee", "owner", "operator", "service", "token"} {
			t.Run(endpoint+"/"+actor, func(t *testing.T) {
				cfg := flow.DefaultConfig()
				cfg.Operators = []string{"operator"}
				cfg.WorkstreamDefaults.Review.QuietSeconds = new(0)
				cfg.ApprovalVerifier = boardApprovalVerifier{}
				storage := store.NewMemory()
				now := time.Now()
				eng, err := flow.NewEngine(t.Context(), cfg, storage, func() time.Time { return now })
				if err != nil {
					t.Fatal(err)
				}
				must := boardRequireResult(t)
				seedAutoMergeHold(t, eng, false)
				must(eng.AddOwner(t.Context(), "operator", "", "default", "owner"))
				must(eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
				must(eng.CreateWorkstream(t.Context(), "operator", "", "other", flow.PartialLimits{}))
				must(eng.AddCollaborator(t.Context(), "operator", "", "other", "lee"))
				must(eng.SyncBacklog(t.Context(), "operator", "", "other", []flow.BacklogItem{{Ref: "EX-2", Title: "Other", Owner: "operator"}}))
				claim, err := eng.ClaimPlan(t.Context(), "operator", "", "planner", "other", "I2")
				must(claim, err)
				var payload flow.TriageAskRequest
				eng.View(func(st *flow.State) {
					sl := st.SliceView("I1.1")
					payload = flow.TriageAskRequest{SliceID: sl.ID, TriageAsk: flow.TriageAsk{Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, CommentIDs: []string{"C1"}, LatestCommentID: "C1"}}
				})
				if endpoint == "triage-ask-cleared" {
					must(eng.TriageAskNeeded(t.Context(), "github", "seed", payload))
					eng.View(func(st *flow.State) { payload.TriageAsk = *st.Slices["I1.1"].TriageAsk })
				}
				cfg.SignIn = true
				eng, err = flow.NewEngine(t.Context(), cfg, storage, func() time.Time { return now })
				if err != nil {
					t.Fatal(err)
				}
				if actor != "token" {
					now = now.Add(2 * cfg.Lease)
				}
				svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}}})
				svc.Ready(eng, storage)
				token := claim.RunToken
				if actor != "token" {
					token = oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": actor + "-id", "preferred_username": actor})
				}
				post := func() (flow.Result, int) {
					t.Helper()
					path := "/v1/github/" + endpoint
					if actor == "service" {
						client := api.Client{BaseURL: "http://local", HTTP: api.LocalHTTP(svc), Actor: actor}
						var result flow.Result
						if err := client.Post(t.Context(), path, "permission", payload, &result); err != nil {
							t.Fatal(err)
						}
						return result, 200
					}
					body, err := json.Marshal(payload)
					if err != nil {
						t.Fatal(err)
					}
					req := httptest.NewRequest("POST", path, strings.NewReader(string(body)))
					req.Header.Set("Authorization", "Bearer "+token)
					req.Header.Set(api.HeaderRequestID, "permission")
					rec := httptest.NewRecorder()
					svc.ServeHTTP(rec, req)
					var result flow.Result
					if rec.Code == 200 {
						if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
							t.Fatal(err)
						}
					}
					if rec.Code == 403 && !strings.Contains(rec.Body.String(), "operator") && !strings.Contains(rec.Body.String(), "run token") {
						t.Fatal(rec.Body)
					}
					return result, rec.Code
				}
				before := eng.LastSeq()
				result, code := post()
				if actor != "operator" && actor != "service" {
					if code != 403 || eng.LastSeq() != before || len(result.Events) != 0 {
						t.Fatal(code, result)
					}
					return
				}
				if code != 200 || len(result.Events) == 0 {
					t.Fatal(code, result)
				}
				result, code = post()
				if code != 200 || !result.Duplicate {
					t.Fatal("retry", code, result)
				}
				if actor == "operator" {
					cfg.Operators = nil
					eng, err = flow.NewEngine(t.Context(), cfg, storage, func() time.Time { return now })
					if err != nil {
						t.Fatal(err)
					}
					svc.Ready(eng, storage)
					before = eng.LastSeq()
					result, code = post()
					if code != 403 || eng.LastSeq() != before || len(result.Events) != 0 {
						t.Fatal("revoked retry", code, result)
					}
				}
			})
		}
	}
}
