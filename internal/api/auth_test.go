package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestTrustedLocalBearerlessClaimantProposalAfterReplay(t *testing.T) {
	st := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}})
	svc.Ready(eng, st)
	client := api.Client{BaseURL: "http://127.0.0.1", HTTP: api.LocalHTTP(svc), Actor: "pat", ExplicitActor: true}
	post := func(path string, body, result any) {
		t.Helper()
		if err := client.Post(t.Context(), path, "", body, result); err != nil {
			t.Fatal(err)
		}
	}
	post("/v1/backlog/sync", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}}, nil)
	post("/v1/plan/claims", api.PlanClaimRequest{RunnerID: "laptop", ItemID: "I1"}, nil)
	var proposal flow.Result
	post("/v1/runs/R1/propose", api.RunProposeRequest{ItemID: "I1", Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}}, &proposal)
	for _, event := range proposal.Events {
		if event.Auth != nil {
			t.Fatal("bearerless LocalHTTP proposal acquired auth metadata")
		}
	}
	replayed, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc.Ready(replayed, st)
	const approve = "/v1/items/I1/plan/approve"
	if err := client.Post(t.Context(), approve, "", api.ApproveRequest{}, nil); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatal("trusted local claimant could approve their own unverified proposal", err)
	}
	client.Actor = "sam"
	post(approve, api.ApproveRequest{}, nil)
}

func TestRunBearerCannotApprovePlans(t *testing.T) {
	for _, board := range []string{"signed in", "no sign-in", "trusted local"} {
		for _, credential := range []string{"live", "closed", "expired", "replaced", "invalid"} {
			t.Run(board+"/"+credential, func(t *testing.T) {
				ctx := t.Context()
				st := store.NewMemory()
				now, cfg := time.Now(), flow.DefaultConfig()
				var offset atomic.Int64
				clock := func() time.Time { return now.Add(time.Duration(offset.Load())) }
				eng, err := flow.NewEngine(ctx, cfg, st, clock)
				if err != nil {
					t.Fatal(err)
				}
				auth := api.AuthOptions{}
				var personToken, otherToken string
				if board != "no sign-in" {
					issuer := oidctest.New(t)
					auth.Authenticator = oidc.Issuers{issuer.URL: {
						Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
					}}
					if board == "signed in" {
						personToken = oidctest.Sign(t, "RS256", "first", map[string]any{
							"iss": issuer.URL, "aud": "metronome", "exp": now.Add(time.Hour).Unix(), "sub": "pat-id", "preferred_username": "pat",
						})
						otherToken = oidctest.Sign(t, "RS256", "first", map[string]any{
							"iss": issuer.URL, "aud": "metronome", "exp": now.Add(time.Hour).Unix(), "sub": "sam-id", "preferred_username": "sam",
						})
					}
				}
				svc := api.NewService(auth)
				svc.Ready(eng, st)
				client := api.Client{BaseURL: "http://127.0.0.1", Actor: "pat", ExplicitActor: true}
				if board == "trusted local" {
					client.HTTP = api.LocalHTTP(svc)
				} else {
					server := httptest.NewServer(svc)
					defer server.Close()
					client.BaseURL, client.HTTP = server.URL, server.Client()
				}
				bearer := personToken
				client.Token = func(context.Context) (string, error) { return bearer, nil }
				post := func(path, id string, body, result any) {
					t.Helper()
					if err := client.Post(ctx, path, id, body, result); err != nil {
						t.Fatal(err)
					}
				}
				post("/v1/backlog/sync", "", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}}, nil)
				claimRequest := api.PlanClaimRequest{RunnerID: "laptop", ItemID: "I1"}
				var claim flow.Result
				post("/v1/plan/claims", "claim", claimRequest, &claim)
				token := claim.RunToken
				if token == "" {
					t.Fatal("missing claim token")
				}
				want := http.StatusUnauthorized
				switch credential {
				case "live":
					want = http.StatusForbidden
				case "closed":
					bearer = token
					post("/v1/runs/R1/propose", "propose", api.RunProposeRequest{ItemID: "I1", Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}}, nil)
					if board == "trusted local" {
						replayed, err := flow.NewEngine(ctx, cfg, st, clock)
						if err != nil {
							t.Fatal(err)
						}
						svc.Ready(replayed, st)
						eng = replayed
					}
					client.Actor, bearer = "sam", otherToken
					if err := client.Post(ctx, "/v1/items/I1/plan/approve", "", api.ApproveRequest{}, nil); flow.CodeOf(err) != flow.CodeConflict {
						t.Fatal("non-owner was not rejected", err)
					}
					client.Actor = "pat"
				case "expired":
					offset.Store(int64(cfg.Lease))
				case "replaced":
					post("/v1/plan/claims", "claim", claimRequest, &claim)
					if claim.RunToken == "" || claim.RunToken == token {
						t.Fatal("claim did not replace its token")
					}
				case "invalid":
					token = "mrt_invalid"
				}
				const approve = "/v1/items/I1/plan/approve"
				bearer = token
				before := len(eng.EventsAfter(0, 100))
				var status *api.StatusError
				err = client.Post(ctx, approve, "approve", api.ApproveRequest{}, nil)
				if !errors.As(err, &status) || status.Code != want || len(eng.EventsAfter(0, 100)) != before {
					t.Fatalf("expected status %d and no events, got %v", want, err)
				}
				if credential == "live" && board == "trusted local" {
					err := client.Post(ctx, "/v1/runs/R2/propose", "", api.RunProposeRequest{}, nil)
					if !errors.As(err, &status) || status.Code != http.StatusForbidden {
						t.Fatal("trusted local run bearer was not scoped to its run", err)
					}
				}
				if credential == "closed" {
					bearer = personToken
					post(approve, "approve", api.ApproveRequest{}, nil)
					bearer = token
					if err := client.Post(ctx, approve, "approve", api.ApproveRequest{}, nil); !errors.As(err, &status) || status.Code != http.StatusUnauthorized {
						t.Fatal("run token replayed the owner's approval", err)
					}
				}
			})
		}
	}
}

