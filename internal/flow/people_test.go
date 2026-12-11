package flow_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestRemoveOwnerKeepingOne(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("example", flow.PartialLimits{})
	refused := func(actor, owner string) {
		t.Helper()
		before := h.eng.LastSeq()
		_, err := h.eng.RemoveOwnerKeepingOne(ctx(), actor, "", "example", owner)
		var fe *flow.Error
		if !errors.As(err, &fe) || fe.Code != flow.CodeConflict || fe.Message != flow.LastOwnerRefusal {
			t.Fatalf("remove %s: %v", owner, err)
		}
		if h.eng.LastSeq() != before {
			t.Fatal("refusal wrote events")
		}
	}
	refused("pat", "pat")
	refused("operator", "pat")
	h.ok(h.eng.AddOwner(ctx(), "pat", "", "example", "sam"))
	h.ok(h.eng.RemoveOwnerKeepingOne(ctx(), "sam", "keep", "example", "pat"))
	if !h.ok(h.eng.RemoveOwnerKeepingOne(ctx(), "sam", "keep", "example", "pat")).Duplicate {
		t.Fatal("missing replay")
	}
	refused("sam", "sam")
	if result := h.ok(h.eng.RemoveOwnerKeepingOne(ctx(), "sam", "", "example", "kim")); len(result.Events) != 0 {
		t.Fatalf("removing a non-owner wrote %+v", result.Events)
	}
	h.ok(h.eng.RemoveOwner(ctx(), "operator", "", "example", "sam"))
	h.eng.View(func(st *flow.State) {
		if owners := st.Workstreams["example"].Owners; len(owners) != 0 {
			t.Fatalf("RemoveOwner kept %v", owners)
		}
	})
}

func TestPeopleSuggestionsEngine(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("example", flow.PartialLimits{})
	h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "example", "sam"))
	h.ok(h.eng.CreateWorkstream(ctx(), "robin", "", "team", flow.PartialLimits{}))
	if _, err := h.eng.PeopleSuggestions(flow.WithRunGrant(ctx(), flow.RunGrant{}), "pat", "example", ""); err == nil {
		t.Fatal("run grant read suggestions")
	}
	if _, err := h.eng.PeopleSuggestions(ctx(), "sam", "example", ""); err == nil {
		t.Fatal("collaborator read suggestions")
	}
	if _, err := h.eng.PeopleSuggestions(ctx(), "pat", "missing", ""); err == nil {
		t.Fatal("unknown workstream")
	}
	got, err := h.eng.PeopleSuggestions(ctx(), "operator", "example", " RO ")
	if err != nil || !slices.Equal(got, []string{"robin"}) {
		t.Fatalf("suggestions %v, %v", got, err)
	}
}
