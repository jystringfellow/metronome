package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestIntakeIgnoredAPI(t *testing.T) {
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.IntakeBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "AB#1", Title: "Parent", Owner: "pat"}}); err != nil {
		t.Fatal(err)
	}
	handler := api.Handler(eng)
	for _, test := range []struct {
		body   string
		status int
	}{
		{`{"items":[],"ignored":["AB#1","unknown"]}`, 200},
		{`{"items":[],"ignored":[]}`, 200},
		{`{"items":[],"ignored":[""]}`, 400},
		{`{"items":[],"ignored":["AB#1","AB#1"]}`, 400},
		{`{"items":[{"ref":"AB#1","title":"Changed","owner":"pat"}],"ignored":["AB#1"]}`, 400},
		{`{"items":[],"ignored":[" ref"]}`, 400},
		{`{"items":[],"ignored":42}`, 400},
		{`{"ignored":["AB#1"]}`, 400},
		{`{"items":null,"ignored":["AB#1"]}`, 400},
		{`{"items":[],"unknown":[]}`, 400},
		{`{"items":[],"source":"example","ignored":["AB#1"]}`, 403},
	} {
		seq := eng.LastSeq()
		req := httptest.NewRequest(http.MethodPost, "/v1/backlog/intake", strings.NewReader(`{"workstream":"default",`+test.body[1:]))
		req.Header.Set(api.HeaderActor, "pat")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != test.status {
			t.Fatalf("%s: %d %s", test.body, res.Code, res.Body)
		}
		if test.status != 200 && eng.LastSeq() != seq {
			t.Fatal("invalid request wrote events")
		}
		if strings.Contains(test.body, `"unknown"]`) {
			if eng.LastSeq() != seq {
				t.Fatal("ignored request changed item")
			}
			eng.View(func(s *flow.State) {
				if s.Items["I1"].Status != flow.ItemReady {
					t.Fatal(s.Items["I1"])
				}
			})
		}
	}
}
