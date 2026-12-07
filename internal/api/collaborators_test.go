package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestCollaboratorHTTP(t *testing.T) {
	for _, signIn := range []bool{false, true} {
		t.Run(map[bool]string{false: "auth off", true: "sign in"}[signIn], func(t *testing.T) {
			cfg := flow.DefaultConfig()
			cfg.SignIn = signIn
			cfg.Operators = []string{"ops"}
			cfg.SafeIdentity = func(actor string) bool { return !strings.Contains(actor, "opaque-example") }
			storage := store.NewMemory()
			eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			must := func(result flow.Result, err error) flow.Result {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			must(eng.CreateWorkstream(t.Context(), "pat", "", "team", flow.PartialLimits{}))
			must(eng.CreateWorkstream(t.Context(), "lee", "", "other", flow.PartialLimits{}))
			must(eng.SyncBacklog(t.Context(), "pat", "", "team", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
			claim := must(eng.ClaimPlan(t.Context(), "pat", "", "runner", "team", "I1"))
			opts := api.AuthOptions{}
			tokens := map[string]string{}
			if signIn {
				issuer := oidctest.New(t)
				opts.Authenticator = oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}}
				opts.AnonymousReads = true
				for _, actor := range []string{"pat", "ops", "sam", "lee", "reader"} {
					tokens[actor] = oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": actor + "-id", "preferred_username": actor})
				}
			}
			svc := api.NewService(opts)
			svc.Ready(eng, storage)
			do := func(method, path, actor, key, body, token string, want int) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set(api.HeaderActor, actor)
				if key != "" {
					req.Header.Set(api.HeaderRequestID, key)
				}
				if token == "" {
					token = tokens[actor]
				}
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				rec := httptest.NewRecorder()
				svc.ServeHTTP(rec, req)
				if rec.Code != want {
					t.Fatalf("%s %s as %s: %d != %d: %s", method, path, actor, rec.Code, want, rec.Body)
				}
				return rec
			}
			const base = "/v1/workstreams/team/collaborators"
			do("POST", base+"/add", "pat", "add", `{"actor":"sam"}`, "", 200)
			before := eng.LastSeq()
			replay := do("POST", base+"/add", "pat", "add", `{"actor":"sam"}`, "", 200)
			var result flow.Result
			if err := json.Unmarshal(replay.Body.Bytes(), &result); err != nil || !result.Duplicate {
				t.Fatal(result, err)
			}
			for _, test := range []struct {
				path, actor, key, body string
				want                   int
			}{
				{base + "/remove", "pat", "add", `{"actor":"sam"}`, 409},
				{base + "/add", "pat", "add", `{"actor":"lee"}`, 409},
				{"/v1/workstreams/other/collaborators/add", "ops", "add", `{"actor":"sam"}`, 403},
				{base + "/add", "ops", "add", `{"actor":"sam"}`, 409},
				{base + "/add", "lee", "", `{"actor":"sam"}`, 403},
				{base + "/remove", "sam", "", `{"actor":"sam"}`, 403},
				{base + "/add", "reader", "", `{"actor":" bad"}`, 403},
				{base + "/add", "pat", "", `{"actor":"person-opaque-example"}`, 400},
				{base + "/remove", "pat", "", `{"actor":"person-opaque-example"}`, 400},
				{base + "/add", "pat", "", `{"actor":false}`, 400},
				{base + "/add", "pat", "", `{"actor":"sam","unexpected":true}`, 400},
			} {
				rec := do("POST", test.path, test.actor, test.key, test.body, "", test.want)
				if strings.Contains(rec.Body.String(), "opaque-example") {
					t.Fatal("identity leaked")
				}
			}
			do("POST", base+"/add", "pat", "", `{"actor":"lee"}`, claim.RunToken, 403)
			if eng.LastSeq() != before {
				t.Fatal("refusal wrote events")
			}
			read := func(want []string) {
				t.Helper()
				var active api.CollaboratorsResponse
				rec := do("GET", base, "reader", "", "", "", 200)
				if err := json.Unmarshal(rec.Body.Bytes(), &active); err != nil || !reflect.DeepEqual(active.Collaborators, want) {
					t.Fatal(active, err)
				}
				for _, actor := range []string{"reader", ""} {
					var views []flow.WorkstreamView
					rec = do("GET", "/v1/workstreams", actor, "", "", "", 200)
					if err := json.Unmarshal(rec.Body.Bytes(), &views); err != nil {
						t.Fatal(err)
					}
					for _, view := range views {
						if view.Name == "team" && !reflect.DeepEqual(view.Collaborators, want) {
							t.Fatal(view.Collaborators, want)
						}
					}
					var board api.Board
					rec = do("GET", "/v1/board", actor, "", "", "", 200)
					if err := json.Unmarshal(rec.Body.Bytes(), &board); err != nil {
						t.Fatal(err)
					}
					for _, view := range board.Workstreams {
						if view.Name == "team" && !reflect.DeepEqual(view.Collaborators, want) {
							t.Fatal(view.Collaborators, want)
						}
					}
				}
			}
			read([]string{"sam"})
			if signIn {
				do("GET", base, "", "", "", "", 401)
			}
			do("GET", "/v1/workstreams/missing/collaborators", "reader", "", "", "", 404)
			must(eng.SetRunAs(t.Context(), "lee", "", "other", "sam"))
			read([]string{})
			do("POST", base+"/add", "pat", "", `{"actor":"sam"}`, "", 400)
			do("POST", base+"/remove", "pat", "remove", `{"actor":"sam"}`, "", 200)
			must(eng.SetRunAs(t.Context(), "lee", "", "other", ""))
			do("POST", base+"/add", "ops", "", `{"actor":"sam"}`, "", 200)
			cfg.ServiceActors = map[string]bool{"sam": true}
			eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			svc.Ready(eng, storage)
			read([]string{})
			do("POST", base+"/add", "ops", "", `{"actor":"sam"}`, "", 400)
			do("POST", base+"/remove", "ops", "", `{"actor":"sam"}`, "", 200)
			read([]string{})
		})
	}
}

func TestCreationPolicyHTTP(t *testing.T) {
	for _, policy := range []string{"", "anyone", "operators"} {
		cfg := flow.DefaultConfig()
		cfg.Operators = []string{"ops"}
		cfg.WorkstreamCreation = policy
		eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
		if err != nil {
			t.Fatal(err)
		}
		handler := api.Handler(eng)
		for _, actor := range []string{"pat", "ops"} {
			before := eng.LastSeq()
			req := httptest.NewRequest(http.MethodPost, "/v1/workstreams", strings.NewReader(`{"name":"`+actor+`"}`))
			req.Header.Set(api.HeaderActor, actor)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			want := 200
			if policy == "operators" && actor == "pat" {
				want = 403
				if eng.LastSeq() != before {
					t.Fatal("denial wrote")
				}
			}
			if rec.Code != want {
				t.Fatal(rec.Code, rec.Body)
			}
		}
	}
}
