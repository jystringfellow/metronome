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

func TestStoredPublisherRoutes(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	config := flow.DefaultConfig()
	config.Operators = []string{"operator"}
	registry, err := (instance.Config{
		Commands: []instance.RegisteredCommand{
			{Name: "chat", Kind: "publish", Command: []string{"true"}, GitHubOwner: "example"},
			{Name: "worker", Kind: "dispatch", Command: []string{"true"}},
		},
		Workstreams: []instance.Workstream{{Name: "default", Publish: []instance.Publisher{{Name: "board", Command: instance.Command{Schedule: instance.Schedule{Every: "1m"}, Command: []string{"true"}}}}}},
	}).LoopPolicy(nil)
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
	list := func() []flow.StoredPublisher {
		t.Helper()
		var views []flow.StoredPublisher
		if err := json.Unmarshal([]byte(request(http.MethodGet, publisherCollection(), "reader-login", "", http.StatusOK)), &views); err != nil {
			t.Fatal(err)
		}
		return views
	}
	add := `{"name":"chat","command":"chat","every":"1m","github_owner":"example"}`
	writes := []struct{ path, body string }{
		{publisherCollection(), add}, {publisherCollection() + "/chat", `{"batch":5}`}, {publisherCollection() + "/chat/pause", `{}`},
		{publisherCollection() + "/chat/resume", `{}`}, {publisherCollection() + "/chat/remove", `{}`},
	}
	for _, user := range []string{"reader-login", claim.RunToken} {
		before := eng.LastSeq()
		for _, write := range writes {
			body := request(http.MethodPost, write.path, user, write.body, http.StatusForbidden)
			if user == claim.RunToken && strings.Contains(body, claim.RunToken) {
				t.Fatal("run token echoed")
			}
		}
		if eng.LastSeq() != before {
			t.Fatalf("%s changed a publisher", user)
		}
	}
	if body := request(http.MethodGet, publisherCollection(), claim.RunToken, "", http.StatusForbidden); !strings.Contains(body, "a run token can only") {
		t.Fatal(body)
	}
	if views := list(); len(views) != 0 {
		t.Fatalf("file publishers listed as stored: %+v", views)
	}
	for _, user := range []string{"owner-login", "operator-login"} {
		request(http.MethodPost, publisherCollection(), user, add, http.StatusOK)
		views := list()
		if len(views) != 1 || views[0].Name != "chat" || views[0].Command != "chat" || views[0].Every != "1m" || views[0].Batch != flow.DefaultPublisherBatch ||
			views[0].GitHubOwner != "example" || views[0].Paused || views[0].Revision == 0 {
			t.Fatalf("added publisher: %+v", views)
		}
		request(http.MethodPost, publisherCollection()+"/chat", user, `{"batch":5}`, http.StatusOK)
		request(http.MethodPost, publisherCollection()+"/chat/pause", user, `{}`, http.StatusOK)
		if views := list(); len(views) != 1 || views[0].Batch != 5 || !views[0].Paused {
			t.Fatalf("changed publisher: %+v", views)
		}
		request(http.MethodPost, publisherCollection()+"/chat/resume", user, `{}`, http.StatusOK)
		if views := list(); len(views) != 1 || views[0].Paused {
			t.Fatalf("resumed publisher: %+v", views)
		}
		request(http.MethodPost, publisherCollection()+"/chat/remove", user, `{}`, http.StatusOK)
	}
	before := eng.LastSeq()
	for body, want := range map[string]string{
		`{"name":"chat","command":"missing"}`:                     "command missing is not registered",
		`{"name":"chat","command":"worker"}`:                      "not registered for publish",
		`{"name":"board","command":"chat"}`:                       "a configured loop named board",
		`{"name":"chat","command":["sh","-c","true"]}`:            "raw commands are not accepted",
		`{"name":"chat","command":"chat","batch":0}`:              "batch must be 1 to 1000",
		`{"name":"chat","command":"chat","extra":true}`:           "invalid or unknown management fields",
		`{"name":"chat","command":"chat","github_owner":"other"}`: "command chat pins github_owner example",
	} {
		if got := request(http.MethodPost, publisherCollection(), "owner-login", body, http.StatusBadRequest); !strings.Contains(got, want) {
			t.Errorf("%s: %s, want %q", body, got, want)
		}
	}
	request(http.MethodPost, publisherCollection(), "owner-login", `{"name":"build","command":"chat"}`, http.StatusConflict)
	for _, action := range []string{"", "/pause", "/resume", "/remove"} {
		request(http.MethodPost, publisherCollection()+"/board"+action, "owner-login", `{}`, http.StatusNotFound)
	}
	if eng.LastSeq() != before {
		t.Fatal("refused publisher request wrote events")
	}
}

func publisherCollection() string { return "/v1/workstreams/default/publishers" }
