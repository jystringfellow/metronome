package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
)

type ruleAuthenticator map[string]string

func (a ruleAuthenticator) Authenticate(_ context.Context, token string) (oidc.Identity, error) {
	if actor := a[token]; actor != "" {
		return oidc.Identity{Actor: actor, Issuer: "https://example.com", Subject: token}, nil
	}
	return oidc.Identity{}, fmt.Errorf("unrecognized identity")
}

func TestRuleRoutesAndRequestIDs(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	now := time.Now()
	eng, err := flow.NewEngine(ctx, cfg, storage, func() time.Time { return now })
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
	must(eng.SeedOwners(ctx, "instance", map[string][]string{"default": {"owner"}}))
	must(eng.CreateWorkstream(ctx, "owner", "", "other", flow.PartialLimits{}))
	must(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
	claim := must(eng.ClaimPlan(flow.WithAuth(ctx, "https://example.com", "pat-login"), "pat", "", "example", "default", "I1"))
	if claim.RunToken == "" {
		t.Fatal("expected run token")
	}
	auth := ruleAuthenticator{"pat-login": "pat", "pat-secondary": "pat", "sam-login": "sam", "owner-login": "owner", "operator-login": "operator"}
	service := api.NewService(api.AuthOptions{Authenticator: auth, AnonymousReads: true})
	service.Ready(eng, storage)
	noAuth := api.NewService()
	noAuth.Ready(eng, storage)
	request := func(handler http.Handler, method, path, token, actor, id, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if actor != "" {
			req.Header.Set(api.HeaderActor, actor)
		}
		req.Header.Set(api.HeaderRequestID, id)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s (%s): got %d, want %d: %s", method, path, id, res.Code, status, res.Body)
		}
		return res
	}
	const path = "/v1/workstreams/default/rules"
	const remove = path + "/N1/remove"
	const share = path + "/N1/share"
	const unshare = path + "/N1/unshare"
	const copyRule = path + "/N1/copy"
	const shared = path + "?shared=1"
	const spec = `{"trigger":"item_done"}`
	for _, route := range []struct{ method, path, body string }{
		{"POST", path, spec}, {"GET", path, ""}, {"POST", remove, ""}, {"GET", shared, ""},
		{"POST", share, ""}, {"POST", unshare, ""}, {"POST", copyRule, ""},
	} {
		request(noAuth, route.method, route.path, "", "pat", "", route.body, 403)
		request(service, route.method, route.path, "", "pat", "", route.body, 401)
		request(service, route.method, route.path, "", "", "", route.body, 401)
		request(service, route.method, route.path, claim.RunToken, "", "", route.body, 403)
	}
	post := func(path, token, id, body string, status int) *httptest.ResponseRecorder {
		return request(service, "POST", path, token, "", id, body, status)
	}
	post(path, "pat-login", "", `{"trigger":"unknown"}`, 400)
	post(path, "pat-login", "", `{"trigger":"item_done","target":"example"}`, 400)
	post(path, "pat-login", "", `{"trigger":"item_done"} {}`, 400)
	post(path, "pat-login", "", `{"copied_from":"N1"}`, 400)
	post(path, "pat-login", "add-rule", spec, 200)
	post(path, "pat-login", "", spec, 409)
	for _, token := range []string{"sam-login", "owner-login", "operator-login"} {
		post(remove, token, "", "", 403)
		post(share, token, "", "", 403)
		post(unshare, token, "", "", 403)
	}
	get := func(path, token string) *httptest.ResponseRecorder {
		return request(service, "GET", path, token, "", "", "", 200)
	}
	var own []flow.Rule
	response := get(path, "pat-login")
	if err := json.Unmarshal(response.Body.Bytes(), &own); err != nil || len(own) != 1 || own[0].Owner != "pat" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(response.Body, err)
	}
	if body := strings.TrimSpace(get(path, "sam-login").Body.String()); body != "[]" {
		t.Fatal(body)
	}
	request(service, "GET", path+"?all=1", "sam-login", "", "", "", 400)
	if body := strings.TrimSpace(get(shared, "sam-login").Body.String()); body != "[]" {
		t.Fatal(body)
	}
	post(copyRule, "sam-login", "", "", 404)
	post(share, "pat-login", "share-rule", "", 200)
	seq := eng.LastSeq()
	post(share, "pat-login", "no-op-share", "", 200)
	if eng.LastSeq() != seq {
		t.Fatal("repeated share wrote an event")
	}
	post(copyRule, "pat-login", "add-rule", "", 403)
	post(copyRule, "pat-login", "", "", 409)
	post("/v1/workstreams/other/rules/N1/copy", "sam-login", "", "", 404)
	var copied, retried flow.Result
	response = post(copyRule, "sam-login", "copy-rule", "", 200)
	if err := json.Unmarshal(response.Body.Bytes(), &copied); err != nil || len(copied.Events) != 1 {
		t.Fatal(response.Body, err)
	}
	post(path, "sam-login", "copy-rule", spec, 403)
	post(path+"/N2/copy", "sam-login", "copy-rule", "", 403)
	post(copyRule, "sam-login", "", "", 409)
	response = post(copyRule, "sam-login", "copy-rule", "", 200)
	if err := json.Unmarshal(response.Body.Bytes(), &retried); err != nil || !retried.Duplicate || !reflect.DeepEqual(copied.Events, retried.Events) {
		t.Fatal(response.Body, err)
	}
	if body := strings.TrimSpace(get(shared, "sam-login").Body.String()); body != `[{"id":"N1","owner":"pat","trigger":"item_done","approver_only":false,"copy_count":1}]` {
		t.Fatal(body)
	}
	for _, route := range []string{remove, unshare, copyRule} {
		post(route, "pat-login", "share-rule", "", 403)
	}
	post(unshare, "pat-login", "no-op-share", "", 200)
	post(share, "pat-login", "", "", 200)
	post(unshare, "pat-login", "unshare-rule", "", 200)
	seq = eng.LastSeq()
	post(unshare, "pat-login", "", "", 200)
	if eng.LastSeq() != seq {
		t.Fatal("repeated unshare wrote an event")
	}
	post(copyRule, "operator-login", "", "", 404)
	post(copyRule, "sam-login", "copy-rule", "", 200)
	for _, token := range []string{"sam-login", "pat-secondary"} {
		post(path, token, "add-rule", spec, 403)
	}
	post("/v1/workstreams/other/rules", "pat-login", "add-rule", spec, 403)
	post(remove, "pat-login", "add-rule", "", 403)
	for _, id := range []string{"add-rule", "share-rule", "unshare-rule", "copy-rule"} {
		post("/v1/tick", "pat-login", id, "", 403)
		post("/v1/workstreams/default/limits", "operator-login", id, `{"ready":30}`, 403)
		post("/v1/runs/R1/heartbeat", "pat-login", id, `{"note":"example"}`, 403)
		post("/v1/runs/R1/heartbeat", claim.RunToken, id, `{"note":"example"}`, 403)
	}
	post("/v1/runs/R1/heartbeat", claim.RunToken, "ordinary", `{"note":"example"}`, 200)
	post("/v1/workstreams/default/limits", "operator-login", "management", `{"ready":30}`, 200)
	post(path, "pat-login", "ordinary", spec, 403)
	post(path, "pat-login", "management", spec, 403)
	var replay flow.Result
	response = post(path, "pat-login", "add-rule", spec, 200)
	if err := json.Unmarshal(response.Body.Bytes(), &replay); err != nil || !replay.Duplicate {
		t.Fatal(response.Body, err)
	}
	now = now.Add(24 * time.Hour)
	response = post("/v1/tick", "pat-login", "tick", "", 200)
	if err := json.Unmarshal(response.Body.Bytes(), &replay); err != nil || len(replay.Events) == 0 {
		t.Fatal("expected tick to emit events", response.Body, err)
	}
	post("/v1/workstreams/default/limits", "operator-login", "tick", `{"ready":30}`, 403)
	post("/v1/runs/R1/heartbeat", "pat-login", "tick", `{"note":"example"}`, 403)
	for _, route := range []string{share, unshare, copyRule} {
		for _, id := range []string{"ordinary", "management", "tick"} {
			post(route, "pat-login", id, "", 403)
		}
	}
	post(remove, "pat-login", "remove-rule", "", 200)
	post(copyRule, "operator-login", "", "", 404)
	post(remove, "pat-login", "noop", "", 200)
	post(path, "pat-login", "noop", spec, 200)
	for _, suffix := range []string{"/batch", "/record"} {
		post("/v1/workstreams/default/notify/rules"+suffix, "operator-login", "", `{}`, 403)
	}
}

