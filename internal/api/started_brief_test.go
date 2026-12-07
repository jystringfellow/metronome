package api

import (
	"encoding/json"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestStartedBriefFields(t *testing.T) {
	item := flow.Item{ID: "I1", PlannedSlices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}}
	check := func(brief any, hasSlices bool) {
		t.Helper()
		data, err := json.Marshal(brief)
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct{ Item map[string]json.RawMessage }
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		started, present := decoded.Item["started"]
		if (item.Started != "") != present || (present && string(started) != `"Active"`) {
			t.Fatalf("unexpected started field: %s", data)
		}
		if _, present := decoded.Item["slices"]; present != hasSlices {
			t.Fatalf("unexpected slices field: %s", data)
		}
	}
	for _, started := range []string{"", "Active"} {
		item.Started = started
		check(ExecutionBrief(flow.Claim{}, flow.Slice{}, nil, item, flow.SliceHistory{}), false)
		planning, err := PlanningContext(flow.PlanClaim{ItemID: item.ID}, []flow.Item{item}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		check(planning, started != "")
	}
}

func TestExecutionBriefPushRepo(t *testing.T) {
	for _, pushRepo := range []string{"", "example/app"} {
		for _, rework := range []bool{false, true} {
			brief := ExecutionBrief(flow.Claim{}, flow.Slice{Repo: "acme/app", PushRepo: pushRepo}, nil, flow.Item{}, flow.SliceHistory{Rework: rework})
			want := pushRepo
			if want == "" {
				want = "acme/app"
			}
			if brief.Slice.PushRepo != want {
				t.Fatal(brief)
			}
		}
	}
}
