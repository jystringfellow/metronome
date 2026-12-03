package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	const spec = `{"trigger":"item_done"}`
	for _, route := range []struct{ method, path, body string }{{"POST", path, spec}, {"GET", path, ""}, {"POST", remove, ""}} {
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
	post(path, "pat-login", "add-rule", spec, 200)
	post(path, "pat-login", "", spec, 409)
	for _, token := range []string{"sam-login", "owner-login", "operator-login"} {
		post(remove, token, "", "", 403)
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
	if body := get(path+"?all=1", "sam-login").Body.String(); !strings.Contains(body, `"owner":"pat"`) || strings.Contains(body, `"pending"`) {
		t.Fatal(body)
	}
	post(path, "sam-login", "copy-rule", `{"copied_from":"N1"}`, 200)
	post(path, "sam-login", "copy-rule", `{"copied_from":"N2"}`, 403)
	post("/v1/workstreams/other/rules", "sam-login", "", `{"copied_from":"N1"}`, 404)
	for _, token := range []string{"sam-login", "pat-secondary"} {
		post(path, token, "add-rule", spec, 403)
	}
	post("/v1/workstreams/other/rules", "pat-login", "add-rule", spec, 403)
	post(remove, "pat-login", "add-rule", "", 403)
	post("/v1/tick", "pat-login", "add-rule", "", 403)
	post("/v1/workstreams/default/limits", "operator-login", "add-rule", `{"ready":30}`, 403)
	post("/v1/runs/R1/heartbeat", "pat-login", "add-rule", `{"note":"example"}`, 403)
	post("/v1/runs/R1/heartbeat", claim.RunToken, "add-rule", `{"note":"example"}`, 403)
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
	response = post("/v1/tick", "pat-login", "unbound", "", 200)
	if err := json.Unmarshal(response.Body.Bytes(), &replay); err != nil || len(replay.Events) == 0 {
		t.Fatal("expected tick to emit events", response.Body, err)
	}
	post(remove, "pat-login", "unbound", "", 200)
	post(remove, "pat-login", "noop", "", 200)
	post(path, "pat-login", "noop", spec, 200)
	for _, suffix := range []string{"/batch", "/record"} {
		post("/v1/workstreams/default/notify/rules"+suffix, "operator-login", "", `{}`, 403)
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
