package api_test

import (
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

func TestRunCallbackPermissionHTTP(t *testing.T) {
	for _, dispatcher := range []bool{false, true} {
		t.Run(map[bool]string{false: "collaborator", true: "dispatcher"}[dispatcher], func(t *testing.T) {
			issuer := oidctest.New(t)
			cfg := flow.DefaultConfig()
			cfg.SignIn = true
			cfg.Operators = []string{"operator"}
			storage := store.NewMemory()
			eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			must := boardRequireResult(t)
			must(eng.CreateWorkstream(t.Context(), "owner", "", "team", flow.PartialLimits{}))
			must(eng.CreateWorkstream(t.Context(), "other-owner", "", "other", flow.PartialLimits{}))
			must(eng.AddCollaborator(t.Context(), "owner", "", "team", "sam"))
			must(eng.AddCollaborator(t.Context(), "other-owner", "", "other", "lee"))
			must(eng.SyncBacklog(t.Context(), "owner", "", "team", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}))
			claimCtx := t.Context()
			claimant := "sam"
			if dispatcher {
				claimant = "service"
				claimCtx = flow.WithDispatcher(flow.WithLocalLoop(claimCtx), flow.DispatcherRef{Workstream: "team", Name: "planner", Origin: "config"})
			}
			claim, err := eng.ClaimPlan(claimCtx, claimant, "claim", "planner", "team", "I1")
			if err != nil {
				t.Fatal(err)
			}
			run, _ := flow.PlanClaimFrom(claim)
			svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}}})
			svc.Ready(eng, storage)
			post := func(path, body, token string, want int) {
				t.Helper()
				before := eng.LastSeq()
				req := httptest.NewRequest("POST", path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				svc.ServeHTTP(rec, req)
				if rec.Code != want {
					t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
				}
				if want == 403 {
					if eng.LastSeq() != before {
						t.Fatal("refusal appended events")
					}
					var r flow.Result
					_ = json.Unmarshal(rec.Body.Bytes(), &r)
					if len(r.Events) != 0 {
						t.Fatal(r)
					}
				}
			}
			for _, actor := range []string{"visitor", "lee", "service"} {
				token := oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": actor + "-id", "preferred_username": actor})
				for _, endpoint := range []string{"heartbeat", "flag", "submit", "release", "release-report", "propose"} {
					post("/v1/runs/"+run.RunID+"/"+endpoint, `{}`, token, 403)
				}
			}
			post("/v1/runs/"+run.RunID+"/heartbeat", `{}`, claim.RunToken, 200)
			must(eng.RemoveCollaborator(t.Context(), "owner", "", "team", "sam"))
			if !dispatcher {
				for _, endpoint := range []string{"heartbeat", "flag", "submit", "release", "release-report", "propose"} {
					post("/v1/runs/"+run.RunID+"/"+endpoint, `{}`, claim.RunToken, 403)
				}
			} else {
				local := api.Client{BaseURL: "http://local", HTTP: api.LocalHTTP(svc), Actor: "service"}
				if err := local.Post(t.Context(), "/v1/runs/"+run.RunID+"/heartbeat", "", api.ReportRequest{}, nil); err != nil {
					t.Fatal(err)
				}
				if err := local.Post(t.Context(), "/v1/runs/"+run.RunID+"/release", "", struct{}{}, nil); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestCollaboratorBoardSessionPOSTAllowed(t *testing.T) {
	f := newBoardFixture(t, false)
	cookie := f.signIn("operator", "operator-id", time.Hour)
	before := f.eng.LastSeq()
	for _, action := range []string{"add", "remove"} {
		req := f.marked("/v1/workstreams/default/collaborators/"+action, cookie)
		req.body = `{"actor":"sam"}`
		f.request(req).check(t, http.StatusOK)
		if f.eng.LastSeq() <= before {
			t.Fatal("board collaborator POST did not append events")
		}
	}
}

func TestGitHubAndManagementPermissionHTTP(t *testing.T) {
	cfg := flow.DefaultConfig()
	cfg.SignIn = true
	cfg.Operators = []string{"operator"}
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	must := boardRequireResult(t)
	must(eng.CreateWorkstream(t.Context(), "owner", "", "team", flow.PartialLimits{}))
	must(eng.AddCollaborator(t.Context(), "owner", "", "team", "sam"))
	svc := api.NewService()
	svc.Ready(eng, storage)
	paths := []string{"/v1/repos/rename", "/v1/workstreams/team/sources/example/adopt", "/v1/tick", "/v1/backlog/sync", "/v1/backlog/intake", "/v1/workstreams/team/publishers/example/advance"}
	for _, setting := range []string{"limits", "inherit", "adopt-label", "run-as", "owner-on-claim", "plan-auto-start", "merge", "plan-gate", "release", "review", "repos", "groups", "owners/add", "owners/remove", "collaborators/add", "collaborators/remove", "members/add", "members/remove", "sources", "sources/example", "sources/example/remove", "dispatchers", "dispatchers/example", "dispatchers/example/remove", "dispatchers/example/pause", "dispatchers/example/resume", "archive", "unarchive"} {
		paths = append(paths, "/v1/workstreams/team/"+setting)
	}
	for _, event := range []string{"pr-opened", "checks", "ready-for-review", "review-approvals", "approval-withdrawn", "approved", "changes-requested", "review-rework", "review-commands-tracked", "rework-cleared", "rework-fixed", "dropped-pr-merged", "merged", "merge-ready", "merge-hold", "merge-hold-lifted", "branch-update", "checks-rerun", "pr-rework", "observe-prs", "review-replies", "review-hold", "review-hold-cleared", "hold-ask", "review-read", "auto-merge-hold-expire", "triage-ask", "triage-ask-cleared"} {
		paths = append(paths, "/v1/github/"+event)
	}
	for _, actor := range []string{"sam", "visitor"} {
		for _, path := range paths {
			t.Run(actor+path, func(t *testing.T) {
				body := `{}`
				switch path {
				case "/v1/backlog/sync":
					body = `{"workstream":"team"}`
				case "/v1/github/review-approvals":
					body = `{"review_decision":"REVIEW_REQUIRED"}`
				case "/v1/backlog/intake":
					body = `{"workstream":"team","items":[]}`
				}
				req := httptest.NewRequest("POST", path, strings.NewReader(body))
				req.Header.Set(api.HeaderActor, actor)
				before := eng.LastSeq()
				rec := httptest.NewRecorder()
				svc.ServeHTTP(rec, req)
				if rec.Code != 403 || eng.LastSeq() != before {
					t.Fatalf("%d %s; seq %d -> %d", rec.Code, rec.Body, before, eng.LastSeq())
				}
			})
		}
	}
}

func TestAutoMergeUnroledApproverPermissionHTTP(t *testing.T) {
	issuer := oidctest.New(t)
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	cfg.ApprovalVerifier = boardApprovalVerifier{}
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	must := boardRequireResult(t)
	must(eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "EX-1", Title: "Example", Owner: "pat"}}))
	must(eng.StartPlan(t.Context(), "pat", "", "", "I1"))
	must(eng.ProposePlan(t.Context(), "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "example/app", Approvers: []string{"visitor", "pat"}}}, "pat"))
	seedAutoMergeHold(t, eng, true)
	cfg.SignIn = true
	eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}}})
	svc.Ready(eng, storage)
	snapshot := func() string {
		var data []byte
		eng.View(func(st *flow.State) { data, err = json.Marshal(st) })
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, path := range []string{"/v1/slices/I1.1/auto-merge/veto", "/v1/slices/I1.1/auto-merge/veto/clear"} {
		if strings.HasSuffix(path, "/clear") {
			must(eng.VetoAutoMerge(t.Context(), "operator", "", "I1.1", "Revise"))
		}
		for _, actor := range []string{"visitor", "pat"} {
			token := oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": actor + "-id", "preferred_username": actor})
			before, state := eng.LastSeq(), snapshot()
			body := `{"reason":"Revise"}`
			if strings.HasSuffix(path, "/clear") {
				body = `{}`
			}
			req := httptest.NewRequest("POST", path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			svc.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "role") || eng.LastSeq() != before || snapshot() != state {
				t.Fatalf("%s %s: %d %s", actor, path, rec.Code, rec.Body)
			}
		}
	}
}

