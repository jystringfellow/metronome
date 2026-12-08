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

func TestIntakeSourceOwnerNormalisationSummary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []flow.Event
		want   string
	}{
		{"empty", nil, "found nothing new"},
		{"only normalisation", []flow.Event{{Type: flow.EvItemSourceOwnerNormalised}}, "normalized source owner of 1"},
		{"multiple", []flow.Event{{Type: flow.EvItemSourceOwnerNormalised}, {Type: flow.EvItemSourceOwnerNormalised}}, "normalized source owner of 2"},
		{"mixed", []flow.Event{{Type: flow.EvItemSourceOwnerNormalised}, {Type: flow.EvItemAdded}, {Type: flow.EvItemUpdated}}, "added 1 item, updated 1, normalized source owner of 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := intakeSummary(flow.Result{Events: tc.events}); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
