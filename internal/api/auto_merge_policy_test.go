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

func TestAutoMergeSettingsAPI(t *testing.T) {
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateWorkstream(t.Context(), "pat", "", "team", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	handler := api.Handler(eng)
	for _, test := range []struct {
		actor, body string
		status      int
	}{
		{"other", `{"auto_tiers":[1]}`, 403},
		{"other", `{"approvers":["team"]}`, 403},
		{"other", `{"auto_merge_delay":"1s"}`, 403},
		{"pat", `{"auto_tiers":[4]}`, 400},
		{"pat", `{"approvers":["bad/login"]}`, 400},
		{"pat", `{"auto_merge_delay":"2s","approvers":["bad-"]}`, 400},
		{"pat", `{"auto_merge_delay":"2s","approvers":["bad-[bot]"]}`, 400},
		{"pat", `{"auto_merge_delay":"500ms"}`, 400},
		{"pat", `{"auto_tiers":[3,1,1],"approvers":[" Team[bot] ","team"],"auto_merge_delay":"600s"}`, 200},
		{"operator", `{"auto_tiers":[],"approvers":[]}`, 200},
	} {
		before := eng.LastSeq()
		req := httptest.NewRequest(http.MethodPost, "/v1/workstreams/team/merge", strings.NewReader(test.body))
		req.Header.Set(api.HeaderActor, test.actor)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != test.status {
			t.Fatal(test, rec.Code, rec.Body.String())
		}
		if test.status != 200 && eng.LastSeq() != before {
			t.Fatal("refused request wrote an event")
		}
	}
	eng.View(func(s *flow.State) {
		merge := s.Workstreams["team"].MergeSettings()
		if len(merge.AutoTiers) != 0 || len(merge.Approvers) != 0 || merge.AutoMergeDelay != "10m0s" {
			t.Fatal(merge)
		}
	})
}
