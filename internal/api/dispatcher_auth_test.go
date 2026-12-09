package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestDispatcherDefinitionAuthorization(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	config := flow.DefaultConfig()
	config.Operators = []string{"operator"}
	registry, err := (instance.Config{Commands: []instance.RegisteredCommand{
		{Name: "worker", Kind: "dispatch", Command: []string{"true"}},
	}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	config.Loops = registry
	eng, err := flow.NewEngine(ctx, config, storage, time.Now)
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
	must(eng.SeedOwners(ctx, "operator", map[string][]string{"default": {"owner"}}))
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "build", "worker", "runner"
	must(eng.AddDispatcher(ctx, "owner", "", "default", spec))
	must(eng.SyncBacklog(ctx, "owner", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}))
	claim := must(eng.ClaimPlan(ctx, "owner", "", "runner", "default", "I1"))
	service := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{
		"owner-login": "owner", "operator-login": "operator", "reader-login": "reader",
	}})
	service.Ready(eng, storage)
	request := func(method, path, token, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		service.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s as %s: got %d, want %d: %s", method, path, token, res.Code, want, res.Body)
		}
		return res.Body.String()
	}
	const collection = "/v1/workstreams/default/dispatchers"
	add := `{"name":"deploy","command":"worker","runner":"runner"}`
	for _, user := range []string{"reader-login", claim.RunToken} {
		before := eng.LastSeq()
		request(http.MethodPost, collection, user, add, http.StatusForbidden)
		request(http.MethodPost, collection+"/build", user, `{"concurrency":2}`, http.StatusForbidden)
		request(http.MethodPost, collection+"/build/remove", user, `{}`, http.StatusForbidden)
		if eng.LastSeq() != before {
			t.Fatalf("%s changed a dispatcher", user)
		}
	}
	if body := request(http.MethodGet, collection, claim.RunToken, "", http.StatusForbidden); !strings.Contains(body, "a run token can only") {
		t.Fatal(body)
	}
	request(http.MethodGet, collection, "reader-login", "", http.StatusOK)
	for _, user := range []string{"owner-login", "operator-login"} {
		request(http.MethodPost, collection, user, add, http.StatusOK)
		request(http.MethodPost, collection+"/deploy", user, `{"concurrency":2}`, http.StatusOK)
		request(http.MethodPost, collection+"/deploy/remove", user, `{}`, http.StatusOK)
	}
	request(http.MethodPost, collection, "owner-login", `{"name":"deploy","command":"missing","runner":"runner"}`, http.StatusBadRequest)
	request(http.MethodPost, collection, "owner-login", `{"name":"deploy","command":["sh","-c","true"],"runner":"runner"}`, http.StatusBadRequest)
}
