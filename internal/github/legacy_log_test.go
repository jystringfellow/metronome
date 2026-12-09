package github_test

import (
	"context"
	"encoding/json"

	"github.com/jystringfellow/metronome/internal/flow"
)

// legacyStore writes events the way a log did before trusted feedback counted at any time: the
// feedback_any_time marker and command_id are dropped, so records projected from it keep the
// time floor. Tests built on it cover the behaviour of logs that predate that change.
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
