package flow

import (
	"encoding/json"
	"strconv"
	"testing"
)

func TestSliceMirrorSinceReplay(t *testing.T) {
	events := []Event{{Seq: 1, Type: EvWorkstreamCreated, Data: json.RawMessage(`{"workstream":"team"}`)}}
	for index, test := range []struct {
		sliceType, target, publishTarget string
		want                             int64
	}{
		{"Task", "intake", "publish", 2},
		{"Task", "intake", "publish", 2},
		{"Task", "other", "publish", 4},
		{"Task", "other", "other", 5},
		{"Bug", "other", "other", 6},
		{"", "other", "other", 0},
		{"Task", "other", "other", 8},
		{"<removed>", "other", "other", 0},
		{"Task", "other", "other", 10},
	} {
		params := map[string]string{"slice_type": test.sliceType, "area": strconv.Itoa(index)}
		if test.sliceType == "<removed>" {
			delete(params, "slice_type")
		}
		data, err := json.Marshal(sourceSet{Workstream: "team", SourceSpec: SourceSpec{Name: "example", Params: params}, Target: test.target, PublishTarget: test.publishTarget, Paired: true})
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, Event{Seq: int64(index + 2), Type: EvSourceSet, Data: data})
		state := NewState()
		for _, event := range events {
			if err := state.Apply(event); err != nil {
				t.Fatal(err)
			}
		}
		if got := state.Workstreams["team"].Sources["example"].SliceMirrorSince; got != test.want {
			t.Fatalf("sequence %d: mirror since = %d, want %d", index+2, got, test.want)
		}
	}
}