func TestLoopManagementAuthorization(t *testing.T) {
	for _, mode := range []string{"off", "oidc"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now()
			st := store.NewMemory()
			cfg := flow.DefaultConfig()
			cfg.Operators = []string{"operator"}
			registry, err := (instance.Config{
				Commands: []instance.RegisteredCommand{{Name: "example", Kind: "dispatch", Command: []string{"true"}}},
				Connectors: []instance.Connector{
					{Name: "issues", Kind: "github", Instance: "hosted", Repos: []string{"acme/app"}, Projects: []string{"acme/3"}},
					{Name: "boards", Kind: "ado", Instance: "hosted", Org: "https://example.com/acme", Assignee: "owner@example.com", Projects: []string{"team"}},
					{Name: "feed", Kind: "http", AllowedPrefixes: []string{"https://example.com/feed/"}, TokenEnvs: []string{"EXAMPLE_BEARER"}},
					{Name: "notion-profile", Kind: "notion", Databases: []string{"00000000000000000000000000000001"}, TokenEnv: "ACME_NOTION_BEARER"},
				},
			}).LoopPolicy(nil)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Loops = registry
			eng, err := flow.NewEngine(ctx, cfg, st, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			tokens := map[string]string{}
			options := api.AuthOptions{AnonymousReads: true}
			if mode == "oidc" {
				issuer := oidctest.New(t)
				options.Authenticator = oidc.Issuers{issuer.URL: {
					Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
				}}
				for _, actor := range []string{"owner", "operator", "member", "other"} {
					tokens[actor] = oidctest.Sign(t, "RS256", "first", map[string]any{
						"iss": issuer.URL, "aud": "metronome", "exp": now.Add(time.Hour).Unix(),
						"sub": actor + "-id", "preferred_username": actor,
					})
				}
			}
			svc := api.NewService(options)
			svc.Ready(eng, st)
			request := func(method, path, body, actor, token, id string, want int) flow.Result {
				t.Helper()
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set(api.HeaderActor, actor)
				req.Header.Set(api.HeaderRequestID, id)
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				rec := httptest.NewRecorder()
				svc.ServeHTTP(rec, req)
				if rec.Code != want {
					t.Fatalf("%s %s as %s: %d != %d: %s", method, path, actor, rec.Code, want, rec.Body.String())
				}
				if want == http.StatusUnauthorized && !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
					t.Fatalf("%s %s: missing bearer challenge", method, path)
				}
				var result flow.Result
				if method == "POST" && json.Unmarshal(rec.Body.Bytes(), &result) != nil {
					t.Fatal(rec.Body.String())
				}
				if want != 200 && (len(result.Events) != 0 || result.Duplicate || len(result.Notes) != 0 || result.RunToken != "") {
					t.Fatal("rejected request returned a command result")
				}
				return result
			}
			post := func(path, body, actor, id string, want int) flow.Result {
				return request("POST", path, body, actor, tokens[actor], id, want)
			}
			const workstreams = "/v1/workstreams"
			const base = workstreams + "/example"
			post(workstreams, `{"name":"example"}`, "owner", "create", 200)
			post(workstreams, `{"name":"team"}`, "other", "", 200)
			if !post(workstreams, `{"name":"example"}`, "owner", "create", 200).Duplicate {
				t.Fatal("creator retry is not a duplicate")
			}
			post(workstreams, `{"name":"example"}`, "member", "create", 403)
			post(base+"/owners/add", `{"actor":"member"}`, "owner", "create", 403)
			claim := func(ws, actor string) string {
				t.Helper()
				if _, err := eng.SyncBacklog(ctx, actor, "", ws, []flow.BacklogItem{{Ref: ws + "-1", Title: "Example", Owner: actor}}); err != nil {
					t.Fatal(err)
				}
				result := post("/v1/plan/claims", fmt.Sprintf(`{"runner_id":"example","workstream":%q}`, ws), actor, "", 200)
				if result.RunToken == "" {
					t.Fatal("missing real run token")
				}
				return result.RunToken
			}
			ownRun, otherRun := claim("example", "owner"), claim("team", "other")
			post(base+"/plan-gate", `{"approval":"never"}`, "owner", "", 200)
			post(base+"/plan-gate", `{"approval":"human_from_tier","human_from_tier":2}`, "operator", "", 200)
			post(base+"/plan-gate", `{"approval":"always"}`, "member", "", 403)
			post(base+"/plan-gate", `{"approval":"always"}`, "other", "", 403)
			request("POST", base+"/plan-gate", `{"approval":"always"}`, "", ownRun, "", 403)
			request("POST", workstreams, `{"name":"run"}`, "", ownRun, "", 403)
			request("POST", workstreams, `{"name":"run"}`, "", otherRun, "", 403)
			if mode == "oidc" {
				request("GET", base+"/sources", "", "", "", "", 401)
				request("GET", base+"/dispatchers", "", "", "", "", 401)
				request("GET", base+"/owners", "", "", "", "", 401)
			}
			request("GET", base+"/sources", "", "", ownRun, "", 403)
			post(base+"/sources", `{"name":"alpha","command":["printf"]}`, "owner", "", 400)
			post(base+"/sources", `{"name":"alpha","command":"example","unknown":true}`, "owner", "", 400)
			post(base+"/owners/add", `{"actor":"restored"}`, "operator", "", 200)
			post(base+"/members/add", `{"actor":"member"}`, "operator", "", 200)
			post(base+"/members/add", `{"actor":"temporary"}`, "operator", "", 200)
			post(base+"/members/remove", `{"actor":"temporary"}`, "operator", "", 200)
			request("GET", base+"/members", "", "", ownRun, "", 403)
			if mode == "oidc" {
				request("GET", base+"/members", "", "", "", "", 401)
				request("GET", "/v1/board", "", "", "", "", 200)
				request("GET", workstreams, "", "", "", "", 200)
			}
			events := func() int {
				t.Helper()
				log, err := st.Load(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return len(log)
			}
			for i, op := range []struct{ path, body string }{
				{"/owners/add", `{"actor":"alternate"}`},
				{"/owners/remove", `{"actor":"alternate"}`},
				{"/sources", `{"name":"alpha","command":"issues","params":{"repo":"acme/app","project":"acme/3"}}`},
				{"/sources/alpha", `{"every":"1m"}`},
				{"/sources/alpha", `{"command":"feed","params":{"url":"https://example.com/feed/items"}}`},
				{"/sources/alpha/remove", `{}`},
				{"/sources", `{"name":"notion","command":"notion-profile","params":{"database":"00000000000000000000000000000001","ready_statuses":"Ready","owner":"owner"}}`},
				{"/dispatchers", `{"name":"beta","command":"example","runner":"example"}`},
				{"/dispatchers/beta", `{"runner":"team"}`},
				{"/dispatchers/beta/remove", `{}`},
				{"/limits", `{"execute":9}`},
				{"/adopt-label", `{"label":"adopt"}`},
				{"/run-as", `{"run_as":"svc-example"}`},
				{"/merge", `{"on_behind":"ignore"}`},
				{"/repos", `{"repos":["acme/app"]}`},
				{"/groups", `{"groups":["platform"]}`},
				{"/release", `{"claim_tiers":"all"}`},
				{"/review", `{"quiet_seconds":120}`},
				{"/members/add", `{"actor":"alternate"}`},
				{"/members/remove", `{"actor":"alternate"}`},
			} {
				t.Run(op.path, func(t *testing.T) {
					id := fmt.Sprintf("manage-%d", i)
					path := base + op.path
					refuse := func(id string) {
						t.Helper()
						before := events()
						post(path, op.body, "member", id, 403)
						post(path, op.body, "other", id, 403)
						request("POST", path, op.body, "", ownRun, id, 403)
						request("POST", path, op.body, "", otherRun, id, 403)
						if mode == "oidc" {
							request("POST", path, op.body, "owner", tokens["member"], id, 403)
							request("POST", path, op.body, "owner", "", id, 401)
							request("POST", path, op.body, "owner", "not-a-jwt", id, 401)
						}
						if events() != before {
							t.Fatal("refusal changed the event log")
						}
					}
					refuse("")
					res := post(path, op.body, "owner", id, 200)
					if len(res.Events) != 1 || res.Events[0].Actor != "owner" {
						t.Fatalf("owner write: %+v", res)
					}
					if !post(path, op.body, "owner", id, 200).Duplicate {
						t.Fatal("owner retry is not a duplicate")
					}
					refuse(id)
					post("/v1/tick", `{}`, "owner", id, 403)
					post(workstreams, `{"name":"example"}`, "owner", id, 403)
					post(workstreams+"/team"+op.path, op.body, "other", id, 403)
				})
			}
			const pairedSource = `{"name":"alpha","command":"issues","params":{"repo":"acme/app","project":"acme/3"}}`
			post(base+"/sources", pairedSource, "operator", "", 200)
			for _, test := range []struct{ name, command, params string }{
				{"instance override", "issues", `{"repo":"acme/app","project":"acme/3","instance":"other"}`},
				{"organization override", "boards", `{"project":"team","query":"12345678-1234-1234-1234-123456789abc","org":"https://example.com/other"}`},
				{"raw WIQL path", "boards", `{"project":"team","wiql":"/example/query.wiql"}`},
				{"prefix override", "feed", `{"url":"https://example.com/feed/items","allow_prefix":"https://example.com/"}`},
				{"flag-like value", "issues", `{"repo":"acme/app","project":"acme/3","label":"--example"}`},
				{"unapproved project", "issues", `{"repo":"acme/app","project":"acme/4"}`},
				{"unapproved URL", "feed", `{"url":"https://example.com/private/items"}`},
				{"unapproved bearer name", "feed", `{"url":"https://example.com/feed/items","token_env":"EXAMPLE_UNAPPROVED"}`},
			} {
				t.Run(test.name, func(t *testing.T) {
					before := events()
					post(base+"/sources", fmt.Sprintf(`{"name":"new","command":%q,"params":%s}`, test.command, test.params), "owner", "", 400)
					post(base+"/sources/alpha", fmt.Sprintf(`{"command":%q,"params":%s}`, test.command, test.params), "owner", "", 400)
					if events() != before {
						t.Fatal("invalid source definition changed the event log")
					}
				})
			}
			before := events()
			post(base+"/dispatchers", `{"name":"new","command":"issues","runner":"example"}`, "owner", "", 400)
			for _, authActor := range []string{"owner", "operator", "member"} {
				request("GET", base+"/sources/alpha/publisher/batch", "", authActor, tokens[authActor], "", 403)
				post(base+"/sources/alpha/publisher/advance", `{"after":0,"seq":1}`, authActor, "", 403)
			}
			request("GET", base+"/sources/alpha/publisher/batch", "", "", ownRun, "", 403)
			request("POST", base+"/sources/alpha/publisher/advance", `{"after":0,"seq":1}`, "", ownRun, "", 403)
			if events() != before {
				t.Fatal("refused dispatcher or publisher request changed the event log")
			}
			post(base+"/owners/remove", `{"actor":"owner"}`, "operator", "", 200)
			post(base+"/owners/add", `{"actor":"alternate"}`, "owner", "manage-0", 403)
		})
	}
}

