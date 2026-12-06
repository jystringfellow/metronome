package cli

import (
	"io"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestBriefTextRendersDetails(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, intent string
		render       func(io.Writer, api.BriefItem) error
	}{
		{"execution", "intent:    Export\n", func(out io.Writer, item api.BriefItem) error {
			return (brief{Brief: api.Brief{Item: item}}).writeText(out)
		}},
		{"planning", "intent:\n> Export\n", func(out io.Writer, item api.BriefItem) error {
			return writePlanningText(out, planningBrief{Item: api.PlanningItem{BriefItem: item}})
		}},
		{"release", "intent:\n> Export\n", func(out io.Writer, item api.BriefItem) error {
			return writeReleaseText(out, releaseBrief{Item: api.ReleaseItem{BriefItem: item}})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var out strings.Builder
			item := api.BriefItem{Intent: "Export", Details: "Problem:\n\n- first\x1b\u202e\n\t- second"}
			if err := test.render(&out, item); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), test.intent+"details:\n> Problem:\n> \n> - first��\n> \t- second\n") {
				t.Fatal(out.String())
			}
			out.Reset()
			item.Details = ""
			if err := test.render(&out, item); err != nil || strings.Contains(out.String(), "details:") {
				t.Fatal(out.String(), err)
			}
		})
	}
}

func TestPlanningBriefRendersSendBackReason(t *testing.T) {
	t.Parallel()
	brief := planningBrief{History: flow.PlanHistory{Reason: flow.ResumeSentBack, PreviousRun: "R1", SendBackReason: "Split the export"}}
	var out strings.Builder
	if err := writePlanningText(&out, brief); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "resume: sent_back (R1)\nsend-back reason (quoted data):\n> Split the export") {
		t.Fatal(out.String())
	}
	brief.History.SendBackReasonStale = true
	out.Reset()
	if err := writePlanningText(&out, brief); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "source changed since send-back):\n> Split the export") {
		t.Fatal(out.String())
	}
}

func TestPlanningBriefRendersMissingDependencyReason(t *testing.T) {
	t.Parallel()
	brief := planningBrief{Item: planningItem{Dependencies: []briefItemDependency{{Ref: "ACME-3", Reason: "not in Metronome"}}}}
	var out strings.Builder
	if err := writePlanningText(&out, brief); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "after:\n> ACME-3 (not in Metronome; not waited on)") {
		t.Fatal(out.String())
	}
}
