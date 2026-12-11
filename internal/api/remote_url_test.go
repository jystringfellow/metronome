package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestBoardRemoteURL(t *testing.T) {
	for _, origin := range []string{"config", "stored"} {
		t.Run(origin, func(t *testing.T) {
			ctx := t.Context()
			storage := store.NewMemory()
			cfg := operatedConfig()
			cfg.WorkstreamDefaults.Release = flow.PartialReleaseSettings{ClaimTiers: new("all")}
			cfg.SafeIdentity = func(v string) bool { return !strings.Contains(v, "captured-secret") && !flow.HoldsRunToken(v) }
			file := instance.DefaultDispatcher()
			file.Name, file.Runner, file.Command, file.LinkTemplate = "build", "runner", []string{"true"}, "https://example.com/tasks/{task}?fixed=yes"
			registryCfg := instance.Config{Commands: []instance.RegisteredCommand{{Name: "worker", Kind: "dispatch", Command: []string{"true"}}}}
			if origin == "config" {
				registryCfg.Workstreams = []instance.Workstream{{Name: "default", Dispatch: []instance.Dispatcher{file}}}
			}
			registry, err := registryCfg.LoopPolicy(nil)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Loops = registry
			eng, err := flow.NewEngine(ctx, cfg, storage, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			must := func(r flow.Result, e error) flow.Result {
				t.Helper()
				if e != nil {
					t.Fatal(e)
				}
				return r
			}
			must(eng.SeedOwners(ctx, "pat", map[string][]string{"default": {"pat"}}))
			ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: origin}
			if origin == "stored" {
				spec := flow.DefaultDispatcherSpec()
				spec.Name, spec.Command, spec.Runner, spec.LinkTemplate = "build", "worker", "runner", file.LinkTemplate
				ref.Revision = must(eng.AddDispatcher(ctx, "pat", "", "default", spec)).Events[0].Seq
			}
			svc := api.NewService(api.AuthOptions{})
			svc.Ready(eng, storage)
			client := api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(svc)}
			for _, step := range []struct {
				path string
				body any
			}{
				{"/v1/backlog/sync", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}}, {Ref: "ACME-2", Title: "Plan", Owner: "pat"}}}},
				{"/v1/plan/start", api.PlanStartRequest{ItemID: "I1"}},
				{"/v1/items/I1/plan/approve", api.ApproveRequest{}},
			} {
				if err := client.Post(ctx, step.path, "", step.body, nil); err != nil {
					t.Fatal(err)
				}
			}
			hosted := flow.WithDispatcher(ctx, ref)
			execute, _ := flow.ClaimFrom(must(eng.Claim(hosted, "pat", "", "runner", "default", "I1.1")))
			plan, _ := flow.PlanClaimFrom(must(eng.ClaimPlan(hosted, "pat", "", "runner", "default", "I2")))
			task := "a/b?c#d%e&f=g+h"
			var noTasks json.RawMessage
			if err := client.Get(ctx, "/v1/board", &noTasks); err != nil || strings.Contains(string(noTasks), `"remote_url"`) {
				t.Fatalf("unrecorded run exposed link: %s %v", noTasks, err)
			}
			for _, id := range []string{execute.RunID, plan.RunID} {
				must(eng.RecordRemoteTask(hosted, "pat", "", id, task, []string{"private-status-command"}))
			}
			read := func(etag string) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest("GET", "/v1/board", nil)
				req.Header.Set("If-None-Match", etag)
				res := httptest.NewRecorder()
				svc.ServeHTTP(res, req)
				return res
			}
			check := func(res *httptest.ResponseRecorder, query bool, omit bool) {
				t.Helper()
				var b api.Board
				if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &b) != nil || len(b.Runs) != 1 || len(b.PlanRuns) != 1 {
					t.Fatalf("board: %d %s", res.Code, res.Body)
				}
				for _, r := range []flow.Run{b.Runs[0], b.PlanRuns[0]} {
					if omit {
						if r.RemoteURL != "" {
							t.Fatal("link not cleared")
						}
						continue
					}
					u, err := url.Parse(r.RemoteURL)
					if r.RemoteURL == "" || err != nil || u.Host != "example.com" || u.Query().Get("fixed") != "yes" {
						t.Fatalf("link: %q %v", r.RemoteURL, err)
					}
					if query {
						if u.Query().Get("task") != task || len(u.Query()) != 2 {
							t.Fatal("query escaped incorrectly")
						}
					} else if u.Path != "/tasks/"+task {
						t.Fatal("path escaped incorrectly")
					}
				}
				if strings.Contains(res.Body.String(), "private-status-command") {
					t.Fatal("status exposed")
				}
			}
			first := read("")
			check(first, false, false)
			if origin == "stored" {
				template := "https://example.com/tasks?task={task}&fixed=yes"
				must(eng.SetDispatcher(ctx, "pat", "", "default", "build", flow.DispatcherPatch{LinkTemplate: &template}))
				second := read(first.Header().Get("ETag"))
				check(second, true, false)
				template = ""
				must(eng.SetDispatcher(ctx, "pat", "", "default", "build", flow.DispatcherPatch{LinkTemplate: &template}))
				check(read(second.Header().Get("ETag")), false, true)
			}
			for _, id := range []string{execute.RunID, plan.RunID} {
				var raw json.RawMessage
				if err := client.Get(ctx, "/v1/runs/"+id, &raw); err != nil || strings.Contains(string(raw), "remote_url") {
					t.Fatalf("ordinary run changed: %s %v", raw, err)
				}
			}
			must(eng.Submit(ctx, "pat", "", execute.RunID, "example/finished"))
			must(eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 7, "head"))
			must(eng.PRMerged(ctx, "github", "", "I1.1", "pat"))
			released, _ := flow.ReleaseClaimFrom(must(eng.ClaimRelease(hosted, "pat", "", flow.ReleaseClaimRequest{Runner: "runner", Item: "I1"})))
			must(eng.RecordRemoteTask(hosted, "pat", "", released.RunID, task, []string{"private-status-command"}))
			if origin == "stored" {
				template := file.LinkTemplate
				must(eng.SetDispatcher(ctx, "pat", "", "default", "build", flow.DispatcherPatch{LinkTemplate: &template}))
			}
			var releaseBoard api.Board
			res := read("")
			if err := json.Unmarshal(res.Body.Bytes(), &releaseBoard); err != nil || len(releaseBoard.ReleaseRuns) != 1 || releaseBoard.ReleaseRuns[0].RemoteURL == "" {
				t.Fatalf("release link omitted: %s %v", res.Body, err)
			}
			if origin == "stored" {
				template := "https://example.com/{slice}/{task}"
				must(eng.SetDispatcher(ctx, "pat", "", "default", "build", flow.DispatcherPatch{LinkTemplate: &template}))
				missingSlice := read("")
				if missingSlice.Code != 200 || strings.Contains(missingSlice.Body.String(), `"remote_url"`) {
					t.Fatalf("item-scoped run expanded slice: %s", missingSlice.Body)
				}
			}
			if origin == "stored" {
				for _, test := range []struct{ task, template string }{
					{"captured-secret", file.LinkTemplate},
					{"ordinary", "https://example.com/captured-secret/{task}"},
					{"secret", "https://example.com/captured-{task}"},
					{"mrt_R1_" + strings.Repeat("a", 43), file.LinkTemplate},
					{strings.Repeat("a", 43), "https://example.com/mrt_R1_{task}"},
					{"ghp_" + strings.Repeat("a", 36), file.LinkTemplate},
					{strings.Repeat("a", 36), "https://example.com/ghp_{task}"},
					{"/tmp/metronome-run-private", file.LinkTemplate},
					{"run-private", "https://example.com/tmp/metronome-{task}"},
				} {
					eng.View(func(st *flow.State) {
						st.Workstreams["default"].Dispatchers["build"].LinkTemplate = test.template
						for _, r := range st.Runs {
							if !r.Closed {
								r.RemoteTask = test.task
							}
						}
					})
					fresh := api.NewService(api.AuthOptions{})
					fresh.Ready(eng, storage)
					rr := httptest.NewRecorder()
					fresh.ServeHTTP(rr, httptest.NewRequest("GET", "/v1/board", nil))
					if rr.Code != 200 || strings.Contains(rr.Body.String(), `"remote_url"`) {
						t.Fatalf("unsafe board URL: %s", rr.Body)
					}
				}
			}
			eng.View(func(s *flow.State) {
				for _, r := range s.Runs {
					if r.RemoteURL != "" {
						t.Fatal("board mutated state")
					}
				}
			})
		})
	}
}

