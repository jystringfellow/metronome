package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestSourceOwnerCannotEnableUnauthorizedCommentPublisher(t *testing.T) {
	policy, err := (instance.Config{Connectors: []instance.Connector{{Name: "issues", Kind: "github", Instance: "team", Repos: []string{"acme/app"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := operatedConfig()
	cfg.Loops = policy
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService(api.AuthOptions{})
	svc.Ready(eng, storage)
	post := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set(api.HeaderActor, "owner")
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		return rec
	}
	const base = "/v1/workstreams/example"
	for _, setup := range []struct{ path, body string }{
		{"/v1/workstreams", `{"name":"example"}`},
		{base + "/sources", `{"name":"incoming","command":"issues","params":{"repo":"acme/app","comment_claims":"read"}}`},
	} {
		if rec := post(setup.path, setup.body); rec.Code != http.StatusOK {
			t.Fatalf("setup %s: %d %s", setup.path, rec.Code, rec.Body)
		}
	}
	for _, tc := range []struct{ name, path, body string }{
		{"add", "/sources", `{"name":"write","command":"issues","params":{"repo":"acme/app","comment_claims":"write"}}`},
		{"set", "/sources/incoming", `{"params":{"repo":"acme/app","comment_claims":"write"}}`},
		{"override capability", "/sources/incoming", `{"params":{"repo":"acme/app","comment_claims":"write","publish":"true"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := eng.LastSeq()
			rec := post(base+tc.path, tc.body)
			if rec.Code != http.StatusBadRequest || eng.LastSeq() != before {
				t.Fatalf("rejected update changed state: %d %s", rec.Code, rec.Body)
			}
			eng.View(func(state *flow.State) {
				ws := state.Workstreams["example"]
				if len(ws.Sources) != 1 || ws.Sources["incoming"].Params["comment_claims"] != "read" || ws.Sources["incoming"].Paired || ws.Sources["incoming"].PublishTarget != "" {
					t.Fatalf("refused update registered a publisher or changed sources: %+v", ws)
				}
			})
		})
	}
}
