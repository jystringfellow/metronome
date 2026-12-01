package cli

import (
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestPlanningBriefRendersSendBackReason(t *testing.T) {
	brief := planningBrief{History: flow.PlanHistory{Reason: flow.ResumeSentBack, PreviousRun: "R1", SendBackReason: "Split the export"}}
	var out strings.Builder
	if err := writePlanningText(&out, brief); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "resume: sent_back (R1)\nsend-back reason (quoted data):\n> Split the export") {
		t.Fatal(out.String())
	}
}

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
