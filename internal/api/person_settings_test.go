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

func TestPersonalSlackSettingsAuthAndReplay(t *testing.T) {
	ctx := t.Context()
	st := store.NewMemory()
	newEngine := func() *flow.Engine {
		t.Helper()
		eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		return eng
	}
	eng := newEngine()
	if _, err := eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}); err != nil {
		t.Fatal(err)
	}
	claim, err := eng.ClaimPlan(ctx, "pat", "", "laptop", "", "I1")
	if err != nil || claim.RunToken == "" {
		t.Fatal("missing run grant", err)
	}
	issuer := oidctest.New(t)
	token := func(actor, subject string) string {
		return oidctest.Sign(t, "RS256", "first", map[string]any{
			"iss": issuer.URL, "aud": "metronome", "sub": subject, "preferred_username": actor, "exp": time.Now().Add(time.Hour).Unix(),
		})
	}
	pat, sam := token("pat", "pat-subject"), token("sam", "sam-subject")
	service := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
		Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
	}}})
	service.Ready(eng, st)
	const read, write = "/v1/me/settings", "/v1/me/settings/notify-slack"
	check := func(handler http.Handler, method, path, bearer, actor, key, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if actor != "" {
			req.Header.Set(api.HeaderActor, actor)
		}
		if key != "" {
			req.Header.Set(api.HeaderRequestID, key)
		}
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != want || want != 400 && res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: %d want %d, headers %v, response %s", method, path, res.Code, want, res.Header(), res.Body)
		}
		return res
	}
	for _, route := range []struct{ method, path, body string }{{"GET", read, ""}, {"POST", write, `{"mode":"off"}`}} {
		check(service, route.method, route.path, "", "pat", "", route.body, 401)
		check(service, route.method, route.path, "invalid", "pat", "", route.body, 401)
		check(service, route.method, route.path, claim.RunToken, "pat", "", route.body, 403)
		check(service, route.method, route.path, pat, "sam", "", route.body, 403)
		check(service, route.method, route.path+"?person=sam", pat, "", "", route.body, 403)
		check(api.Handler(eng), route.method, route.path, "", "pat", "", route.body, 403)
		local := api.Client{BaseURL: "http://127.0.0.1", Actor: "pat", HTTP: api.LocalHTTP(service), Token: func(context.Context) (string, error) { return pat, nil }}
		if route.method == "GET" {
			err = local.Get(ctx, route.path, nil)
		} else {
			err = local.Post(ctx, route.path, "", flow.SlackPreference{Mode: "off"}, nil)
		}
		if flow.CodeOf(err) != flow.CodeForbidden {
			t.Fatalf("trusted local %s: %v", route.method, err)
		}
		for _, handler := range []http.Handler{api.Handler(eng), service} {
			for _, values := range [][]string{{"slack-ask:receipt"}, {"normal", "slack-ask:receipt"}, {"normal, slack-ask:receipt"}} {
				req := httptest.NewRequest(route.method, route.path, nil)
				for _, value := range values {
					req.Header.Add(api.HeaderRequestID, value)
				}
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, req)
				if res.Code != 400 || !strings.Contains(res.Body.String(), "reserved idempotency key") {
					t.Fatalf("reserved request ID accepted: %d %s", res.Code, res.Body)
				}
			}
		}
	}
	mode := func(bearer, want string) {
		t.Helper()
		res := check(service, "GET", read, bearer, "", "", "", 200)
		var settings flow.PersonSettings
		if err := json.Unmarshal(res.Body.Bytes(), &settings); err != nil || settings.NotifySlack.Mode != want {
			t.Fatalf("wanted mode %s: %s (%v)", want, res.Body, err)
		}
	}
	mode(pat, "each")
	for _, body := range []string{"", `{}`, `{"mode":"digest"}`, `{"mode":"weekly"}`, `{"mode":"off","every":"1h"}`, `{"mode":1}`} {
		check(service, "POST", write, pat, "", "", body, 400)
	}
	check(service, "POST", write, pat, "", "", `{"mode":"off","person":"sam"}`, 403)
	check(service, "POST", write, pat, "", "settings-change", `{"mode":"off"}`, 200)
	service.Ready(newEngine(), st)
	mode(pat, "off")
	mode(sam, "each")
	res := check(service, "POST", write, pat, "", "settings-change", `{"mode":"off"}`, 200)
	var result flow.Result
	if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil || !result.Duplicate {
		t.Fatalf("expected idempotent replay: %s (%v)", res.Body, err)
	}
	check(service, "POST", write, pat, "", "settings-change", `{"mode":"each"}`, 409)
	check(service, "POST", write, sam, "", "settings-change", `{"mode":"off"}`, 409)
	otherPat := token("pat", "another-subject")
	mode(otherPat, "off")
	check(service, "POST", write, otherPat, "", "settings-change", `{"mode":"off"}`, 409)
	check(service, "POST", "/v1/tick", sam, "", "settings-change", `{}`, 409)
	res = check(service, "GET", "/v1/events", sam, "", "", "", 200)
	if strings.Contains(res.Body.String(), `"mode":"off"`) {
		t.Fatal("another person could see the preference in the event feed")
	}
}