func TestDispatcherLinkTemplateAuthorization(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	registry, err := (instance.Config{Commands: []instance.RegisteredCommand{{Name: "worker", Kind: "dispatch", Command: []string{"true"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Loops = registry
	eng, err := flow.NewEngine(ctx, cfg, storage, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SeedOwners(ctx, "operator", map[string][]string{"default": {"owner"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncBacklog(ctx, "owner", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}); err != nil {
		t.Fatal(err)
	}
	claim, err := eng.ClaimPlan(ctx, "owner", "", "runner", "default", "I1")
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{"owner-login": "owner", "operator-login": "operator", "reader-login": "reader"}})
	svc.Ready(eng, storage)
	for _, token := range []string{"reader-login", claim.RunToken, "owner-login", "operator-login"} {
		want := 200
		if token == "reader-login" || token == claim.RunToken {
			want = 403
		}
		for _, clear := range []bool{false, true} {
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.LinkTemplate = "build", "worker", "runner", "https://example.com/{task}"
			var body any = spec
			path := "/v1/workstreams/default/dispatchers"
			if clear {
				path += "/build"
				body = map[string]string{"link_template": ""}
			}
			if token == "operator-login" {
				if clear {
					path = "/v1/workstreams/default/dispatchers/other"
				} else {
					spec.Name = "other"
					body = spec
				}
			}
			encoded, _ := json.Marshal(body)
			before := len(eng.EventsAfter(0, 1000))
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(encoded)))
			req.Header.Set("Authorization", "Bearer "+token)
			res := httptest.NewRecorder()
			svc.ServeHTTP(res, req)
			if res.Code != want {
				t.Fatalf("write = %d want %d: %s", res.Code, want, res.Body)
			}
			if want == 403 && len(eng.EventsAfter(0, 1000)) != before {
				t.Fatal("denied write emitted event")
			}
		}
	}
}

func TestDispatcherLinkTemplateRejectsSecretsBeforeStorage(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	cfg := operatedConfig()
	cfg.SafeIdentity = func(v string) bool { return !strings.Contains(v, "captured-secret") && !flow.HoldsRunToken(v) }
	registry, err := (instance.Config{Commands: []instance.RegisteredCommand{{Name: "worker", Kind: "dispatch", Command: []string{"true"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Loops = registry
	eng, err := flow.NewEngine(ctx, cfg, storage, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.LinkTemplate = "build", "worker", "runner", "https://example.com/{task}"
	if _, err := eng.AddDispatcher(ctx, "operator", "", "default", spec); err != nil {
		t.Fatal(err)
	}
	svc := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{"operator-login": "operator"}, AnonymousReads: true})
	svc.Ready(eng, storage)
	for _, marker := range []string{"mrt_R1_" + strings.Repeat("a", 43), "captured-secret"} {
		for _, set := range []bool{false, true} {
			template := "https://example.com/" + marker + "/{task}"
			path := "/v1/workstreams/default/dispatchers"
			spec.Name, spec.LinkTemplate = "refused", template
			var body any = spec
			if set {
				path += "/build"
				body = flow.DispatcherPatch{LinkTemplate: &template}
			}
			encoded, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			before := eng.LastSeq()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(encoded)))
			req.Header.Set("Authorization", "Bearer operator-login")
			res := httptest.NewRecorder()
			svc.ServeHTTP(res, req)
			if res.Code != http.StatusBadRequest || eng.LastSeq() != before {
				t.Fatalf("unsafe write: status %d, sequence %d -> %d", res.Code, before, eng.LastSeq())
			}
			var failure flow.Error
			if err := json.Unmarshal(res.Body.Bytes(), &failure); err != nil || failure.Code != flow.CodeInvalid {
				t.Fatal("expected invalid-input response")
			}
			responses := []string{res.Body.String()}
			for _, readPath := range []string{"/v1/events", "/v1/workstreams", "/v1/workstreams/default/dispatchers"} {
				read := httptest.NewRecorder()
				readRequest := httptest.NewRequest(http.MethodGet, readPath, nil)
				if readPath == "/v1/workstreams/default/dispatchers" {
					readRequest.Header.Set("Authorization", "Bearer operator-login")
				}
				svc.ServeHTTP(read, readRequest)
				if read.Code != http.StatusOK {
					t.Fatalf("read %s: %d", readPath, read.Code)
				}
				responses = append(responses, read.Body.String())
			}
			for _, response := range responses {
				if strings.Contains(response, template) || strings.Contains(response, marker) {
					t.Fatal("rejected template exposed in response")
				}
			}
			eng.View(func(s *flow.State) {
				dispatchers := s.Workstreams["default"].Dispatchers
				if len(dispatchers) != 1 || dispatchers["build"].LinkTemplate != "https://example.com/{task}" {
					t.Fatal("rejected write changed dispatcher state")
				}
			})
		}
	}
}
