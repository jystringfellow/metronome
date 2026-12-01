package cli

import (
	"strings"
	"testing"
)

func TestPlanningBriefRendersMissingDependencyReason(t *testing.T) {
	brief := planningBrief{Item: planningItem{Dependencies: []briefItemDependency{{Ref: "ACME-3", Reason: "not in Metronome"}}}}
	var out strings.Builder
	if err := writePlanningText(&out, brief); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "after:\n> ACME-3 (not in Metronome; not waited on)") {
		t.Fatal(out.String())
	}
}