func TestTickRequestIDFencesRuleCommands(t *testing.T) {
	for _, scenario := range []struct {
		name, operation, actor string
		expireRun, shared      bool
	}{
		{"empty tick before share", "share", "pat", false, false},
		{"eventful tick before share", "share", "pat", true, false},
		{"eventful tick before unshare", "unshare", "pat", true, true},
		{"eventful tick before copy", "copy", "sam", true, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			pat := flow.WithAuth(ctx, "https://example.com", "pat-login")
			now := time.Now()
			storage := store.NewMemory()
			cfg := flow.DefaultConfig()
			eng, err := flow.NewEngine(ctx, cfg, storage, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			must := func(_ flow.Result, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(eng.AddRule(pat, "pat", "", "default", flow.RuleSpec{Trigger: flow.EvFlagRaised}))
			if scenario.shared {
				must(eng.ShareRule(pat, "pat", "", "default", "N1"))
			}
			if scenario.expireRun {
				must(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EXAMPLE-1", Title: "Example", Owner: "pat"}}))
				must(eng.ClaimPlan(pat, "pat", "", "example", "default", "I1"))
				now = now.Add(24 * time.Hour)
			}
			service := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{"pat-login": "pat", "sam-login": "sam"}})
			service.Ready(eng, storage)
			post := func(path, actor string, status int) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest("POST", path, nil)
				req.Header.Set("Authorization", "Bearer "+actor+"-login")
				req.Header.Set(api.HeaderRequestID, "tick-key")
				res := httptest.NewRecorder()
				service.ServeHTTP(res, req)
				if res.Code != status {
					t.Fatalf("POST %s: got %d, want %d: %s", path, res.Code, status, res.Body)
				}
				return res
			}
			tick := post("/v1/tick", "pat", 200)
			var result flow.Result
			if err := json.Unmarshal(tick.Body.Bytes(), &result); err != nil {
				t.Fatal(tick.Body, err)
			}
			if (len(result.Events) != 0) != scenario.expireRun || (scenario.expireRun && result.Events[0].Type != flow.EvRunClosed) {
				t.Fatal(tick.Body)
			}
			before := eng.LastSeq()
			post("/v1/workstreams/default/rules/N1/"+scenario.operation, scenario.actor, 403)
			post("/v1/tick", "pat", 200)
			if eng.LastSeq() != before {
				t.Fatal("rule refusal or empty tick retry wrote events")
			}
		})
	}
}

func TestRuleRouteWorkstreamLimit(t *testing.T) {
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 500; index++ {
		person := fmt.Sprintf("example-%d", index)
		ctx := flow.WithAuth(t.Context(), "https://example.com", person)
		if _, err := eng.AddRule(ctx, person, "", "default", flow.RuleSpec{Trigger: "item_done"}); err != nil {
			t.Fatal(err)
		}
	}
	service := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{"pat-login": "pat"}})
	service.Ready(eng, storage)
	req := httptest.NewRequest("POST", "/v1/workstreams/default/rules", strings.NewReader(`{"trigger":"item_done"}`))
	req.Header.Set("Authorization", "Bearer pat-login")
	res := httptest.NewRecorder()
	service.ServeHTTP(res, req)
	if res.Code != 409 {
		t.Fatal(res.Code, res.Body)
	}
}
