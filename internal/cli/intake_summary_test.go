package cli

import (
	"encoding/json"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestIntakeOwnerChangeSummary(t *testing.T) {
	result := flow.Result{Events: []flow.Event{
		{Type: flow.EvItemOwnerChanged, Data: json.RawMessage(`{"owner":"sam","previous":"pat","source":true}`)},
		{Type: flow.EvItemOwnerChanged, Data: json.RawMessage(`{"owner":"lee","previous":"lee","source":true}`)},
	}}
	if got := intakeSummary(result); got != "changed owner of 1" {
		t.Fatal(got)
	}
}