func TestClaimAndRunnerNotesPermissionHTTP(t *testing.T) {
	for _, event := range []string{"changes-requested", "review-rework"} {
		t.Run(event, func(t *testing.T) {
			cfg := flow.DefaultConfig()
			cfg.Operators = []string{"operator"}
			storage := store.NewMemory()
			eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			must := boardRequireResult(t)
			must(eng.CreateWorkstream(t.Context(), "owner", "", "team", flow.PartialLimits{}))
			must(eng.AddCollaborator(t.Context(), "owner", "", "team", "sam"))
			must(eng.SyncBacklog(t.Context(), "owner", "", "team", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}))
			must(eng.StartPlan(t.Context(), "planner", "", "team", "I1"))
			must(eng.ProposePlan(t.Context(), "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app", Approvers: []string{"rev"}}}, ""))
			must(eng.ApprovePlan(t.Context(), "owner", "", "I1", nil))
			cfg.SignIn = true
			eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			issuer := oidctest.New(t)
			svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}}})
			svc.Ready(eng, storage)
			post := func(actor, path, body string, want int) {
				t.Helper()
				req := httptest.NewRequest("POST", path, strings.NewReader(body))
				token := oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": actor + "-id", "preferred_username": actor})
				req.Header.Set("Authorization", "Bearer "+token)
				before := eng.LastSeq()
				rec := httptest.NewRecorder()
				svc.ServeHTTP(rec, req)
				if rec.Code != want || want == 403 && eng.LastSeq() != before {
					t.Fatalf("%s %s: %d %s; seq %d -> %d", actor, path, rec.Code, rec.Body, before, eng.LastSeq())
				}
			}
			claimBody := `{"runner_id":"runner","workstream":"team","slice_id":"I1.1","github_login":"Example-Runner"}`
			post("visitor", "/v1/claims", claimBody, 403)
			post("sam", "/v1/claims", strings.ReplaceAll(claimBody, "Example-Runner", "REV"), 400)
			post("sam", "/v1/claims", claimBody, 200)
			eng.View(func(st *flow.State) {
				if st.Runs["R1"].GitHubLogin != "example-runner" {
					t.Fatal("HTTP claim lost normalized identity")
				}
			})
			must(eng.Submit(t.Context(), "sam", "", "R1", "topic"))
			must(eng.PROpened(t.Context(), "operator", "", "I1.1", "acme/app", 1, "head"))
			must(eng.ChecksCompleted(t.Context(), "operator", "", "I1.1", "head", true))
			must(eng.ReadyForReview(t.Context(), "operator", "", "I1.1"))
			body := `{"slice_id":"I1.1","head_sha":"head","trigger":"comments","by":"rev","comments":[{"id":"review","kind":"thread","text":"Please clarify"}],"runner_notes":[{"id":"self","kind":"conversation","author":"example-runner","text":"Earlier explanation"}]}`
			for _, actor := range []string{"visitor", "sam"} {
				post(actor, "/v1/github/"+event, body, 403)
			}
			post("operator", "/v1/github/"+event, body, 200)
			post("sam", "/v1/claims", claimBody, 200)
			eng.View(func(st *flow.State) {
				history := st.Runs["R2"].History
				if len(history.RunnerNotes) != 1 || history.RunnerNotes[0].Text != "Earlier explanation" || len(history.ReviewComments) != 1 || history.ReviewComments[0].ID != "review" {
					t.Fatal(history)
				}
			})
		})
	}
}

