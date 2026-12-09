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

func TestCollaboratorBoardSessionPOSTRefused(t *testing.T) {
	f := newBoardFixture(t, false)
	cookie := f.signIn("operator", "operator-id", time.Hour)
	before := f.eng.LastSeq()
	for _, action := range []string{"add", "remove"} {
		req := f.marked("/v1/workstreams/default/collaborators/"+action, cookie)
		req.body = `{"actor":"sam"}`
		f.request(req).check(t, http.StatusForbidden)
		if f.eng.LastSeq() != before {
			t.Fatal("board collaborator POST appended events")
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
	for _, setting := range []string{"limits", "inherit", "adopt-label", "run-as", "owner-on-claim", "merge", "plan-gate", "release", "review", "repos", "groups", "owners/add", "owners/remove", "collaborators/add", "collaborators/remove", "members/add", "members/remove", "sources", "sources/example", "sources/example/remove", "dispatchers", "dispatchers/example", "dispatchers/example/remove", "dispatchers/example/pause", "dispatchers/example/resume", "archive", "unarchive"} {
		paths = append(paths, "/v1/workstreams/team/"+setting)
	}
	for _, event := range []string{"pr-opened", "checks", "ready-for-review", "approved", "changes-requested", "review-rework", "review-commands-tracked", "rework-cleared", "rework-fixed", "dropped-pr-merged", "merged", "merge-ready", "merge-hold", "merge-hold-lifted", "branch-update", "checks-rerun", "pr-rework", "observe-prs", "review-replies", "review-hold", "review-hold-cleared", "hold-ask", "review-read", "auto-merge-hold-expire"} {
		paths = append(paths, "/v1/github/"+event)
	}
	for _, actor := range []string{"sam", "visitor"} {
		for _, path := range paths {
			t.Run(actor+path, func(t *testing.T) {
				body := `{}`
				switch path {
				case "/v1/backlog/sync":
					body = `{"workstream":"team"}`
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
