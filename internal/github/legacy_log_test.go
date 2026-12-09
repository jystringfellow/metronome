package github_test

import (
	"context"
	"encoding/json"

	"github.com/jystringfellow/metronome/internal/flow"
)

type legacyStore struct{ flow.Store }

func (s legacyStore) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	stripped := make([]flow.Event, len(events))
	copy(stripped, events)
	for i := range stripped {
		var data map[string]json.RawMessage
		if json.Unmarshal(stripped[i].Data, &data) != nil {
			continue
		}
		_, anyTime := data["feedback_any_time"]
		_, command := data["command_id"]
		if !anyTime && !command {
			continue
		}
		delete(data, "feedback_any_time")
		delete(data, "command_id")
		stripped[i].Data, _ = json.Marshal(data)
	}
	return s.Store.Append(ctx, stripped)
}