func TestReviewReportingPermissionHTTP(t *testing.T) {
	for _, endpoint := range []string{"review-approvals", "approval-withdrawn"} {
		t.Run(endpoint, func(t *testing.T) {
			issuer := oidctest.New(t)
			cfg := operatedConfig()
			cfg.ApprovalVerifier = boardApprovalVerifier{}
			storage := store.NewMemory()
			eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			must := boardRequireResult(t)
			seedAutoMergeHold(t, eng, false)
			must(eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
			must(eng.CreateWorkstream(t.Context(), "other-owner", "", "other", flow.PartialLimits{}))
			must(eng.AddCollaborator(t.Context(), "other-owner", "", "other", "lee"))
			reqBody := api.GitHubRequest{SliceID: "I1.1", Repo: "example/app", Number: 1, HeadSHA: "head", ReviewDecision: new("REVIEW_REQUIRED"), Approvals: []string{"pat"}}
			eng.View(func(st *flow.State) { reqBody.SliceVersion = st.Slices[reqBody.SliceID].Version })
			if endpoint == "review-approvals" {
				must(eng.PRApprovalWithdrawn(t.Context(), "github", "", reqBody.SliceID, reqBody.Repo, reqBody.Number, reqBody.HeadSHA, reqBody.SliceVersion, reqBody.ReviewDecision))
			}
			must(eng.SyncBacklog(t.Context(), "operator", "", "other", []flow.BacklogItem{{Ref: "ACME-2", Title: "Example", Owner: "other-owner"}}))
			claim, err := eng.ClaimPlan(t.Context(), "lee", "", "planner", "other", "I2")
			if err != nil {
				t.Fatal(err)
			}
			cfg.SignIn = true
			eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			auth := api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}}}
			svc := api.NewService(auth)
			svc.Ready(eng, storage)
			body, err := json.Marshal(reqBody)
			if err != nil {
				t.Fatal(err)
			}
			token := func(actor string) string {
				return oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": actor + "-id", "preferred_username": actor})
			}
			post := func(bearer, key string, want int) {
				t.Helper()
				before := eng.LastSeq()
				var snapshot []byte
				eng.View(func(st *flow.State) { snapshot, _ = json.Marshal(st) })
				req := httptest.NewRequest("POST", "/v1/github/"+endpoint, strings.NewReader(string(body)))
				req.Header.Set("Authorization", "Bearer "+bearer)
				req.Header.Set(api.HeaderRequestID, key)
				rec := httptest.NewRecorder()
				svc.ServeHTTP(rec, req)
				if rec.Code != want {
					t.Fatalf("%d %s", rec.Code, rec.Body)
				}
				if want == http.StatusForbidden {
					var after []byte
					eng.View(func(st *flow.State) { after, _ = json.Marshal(st) })
					var result flow.Result
					if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
						t.Fatal(err)
					}
					if eng.LastSeq() != before || string(after) != string(snapshot) || len(result.Events) != 0 {
						t.Fatal("refused report changed state or returned events")
					}
					if bearer != claim.RunToken && !strings.Contains(rec.Body.String(), "operator") {
						t.Fatal("refusal omitted required role", rec.Body)
					}
				}
			}
			for _, actor := range []string{"visitor", "sam", "lee", "pat"} {
				post(token(actor), "report", http.StatusForbidden)
			}
			post(claim.RunToken, "report", http.StatusForbidden)
			post(token("operator"), "report", http.StatusOK)
			post(token("operator"), "report", http.StatusOK)
			cfg.Operators = nil
			eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			svc = api.NewService(auth)
			svc.Ready(eng, storage)
			post(token("operator"), "report", http.StatusForbidden)
		})
	}
}

