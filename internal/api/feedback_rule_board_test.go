package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

// The board data shows which feedback rule a slice with a recorded PR is on, so an operator can find the slices an
// upgrade has not yet moved.
func TestBoardShowsFeedbackRule(t *testing.T) {
	eng, storage := boardEngine(t)
	ctx, ok := t.Context(), boardRequireResult(t)
	tier := 2
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Example", Owner: "pat", PredictedTier: &tier,
		Slices: []flow.SliceSpec{{Title: "Example slice", Repo: "acme/app", Approvers: []string{"rev"}}}}}))
	ok(eng.StartPlan(ctx, "pat", "", "default", "I1"))
	ok(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	ok(eng.Claim(ctx, "runner", "", "runner", "", "I1.1"))
	ok(eng.Submit(ctx, "runner", "", "R1", "branch"))
	ok(eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 1, "head"))
	rule := func(eng *flow.Engine) string {
		req := httptest.NewRequest(http.MethodGet, "/v1/board", nil)
		req.Header.Set(api.HeaderActor, "pat")
		rec := httptest.NewRecorder()
		api.Handler(eng).ServeHTTP(rec, req)
		var board struct {
			Slices []struct {
				ID           string `json:"id"`
				FeedbackRule string `json:"feedback_rule"`
			} `json:"slices"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &board); err != nil || len(board.Slices) != 1 {
			t.Fatal(err, rec.Body)
		}
		return board.Slices[0].FeedbackRule
	}
	if got := rule(eng); got != flow.FeedbackRuleAnyTime {
		t.Fatalf("new PR rule = %q", got)
	}
	events, err := storage.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range events {
		var data map[string]json.RawMessage
		if json.Unmarshal(events[i].Data, &data) == nil {
			delete(data, "feedback_any_time")
			events[i].Data, _ = json.Marshal(data)
		}
	}
	legacy := store.NewMemory()
	if _, err := legacy.Append(ctx, events); err != nil {
		t.Fatal(err)
	}
	old, err := flow.NewEngine(ctx, operatedConfig(), legacy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := rule(old); got != flow.FeedbackRuleTimeFloor {
		t.Fatalf("pre-change PR rule = %q", got)
	}
	if moved, err := old.MigrateFeedbackAnyTime(ctx, flow.SystemActor); err != nil || len(moved) != 1 {
		t.Fatal(moved, err)
	}
	if got := rule(old); got != flow.FeedbackRuleAnyTime {
		t.Fatalf("migrated PR rule = %q", got)
	}
}