func TestLoopManagementValidatesDefinitions(t *testing.T) {
	st := store.NewMemory()
	cfg := flow.DefaultConfig()
	cfg.Loops = managementTestPolicy{}
	eng, err := flow.NewEngine(t.Context(), cfg, st, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService(api.AuthOptions{})
	svc.Ready(eng, st)
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set(api.HeaderActor, "owner")
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		return rec
	}

	const workstreams = "/v1/workstreams"
	const base = workstreams + "/example"
	for _, setup := range []struct{ path, body string }{
		{workstreams, `{"name":"example"}`},
		{base + "/sources", `{"name":"alpha","command":"example"}`},
		{base + "/dispatchers", `{"name":"beta","command":"example","runner":"example"}`},
		{base + "/dispatchers", `{"name":"remote","command":"example","runner":"example","remote":true}`},
		{base + "/dispatchers", `{"name":"release","command":"example","runner":"example","stage":"release","remote":true}`},
		{base + "/dispatchers/remote", `{"stage":"release"}`},
	} {
		if rec := post(setup.path, setup.body); rec.Code != http.StatusOK {
			t.Fatalf("setup %s: %d: %s", setup.path, rec.Code, rec.Body)
		}
	}

	const raw = "raw commands are not accepted"
	for _, tc := range []struct{ name, path, body, message string }{
		{"source add", "/sources", `{"name":"new","command":["printf"]}`, raw},
		{"source set", "/sources/alpha", `{"command":["printf"]}`, raw},
		{"dispatcher add", "/dispatchers", `{"name":"new","command":["printf"],"runner":"example"}`, raw},
		{"dispatcher set", "/dispatchers/beta", `{"command":["printf"]}`, raw},
		{"nested parameter", "/dispatchers", `{"name":"new","command":"example","runner":"example","params":{"command":[1]}}`, "invalid or unknown management fields"},
		{"release with open PR", "/dispatchers", `{"name":"new","command":"example","runner":"example","stage":"release","open_pr":true}`, "open-pr requires stage execute"},
		{"open PR added to release", "/dispatchers/release", `{"open_pr":true}`, "open-pr requires stage execute"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := eng.LastSeq()
			rec := post(base+tc.path, tc.body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.message) {
				t.Errorf("want %d with %q, got %d: %s", http.StatusBadRequest, tc.message, rec.Code, rec.Body)
			}
			if got := eng.LastSeq(); got != before {
				t.Errorf("rejection changed the event sequence from %d to %d", before, got)
			}
		})
	}
	req := httptest.NewRequest(http.MethodGet, base+"/dispatchers", nil)
	req.Header.Set(api.HeaderActor, "owner")
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	var dispatchers []flow.StoredDispatcher
	if err := json.Unmarshal(rec.Body.Bytes(), &dispatchers); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("list dispatchers: %d: %s (%v)", rec.Code, rec.Body, err)
	}
	if len(dispatchers) != 3 || dispatchers[1].Name != "release" || dispatchers[1].Stage != "release" || !dispatchers[1].Remote || dispatchers[1].OpenPR ||
		dispatchers[2].Name != "remote" || dispatchers[2].Stage != "release" || !dispatchers[2].Remote {
		t.Fatalf("unexpected stored dispatchers: %+v", dispatchers)
	}
}

