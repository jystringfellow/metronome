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
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestDispatcherPauseAuthorization(t *testing.T) {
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
	request := func(method, path, token string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		service.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, res.Code, want, res.Body)
		}
		return res
	}
	const collection = "/v1/workstreams/default/dispatchers"
	const path = collection + "/build"
	for _, user := range []string{"owner-login", "operator-login", "reader-login", claim.RunToken} {
		wantWrite, wantRead := http.StatusOK, http.StatusOK
		if user == "reader-login" || user == claim.RunToken {
			wantWrite = http.StatusForbidden
		}
		if user == claim.RunToken {
			wantRead = http.StatusForbidden
		}
		request(http.MethodPost, path+"/pause", user, wantWrite)
		response := request(http.MethodGet, path+"/status", user, wantRead)
		if wantRead == http.StatusOK {
			var status flow.DispatcherStatus
			if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil || status.Paused != (wantWrite == http.StatusOK) || status.Drained != status.Paused || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected status: %s, %v", response.Body, err)
			}
		}
		if wantWrite == http.StatusOK {
			list := request(http.MethodGet, collection, "reader-login", http.StatusOK)
			var views []api.DispatcherView
			if err := json.Unmarshal(list.Body.Bytes(), &views); err != nil || len(views) != 1 || !views[0].Paused {
				t.Fatalf("unexpected dispatcher list: %s, %v", list.Body, err)
			}
		}
		request(http.MethodPost, path+"/resume", user, wantWrite)
	}
	request(http.MethodGet, collection+"/missing/status", "reader-login", http.StatusNotFound)
	request(http.MethodPost, collection+"/missing/pause", "owner-login", http.StatusNotFound)
	request(http.MethodPost, collection+"/missing/resume", "owner-login", http.StatusNotFound)
}