func TestFailedReleaseChoicePermissionHTTP(t *testing.T) {
	for _, choice := range []string{"release-fix", flow.ReleaseChoiceFixForward, flow.ReleaseChoiceReleaseDone, flow.ReleaseChoiceDrop} {
		for _, allowed := range []string{"pat", "approver", "operator"} {
			t.Run(choice+"/"+allowed, func(t *testing.T) {
				issuer := oidctest.New(t)
				cfg := flow.DefaultConfig()
				cfg.Operators = []string{"operator"}
				storage := store.NewMemory()
				now := time.Now()
				clock := func() time.Time { return now }
				eng, err := flow.NewEngine(t.Context(), cfg, storage, clock)
				if err != nil {
					t.Fatal(err)
				}
				must := boardRequireResult(t)
				must(eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat", PredictedTier: new(2)}}))
				must(eng.StartPlan(t.Context(), "planner", "", "", "I1"))
				must(eng.ProposePlan(t.Context(), "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app", Approvers: []string{"rev"}}}, "approver"))
				must(eng.ApprovePlan(t.Context(), "pat", "", "I1", new(2)))
				must(eng.Claim(t.Context(), "runner", "", "runner", "", "I1.1"))
				must(eng.Submit(t.Context(), "runner", "", "R1", "example"))
				must(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 1, "head"))
				must(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "head", true))
				must(eng.ReadyForReview(t.Context(), "github", "", "I1.1"))
				must(eng.PRApproved(t.Context(), "github", "", "I1.1", "head", "rev"))
				must(eng.PRMerged(t.Context(), "github", "", "I1.1", "rev"))
				must(eng.ClaimRelease(t.Context(), "runner", "", flow.ReleaseClaimRequest{Runner: "release", Item: "I1"}))
				must(eng.ReportRelease(t.Context(), "runner", "", "R2", flow.ReleaseReport{Outcome: "failed", Reason: "Health check failed"}))
				flag := ""
				eng.View(func(st *flow.State) { flag = st.Items["I1"].ReleaseFailure })
				must(eng.AddCollaborator(t.Context(), "operator", "", "default", "pat"))
				must(eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
				must(eng.CreateWorkstream(t.Context(), "other-owner", "", "other", flow.PartialLimits{}))
				must(eng.AddCollaborator(t.Context(), "other-owner", "", "other", "lee"))
				must(eng.SyncBacklog(t.Context(), "operator", "", "other", []flow.BacklogItem{{Ref: "ACME-2", Title: "Other", Owner: "other-owner"}}))
				claim, err := eng.ClaimPlan(t.Context(), "lee", "", "planner", "other", "I2")
				if err != nil {
					t.Fatal(err)
				}
				cfg.SignIn = true
				eng, err = flow.NewEngine(t.Context(), cfg, storage, clock)
				if err != nil {
					t.Fatal(err)
				}
				svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}}})
				svc.Ready(eng, storage)
				path, body := "/v1/items/I1/release-fix", `{"reason":"Patch the failure"}`
				if choice != "release-fix" {
					path, body = "/v1/flags/"+flag+"/resolve", `{"choice":"`+choice+`","answer":"Patch the failure"}`
				}
				post := func(actor, key string, want int) {
					t.Helper()
					token := claim.RunToken
					if actor != "run-token" {
						token = oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": actor + "-id", "preferred_username": actor})
					}
					var snapshot, after []byte
					eng.View(func(st *flow.State) { snapshot, _ = json.Marshal(st) })
					before := eng.LastSeq()
					req := httptest.NewRequest("POST", path, strings.NewReader(body))
					req.Header.Set("Authorization", "Bearer "+token)
					req.Header.Set(api.HeaderRequestID, key)
					rec := httptest.NewRecorder()
					svc.ServeHTTP(rec, req)
					if rec.Code != want {
						t.Fatalf("%s: %d %s", actor, rec.Code, rec.Body)
					}
					if want == http.StatusForbidden {
						eng.View(func(st *flow.State) { after, _ = json.Marshal(st) })
						var result flow.Result
						if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
							t.Fatal(err)
						}
						if eng.LastSeq() != before || string(snapshot) != string(after) || len(result.Events) != 0 {
							t.Fatal("refusal changed state or expired a lease")
						}
						if actor != "run-token" && !strings.Contains(rec.Body.String(), "role") {
							t.Fatal("refusal omitted required role", rec.Body)
						}
					}
				}
				if allowed == "pat" {
					post("run-token", "choose", http.StatusForbidden)
					must(eng.RemoveCollaborator(t.Context(), "operator", "", "default", "pat"))
					now = now.Add(2 * cfg.Lease)
					for _, actor := range []string{"visitor", "sam", "lee", "pat"} {
						post(actor, "choose", http.StatusForbidden)
					}
					must(eng.AddCollaborator(t.Context(), "operator", "", "default", "pat"))
				}
				post(allowed, "choose", http.StatusOK)
				post(allowed, "choose", http.StatusOK)
				if allowed == "pat" {
					must(eng.RemoveCollaborator(t.Context(), "operator", "", "default", "pat"))
					post(allowed, "choose", http.StatusForbidden)
				}
			})
		}
	}
}