type managementTestPolicy struct{}

func (managementTestPolicy) ValidateLoop(_, _, _, _ string, _ map[string]string) error { return nil }

type sourceMapTestPolicy struct {
	managementTestPolicy
	eng *flow.Engine
}

func (policy *sourceMapTestPolicy) SourceStateMap(workstream string, source flow.StoredSource) flow.EffectiveStateMap {
	value := source.Params["example"]
	source.Params["example"] = "changed"
	var stored string
	policy.eng.View(func(state *flow.State) {
		stored = state.Workstreams[workstream].Sources[source.Name].Params["example"]
	})
	return flow.EffectiveStateMap{Fallback: map[string]string{"claimed": stored}, ByType: map[string]map[string]string{"Feature": {"claimed": value}}}
}

func TestSourceListResolvesOutsideView(t *testing.T) {
	policy := &sourceMapTestPolicy{}
	st := store.NewMemory()
	cfg := flow.DefaultConfig()
	cfg.Loops = policy
	eng, err := flow.NewEngine(t.Context(), cfg, st, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	policy.eng = eng
	svc := api.NewService(api.AuthOptions{})
	svc.Ready(eng, st)
	client := api.Client{BaseURL: "http://example.com", Actor: "owner", HTTP: api.LocalHTTP(svc)}
	const path = "/v1/workstreams/example/sources"
	if err := client.Post(t.Context(), "/v1/workstreams", "", map[string]string{"name": "example"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Post(t.Context(), path, "", flow.SourceSpec{Name: "alpha", Command: "example", Params: map[string]string{"example": "Ready"}}, nil); err != nil {
		t.Fatal(err)
	}
	var views []api.SourceView
	if err := client.Get(t.Context(), path, &views); err != nil || len(views) != 1 || views[0].StateMap["claimed"] != "Ready" || views[0].TypeStateMaps["Feature"]["claimed"] != "Ready" {
		t.Fatal(views, err)
	}
}

func TestRunTokenScopeAndAttribution(t *testing.T) {
	st := store.NewMemory()
	now := time.Now()
	cfg := flow.DefaultConfig()
	eng, err := flow.NewEngine(t.Context(), cfg, st, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SeedOwners(t.Context(), "operator", map[string][]string{"default": {"pat@example.com"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Example", Owner: "pat"},
		{Ref: "ACME-2", Title: "Other", Owner: "pat"},
		{Ref: "ACME-3", Title: "Execute", Owner: "pat"},
	}); err != nil {
		t.Fatal(err)
	}
	issuer := oidctest.New(t)
	userToken := oidctest.Sign(t, "RS256", "first", map[string]any{
		"iss": issuer.URL, "aud": "metronome", "exp": now.Add(time.Hour).Unix(), "sub": "pat-id", "preferred_username": "pat",
	})
	s := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
		Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
	}}, AnonymousReads: true})
	open := api.NewService()
	request := func(s *api.Service, method, path, token, body, actor, requestID string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if actor != "" {
			req.Header.Set(api.HeaderActor, actor)
		}
		req.Header.Set(api.HeaderRequestID, requestID)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%s %s: got %d, want %d", method, path, rec.Code, want)
		}
		if want == 401 && token != "" && !strings.Contains(rec.Header().Get("WWW-Authenticate"), "invalid_token") {
			t.Error("missing invalid_token challenge")
		}
		if want != 200 && token != "" && strings.Contains(rec.Body.String(), token) {
			t.Fatal("response contains bearer")
		}
		return rec
	}
	request(open, "GET", "/v1/runs/R1", "mrt_invalid", "", "", "", 503)
	s.Ready(eng, st)
	open.Ready(eng, st)
	assigner := oidctest.Sign(t, "RS256", "first", map[string]any{
		"iss": issuer.URL, "aud": "metronome", "exp": now.Add(time.Hour).Unix(), "sub": "assigner-id", "preferred_username": "pat@example.com",
	})
	for _, path := range []string{"/v1/claims", "/v1/plan/claims"} {
		request(s, "POST", path, userToken, `{"runner_id":"example","assigned":true,"unexpected":true}`, "", "", 400)
	}
	request(s, "POST", "/v1/plan/claims", userToken, `{"runner_id":"example","assigned":true,"item_id":"I1"}`, "", "", 409)
	request(s, "POST", "/v1/items/I1/assign", assigner, "{\"runner\":\"\xff\"}", "", "", 400)
	request(s, "POST", "/v1/items/I1/assign", assigner, `{"runner":"example","unexpected":true}`, "", "", 400)
	assigned := request(s, "POST", "/v1/items/I1/assign", assigner, `{"runner":"example"}`, "", "", 200)
	var assignmentResult flow.Result
	if err := json.Unmarshal(assigned.Body.Bytes(), &assignmentResult); err != nil || len(assignmentResult.Events) != 1 {
		t.Fatal(assigned.Body.String(), err)
	}
	if ev := assignmentResult.Events[0]; ev.Type != flow.EvItemAssigned || ev.Actor != "pat@example.com" ||
		ev.Auth == nil || ev.Auth.Issuer != issuer.URL || ev.Auth.Subject != "assigner-id" {
		t.Fatalf("assignment attribution: %+v", ev)
	}
	boardResponse := request(s, "GET", "/v1/board", "", "", "", "", 200)
	var board api.Board
	if err := json.Unmarshal(boardResponse.Body.Bytes(), &board); err != nil || len(board.Items) != 3 {
		t.Fatal(boardResponse.Body.String(), err)
	}
	foundAssignment := false
	for _, item := range board.Items {
		if item.ID == "I1" {
			a := item.Assignment
			foundAssignment = a != nil && a.Runner == "example" && a.By == "pat@example.com" && a.Issuer == issuer.URL && a.Subject == "assigner-id"
		}
	}
	if !foundAssignment {
		t.Fatal("board did not project authenticated assignment")
	}
	claim := func(item, key string) string {
		t.Helper()
		body := fmt.Sprintf(`{"runner_id":"example","item_id":%q,"assigned":%t}`, item, item == "I1")
		rec := request(s, "POST", "/v1/plan/claims", userToken, body, "", key, 200)
		var result flow.Result
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.RunToken == "" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("claim response is missing an uncached token", err)
		}
		return result.RunToken
	}
	token, other := claim("I1", "claim-one"), claim("I2", "claim-two")
	for _, tt := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/v1/runs/R1", "", 200},
		{"HEAD", "/v1/runs/R1", "", 200},
		{"GET", "/v1/runs/R1/history", "", 404},
		{"GET", "/v1/runs/R1/plan-history", "", 200},
		{"GET", "/v1/runs/R1/brief", "", 200},
		{"HEAD", "/v1/runs/R1/brief", "", 200},
		{"POST", "/v1/runs/R1/heartbeat", `{"note":"working"}`, 200},
		{"POST", "/v1/runs/R1/flag", "{", 400},
		{"POST", "/v1/runs/R1/submit", "{", 400},
		{"POST", "/v1/runs/R1/propose", "{", 400},
		{"POST", "/v1/runs/R1/release", "{", 400},
		{"GET", "/v1/board", "", 403},
		{"GET", "/v1/team-notify/unroutable", "", 403},
		{"HEAD", "/v1/team-notify/unroutable", "", 403},
		{"GET", "/v1/events", "", 403},
		{"GET", "/v1/whoami", "", 403},
		{"GET", "/v1/auth/config", "", 403},
		{"GET", "/healthz", "", 403},
		{"POST", "/v1/claims", "", 403},
		{"POST", "/v1/plan/claims", "", 403},
		{"POST", "/v1/items/I1/assign", `{"runner":"example"}`, 403},
		{"POST", "/v1/items/I1/owner", `{"owner":"sam"}`, 403},
		{"POST", "/v1/items/I1/unassign", "", 403},
		{"POST", "/v1/items/I1/release-done", "", 403},
		{"POST", "/v1/items/I1/plan/approve", "", 403},
		{"POST", "/v1/items/I1/plan/drop", "", 403},
		{"POST", "/v1/workstreams/default/limits", "", 403},
		{"POST", "/v1/backlog/intake", "", 403},
		{"POST", "/v1/github/adopt", "", 403},
		{"POST", "/v1/github/observe-prs", "", 403},
		{"POST", "/v1/github/review-read", "", 403},
		{"POST", "/v1/github/review-hold", "", 403},
		{"POST", "/v1/github/hold-ask", "", 403},
		{"POST", "/v1/github/triage-ask", "", 403},
		{"POST", "/v1/github/triage-ask-cleared", "", 403},
		{"POST", "/v1/github/review-hold-cleared", "", 403},
		{"POST", "/v1/flags/F1/resolve", "", 403},
		{"POST", "/v1/tick", "", 403},
		{"POST", "/v1/runs/R2/heartbeat", "", 403},
		{"POST", "/v1/runs/%521/heartbeat", "", 403},
		{"GET", "/v1/runs/R1/history/", "", 403},
		{"GET", "/v1/runs/R2/brief", "", 403},
		{"GET", "/v1/runs/R2", "", 403},
		{"GET", "/v1/runs/R1/brief/", "", 403},
		{"GET", "/v1/runs/%521/brief", "", 403},
		{"GET", "/v1/inbox/pat", "", 403},
		{"GET", "/v1/workstreams", "", 403},
		{"POST", "/v1/runs/R1/brief", "", 403},
		{"DELETE", "/v1/runs/R1", "", 403},
	} {
		before := eng.LastSeq()
		rec := request(s, tt.method, tt.path, token, tt.body, "", "", tt.want)
		if tt.want == 403 && eng.LastSeq() != before {
			t.Fatalf("refused run-token request %s %s mutated the event log", tt.method, tt.path)
		}
		if strings.Contains(rec.Body.String(), token) || tt.want == 403 && !strings.Contains(rec.Body.String(), "R1") {
			t.Errorf("%s %s: unsafe or unhelpful response", tt.method, tt.path)
		}
		if tt.path == "/v1/github/observe-prs" {
			var refusal flow.Error
			if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil || refusal.Code != flow.CodeForbidden {
				t.Fatal(refusal, err)
			}
		}
	}
	request(s, "POST", "/v1/runs/R1/heartbeat", token, "", "acme", "", 403)
	request(s, "POST", "/v1/runs/R1/heartbeat", token, "", "", "claim-two", 409)
	request(s, "POST", "/v1/runs/R1/heartbeat", token, fmt.Sprintf(`{"note":%q}`, token), "", "", 400)
	request(open, "GET", "/v1/board", "", "", "", "", 200)
	request(open, "GET", "/v1/board", token, "", "", "", 403)
	request(open, "GET", "/v1/runs/R1", "mrt_invalid", "", "", "", 401)
	request(open, "GET", "/v1/runs/R1", token, "", "", "", 200)
	ownBrief := request(s, "GET", "/v1/runs/R1/brief", token, "", "", "", 200)
	if ordinary := request(s, "GET", "/v1/runs/R1/brief", userToken, "", "", "", 200); ordinary.Body.String() != ownBrief.Body.String() {
		t.Errorf("run token and user brief differ:\n%s\n%s", ownBrief.Body.String(), ordinary.Body.String())
	}
	if ownBrief.Header().Get("Cache-Control") != "no-store" || !strings.Contains(ownBrief.Body.String(), `"stage":"plan"`) {
		t.Errorf("run-token brief: %v %s", ownBrief.Header(), ownBrief.Body.String())
	}
	if anonymous := request(s, "GET", "/v1/runs/R1/brief", "", "", "", "", 401); anonymous.Header().Get("WWW-Authenticate") == "" {
		t.Error("anonymous brief read got no challenge")
	}
	request(s, "POST", "/v1/runs/R1/release", token, "", "", "", 200)
	request(s, "GET", "/v1/runs/R1", token, "", "", "", 401)
	request(s, "GET", "/v1/runs/R1/brief", token, "", "", "", 401)
	closedBrief := request(s, "GET", "/v1/runs/R1/brief", userToken, "", "", "", 200)
	briefs := []string{ownBrief.Body.String(), closedBrief.Body.String()}

	must := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(eng.StartPlan(t.Context(), "example", "", "", "I3"))
	must(eng.ProposePlan(t.Context(), "example", "", "I3", []flow.SliceSpec{
		{Title: "Build", Repo: "acme/app", Approvers: []string{"rev"}}, {Title: "Docs", Repo: "acme/app"},
	}, ""))
	must(eng.ApprovePlan(t.Context(), "pat", "", "I3", nil))
	var execution flow.Result
	request(s, "POST", "/v1/claims", userToken, `{"runner_id":"example","slice_id":"I3.1","assigned":true}`, "", "", 409)
	request(s, "POST", "/v1/items/I3/assign", assigner, `{"runner":"example"}`, "", "", 200)
	claimed := request(s, "POST", "/v1/claims", userToken, `{"runner_id":"example","slice_id":"I3.1","assigned":true}`, "", "", 200)
	if err := json.Unmarshal(claimed.Body.Bytes(), &execution); err != nil || execution.RunToken == "" {
		t.Fatal("execution claim did not issue a run token", err)
	}
	executionClaim, ok := flow.ClaimFrom(execution)
	if !ok || executionClaim.RunAs != "pat@example.com" || executionClaim.AssignedTo != "example" {
		t.Fatalf("missing assigned execution claim: %+v", executionClaim)
	}
	raised, err := eng.RaiseFlag(t.Context(), "pat", "", flow.Subject{Kind: flow.SubjectSlice, ID: "I3.2"}, flow.AskDecide, "Ready to start?", "pat")
	must(raised, err)
	var hold struct {
		ID string `json:"flag_id"`
	}
	if err := json.Unmarshal(raised.Events[0].Data, &hold); err != nil || hold.ID == "" {
		t.Fatal(raised.Events, err)
	}
	resolvePath := "/v1/flags/" + hold.ID + "/resolve"
	request(s, "POST", resolvePath, execution.RunToken, `{"answer":"go ahead"}`, "", "", 403)
	for _, path := range []string{"/v1/criteria/revise", "/v1/github/criteria-synced"} {
		request(s, "POST", path, execution.RunToken, `{}`, "", "", 403)
		request(s, "POST", path, userToken, `{}`, "other-person", "", 403)
	}
	eng.View(func(state *flow.State) {
		if flag := state.Flags[hold.ID]; flag == nil || flag.Closed {
			t.Fatalf("run bearer resolved hold: %+v", flag)
		}
	})
	sam := oidctest.Sign(t, "RS256", "first", map[string]any{
		"iss": issuer.URL, "aud": "metronome", "exp": now.Add(time.Hour).Unix(), "sub": "sam-id", "preferred_username": "sam",
	})
	request(s, "POST", resolvePath, sam, `{"answer":"go ahead"}`, "", "", 200)
	eng.View(func(state *flow.State) {
		if flag := state.Flags[hold.ID]; !flag.Closed || flag.AnsweredBy != "sam" || flag.Owner != "pat" {
			t.Fatalf("unexpected hold resolution: %+v", flag)
		}
	})
	runPath := "/v1/runs/" + executionClaim.RunID
	beforeIdentitySubmit := eng.LastSeq()
	request(s, "POST", "/v1/claims", execution.RunToken, `{"runner_id":"example","github_login":"rev"}`, "", "", 403)
	refusedIdentity := request(s, "POST", runPath+"/submit", execution.RunToken, `{"branch":"topic","github_login":"rev"}`, "", "", 400)
	if !strings.Contains(refusedIdentity.Body.String(), "unknown field") || eng.LastSeq() != beforeIdentitySubmit {
		t.Fatal("submit accepted claim-only identity", refusedIdentity.Body.String())
	}
	eng.View(func(state *flow.State) {
		if state.Runs[executionClaim.RunID].Closed || state.Runs[executionClaim.RunID].GitHubLogin != "" || state.Slices["I3.1"].RunWindows[0].Login != "" {
			t.Fatal("refused request changed identity or closed run")
		}
	})

	ghToken := "ghp_" + strings.Repeat("x", 36)
	seq := eng.LastSeq()
	for _, tc := range []struct {
		service                *api.Service
		bearer, actor, payload string
	}{
		{s, userToken, "", execution.RunToken},
		{open, "", "pat", execution.RunToken},
		{s, userToken, "", ghToken},
		{s, execution.RunToken, "", ghToken},
	} {
		rec := request(tc.service, "POST", runPath+"/submit", tc.bearer, fmt.Sprintf(`{"branch":%q}`, "example/"+tc.payload), tc.actor, "", 400)
		if strings.Contains(rec.Body.String(), tc.payload) || !strings.Contains(rec.Body.String(), "branch must not contain a credential") {
			t.Error("submit response did not safely explain the refusal")
		}
		if eng.LastSeq() != seq {
			t.Fatal("refused submit appended an event")
		}
	}
	executionBrief := request(s, "GET", runPath+"/brief", execution.RunToken, "", "", "", 200)
	if !strings.Contains(executionBrief.Body.String(), `"slice_id":"I3.1"`) || !strings.Contains(executionBrief.Body.String(), `"assigned_to":"example"`) {
		t.Errorf("execution brief: %s", executionBrief.Body.String())
	}
	briefs = append(briefs, executionBrief.Body.String())
	request(s, "GET", runPath+"/brief", token, "", "", "", 401)
	request(s, "GET", runPath+"/brief", other, "", "", "", 403)
	request(s, "POST", runPath+"/release", execution.RunToken, "", "", "", 200)
	request(s, "GET", runPath+"/brief", execution.RunToken, "", "", "", 401)

	request(s, "GET", "/v1/runs/R2/brief", other, "", "", "", 200)
	now = now.Add(cfg.Lease)
	request(s, "GET", "/v1/runs/R2/brief", other, "", "", "", 401)
	briefs = append(briefs, request(open, "GET", "/v1/runs/R2/brief", "", "", "", "", 200).Body.String())
	for _, body := range briefs {
		for _, secret := range []string{token, other, execution.RunToken} {
			if strings.Contains(body, secret) || strings.Contains(body, fmt.Sprintf("%x", sha256.Sum256([]byte(secret)))[:16]) {
				t.Fatal("brief contains a run token or its hash")
			}
		}
		if flow.HoldsRunToken(body) || strings.Contains(body, "token") || strings.Contains(body, "pat-id") {
			t.Fatalf("brief contains credential material: %s", body)
		}
	}
	rec := request(s, "POST", "/v1/runs/R2/heartbeat", other, "", "", "", 401)
	if !strings.Contains(rec.Body.String(), "lease has expired") {
		t.Error("expected explicit lease expiry")
	}
	events, err := st.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	found := false
	for _, ev := range events {
		if ev.Type == flow.EvHeartbeat {
			found = true
			if ev.Actor != "pat" || ev.Auth == nil || ev.Auth.RunToken != hash[:16] || ev.Auth.Issuer != issuer.URL || ev.Auth.Subject != "pat-id" {
				t.Error("heartbeat did not retain claimant attribution")
			}
		}
	}
	if !found {
		t.Error("missing heartbeat")
	}
	data, err := json.Marshal(events)
	feed := request(s, "GET", "/v1/events", userToken, "", "", "", 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{token, other, execution.RunToken, ghToken} {
		if strings.Contains(string(data), secret) || strings.Contains(feed.Body.String(), secret) {
			t.Fatal("event store or feed contains a raw token")
		}
	}
}

func TestRunTokenRetriesAfterCloseOrExpiry(t *testing.T) {
	for _, action := range []string{"submit", "heartbeat"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			st := store.NewMemory()
			now := time.Now()
			cfg := flow.DefaultConfig()
			eng, err := flow.NewEngine(ctx, cfg, st, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			must := func(res flow.Result, err error) flow.Result {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			must(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
			must(eng.StartPlan(ctx, "pat", "", "", "I1"))
			must(eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app", Approvers: []string{"rev"}}}, ""))
			must(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
			token := must(eng.Claim(ctx, "pat", "claim", "example", "", "")).RunToken
			svc := api.NewService()
			svc.Ready(eng, st)
			send := func(method, path, key, body string, want int) flow.Result {
				t.Helper()
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer "+token)
				r.Header.Set(api.HeaderRequestID, key)
				w := httptest.NewRecorder()
				svc.ServeHTTP(w, r)
				if w.Code != want {
					t.Fatalf("%s %s with request ID %q got %d, want %d", method, path, key, w.Code, want)
				}
				var res flow.Result
				if want == http.StatusOK {
					if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
						t.Fatal(err)
					}
				}
				return res
			}
			path, body := "/v1/runs/R1/"+action, `{"branch":"example/work"}`
			if action == "heartbeat" {
				body = `{"note":"working"}`
			}
			first := send("POST", path, "work", body, 200)
			if first.Duplicate || len(first.Events) != 1 {
				t.Fatal("expected a newly recorded command")
			}
			if action == "heartbeat" {
				now = now.Add(cfg.Lease)
			}
			before := eng.LastSeq()
			retry := send("POST", path, "work", body, 200)
			if !retry.Duplicate || len(retry.Events) != 1 || retry.Events[0].Seq != first.Events[0].Seq {
				t.Fatal("retry did not return the original command result")
			}
			send("POST", path, "new", body, 401)
			send("POST", path, "claim", body, 401)
			send("POST", "/v1/runs/R2/"+action, "work", body, 401)
			send("GET", "/v1/runs/R1", "work", "", 401)
			if eng.LastSeq() != before {
				t.Fatal("retry or rejected request wrote events")
			}
		})
	}
}

func TestReplacedRunTokenCannotReadTheBrief(t *testing.T) {
	ctx := t.Context()
	st := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(res flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	must(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
	must(eng.StartPlan(ctx, "pat", "", "", "I1"))
	must(eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}, ""))
	must(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	first := must(eng.Claim(ctx, "pat", "claim", "example", "", "")).RunToken
	replacement := must(eng.Claim(ctx, "pat", "claim", "example", "", "")).RunToken
	if replacement == "" || replacement == first {
		t.Fatal("claim replay did not replace the token")
	}
	svc := api.NewService()
	svc.Ready(eng, st)
	for _, tc := range []struct {
		token string
		want  int
	}{{first, http.StatusUnauthorized}, {replacement, http.StatusOK}} {
		r := httptest.NewRequest("GET", "/v1/runs/R1/brief", nil)
		r.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		svc.ServeHTTP(w, r)
		if w.Code != tc.want || strings.Contains(w.Body.String(), first) || strings.Contains(w.Body.String(), replacement) {
			t.Fatalf("brief with token got %d, want %d: %s", w.Code, tc.want, w.Body.String())
		}
	}
}

func TestAssignmentActorByteLimitAtAuthAndWrite(t *testing.T) {
	ctx := t.Context()
	st := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	actor := strings.Repeat("\u00e9", 128)
	if _, err := eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: actor}}); err != nil {
		t.Fatal(err)
	}
	issuer := oidctest.New(t)
	hosted := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
		Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
	}}})
	hosted.Ready(eng, st)
	send := func(h http.Handler, method, path, body, header, value string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set(header, value)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
		}
		return rec.Body.String()
	}
	path, body := "/v1/items/I1/assign", `{"runner":"platform"}`
	before := eng.LastSeq()
	for _, tc := range []struct {
		actor string
		want  int
	}{{actor, 200}, {actor + "x", 401}} {
		token := "Bearer " + oidctest.Sign(t, "RS256", "first", map[string]any{
			"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(),
			"sub": "pat-id", "preferred_username": tc.actor,
		})
		send(hosted, "GET", "/v1/whoami", "", "Authorization", token, tc.want)
		send(hosted, "POST", path, body, "Authorization", token, tc.want)
	}
	refusal := send(api.Handler(eng), "POST", path, body, api.HeaderActor, actor+"x", 400)
	if !strings.Contains(refusal, "assigner must") || eng.LastSeq() != before+1 {
		t.Fatal(refusal)
	}
	eng.View(func(s *flow.State) {
		if a := s.Items["I1"].Assignment; a == nil || a.By != actor {
			t.Fatalf("assignment: %+v", a)
		}
	})
}

func TestAssignmentHTTPAuthorizationAndReplay(t *testing.T) {
	for _, actor := range []string{"pat", "stream-owner", "operator"} {
		t.Run(actor, func(t *testing.T) {
			ctx := t.Context()
			var offset atomic.Int64
			cfg := operatedConfig()
			storage := store.NewMemory()
			engine, err := flow.NewEngine(ctx, cfg, storage, func() time.Time { return time.Now().Add(time.Duration(offset.Load())) })
			if err != nil {
				t.Fatal(err)
			}
			must := boardRequireResult(t)
			must(engine.AddOwner(ctx, "operator", "", "default", "stream-owner"))
			must(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{
				{Ref: "ACME-1", Title: "Export", Owner: "pat"}, {Ref: "ACME-2", Title: "Import", Owner: "pat"}, {Ref: "ACME-3", Title: "Report", Owner: "pat"},
			}))
			must(engine.RaiseFlag(ctx, "outsider", "flag", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskVerify, "Verify?", "outsider"))
			claim, err := engine.ClaimPlan(ctx, actor, "", "planner", "", "I2")
			must(claim, err)
			if claim.RunToken == "" {
				t.Fatal("missing run token")
			}
			service := api.NewService()
			service.Ready(engine, storage)
			server := httptest.NewServer(service)
			defer server.Close()
			allowed := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: actor}
			outsider := allowed
			outsider.Actor = "outsider"
			token := allowed
			token.Actor = ""
			token.Token = func(context.Context) (string, error) { return claim.RunToken, nil }
			const base = "/v1/items/I1/"
			assign := api.AssignRequest{Runner: "runner"}
			before := engine.LastSeq()
			wantItemWriteForbidden(t, engine, before, token.Post(ctx, base+"assign", "", assign, nil))
			wantItemWriteForbidden(t, engine, before, token.Post(ctx, base+"unassign", "", nil, nil))
			offset.Store(int64(cfg.Lease + time.Second))
			wantItemWriteForbidden(t, engine, before, outsider.Post(ctx, base+"unassign", "", nil, nil))
			for _, command := range []struct {
				route string
				body  any
			}{{"assign", assign}, {"unassign", nil}} {
				path := base + command.route
				before = engine.LastSeq()
				wantItemWriteForbidden(t, engine, before, outsider.Post(ctx, path, "", command.body, nil))
				wantItemWriteForbidden(t, engine, before, outsider.Post(ctx, path, "flag", command.body, nil))
				var first, retry flow.Result
				if err := allowed.Post(ctx, path, command.route, command.body, &first); err != nil || len(first.Events) != 1 {
					t.Fatal(first, err)
				}
				before = engine.LastSeq()
				wantItemWriteForbidden(t, engine, before, outsider.Post(ctx, path, command.route, command.body, &retry))
				if retry.Duplicate || len(retry.Events) != 0 {
					t.Fatal(retry)
				}
				if err := allowed.Post(ctx, path, command.route, command.body, &retry); err != nil || !retry.Duplicate || engine.LastSeq() != before {
					t.Fatal(retry, err)
				}
			}
			if err := allowed.Post(ctx, base+"assign", "", assign, nil); err != nil {
				t.Fatal(err)
			}
			must(engine.StartPlan(ctx, "pat", "", "", "I1"))
			must(engine.DropPlan(ctx, "pat", "", "I1"))
			claim, err = engine.ClaimPlan(ctx, actor, "", "planner", "", "I3")
			must(claim, err)
			before = engine.LastSeq()
			wantItemWriteForbidden(t, engine, before, outsider.Post(ctx, base+"unassign", "", nil, nil))
			wantItemWriteForbidden(t, engine, before, token.Post(ctx, base+"unassign", "", nil, nil))
			if err := allowed.Post(ctx, base+"unassign", "", nil, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAnonymousBoardAndLocalCalls(t *testing.T) {
	st := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: true})
	s.Ready(eng, st)
	for _, tt := range []struct {
		method, path, auth string
		status             int
	}{
		{"GET", "/v1/board", "", 200},
		{"HEAD", "/v1/events", "", 200},
		{"GET", "/v1/workstreams", "", 200},
		{"GET", "/v1/workstreams/default/publishers/example/batch", "", 401},
		{"POST", "/v1/workstreams", "", 401},
		{"GET", "/v1/board", "Bearer invalid", 401},
		{"GET", "/v1/board", "Basic invalid", 401},
	} {
		req := httptest.NewRequest(tt.method, tt.path, nil)
		if tt.auth != "" {
			req.Header.Set("Authorization", tt.auth)
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != tt.status {
			t.Errorf("%s %s: %d, want %d", tt.method, tt.path, rec.Code, tt.status)
		}
	}
	local := api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(s)}
	if err := local.Post(t.Context(), "/v1/workstreams", "", api.WorkstreamCreateRequest{Name: "example"}, nil); err != nil {
		t.Fatal(err)
	}
	events, err := st.Load(t.Context())
	if err != nil || len(events) != 2 || events[1].Type != flow.EvOwnerAdded || events[1].Actor != "pat" || events[1].Auth != nil {
		t.Fatalf("local attribution: %+v, %v", events, err)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer invalid")
	req.Header.Set(api.HeaderActor, "pat")
	rec := httptest.NewRecorder()
	api.Handler(eng).ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "{\"actor\":\"pat\",\"issuer\":\"\",\"subject\":\"\",\"operator\":false,\"can_create_workstream\":false,\"authenticated\":false}\n" {
		t.Fatalf("auth off: %d %s", rec.Code, rec.Body.String())
	}
}

func TestADOEmailOwnerOIDCPlanApproval(t *testing.T) {
	for _, ownerClaim := range []string{"pat.lee@example.com", "Pat.Lee@EXAMPLE.COM"} {
		t.Run(ownerClaim, func(t *testing.T) {
			ctx := t.Context()
			st := store.NewMemory()
			eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), st, nil)
			if err != nil {
				t.Fatal(err)
			}
			issuer := oidctest.New(t)
			svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
				Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome",
				Mapping: oidc.Mapping{Claim: "email", RequireEmailVerified: true},
			}}})
			svc.Ready(eng, st)
			server := httptest.NewServer(svc)
			defer server.Close()
			token := func(email string) string {
				return oidctest.Sign(t, "RS256", "first", map[string]any{
					"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(),
					"sub": email + "-id", "email": email, "email_verified": true,
				})
			}
			bearer := token(ownerClaim)
			client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Token: func(context.Context) (string, error) { return bearer, nil }}
			post := func(path string, body, result any) {
				t.Helper()
				if err := client.Post(ctx, path, "", body, result); err != nil {
					t.Fatal(err)
				}
			}
			work, err := ado.ParseWorkItems([]byte(`{"count":1,"value":[{"id":12,"fields":{"System.Title":"Export","System.State":"New","System.AssignedTo":{"uniqueName":"Pat.Lee@example.com"}}}]}`))
			if err != nil {
				t.Fatal(err)
			}
			backlog, err := ado.Backlog(work, "", []string{"New"}, "", "", "pat.lee@example.com")
			if err != nil {
				t.Fatal(err)
			}
			post("/v1/backlog/sync", api.BacklogRequest{Items: backlog.Items}, nil)
			eng.View(func(s *flow.State) {
				if it := s.ItemView("I1"); it.Owner != "pat.lee@example.com" {
					t.Fatal(it)
				}
			})
			var claim flow.Result
			post("/v1/plan/claims", api.PlanClaimRequest{RunnerID: "laptop", ItemID: "I1"}, &claim)
			if claim.RunToken == "" {
				t.Fatal("missing run token")
			}
			bearer = claim.RunToken
			post("/v1/runs/R1/propose", api.RunProposeRequest{ItemID: "I1", Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}}, nil)
			eng.View(func(s *flow.State) {
				if it := s.ItemView("I1"); it.Status != flow.ItemPlanning || it.ProposalRun != "R1" || it.ProposalFlag == "" || it.PlanApprovedBy != "" {
					t.Fatal(it)
				}
			})
			bearer = token("other@example.com")
			before := eng.LastSeq()
			var status *api.StatusError
			err = client.Post(ctx, "/v1/items/I1/plan/approve", "", api.ApproveRequest{}, nil)
			if !errors.As(err, &status) || status.Code != http.StatusConflict || eng.LastSeq() != before {
				t.Fatal("non-owner approval", err)
			}
			bearer = token(ownerClaim)
			post("/v1/items/I1/plan/approve", api.ApproveRequest{}, nil)
			eng.View(func(s *flow.State) {
				if it := s.ItemView("I1"); it.PlanApprovedBy != "pat.lee@example.com" || it.Status != flow.ItemExecuting {
					t.Fatal(it)
				}
			})

		})
	}
}
