package api

import (
	"net/http/httptest"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestExecutionBriefDecisionsBoardFingerprint(t *testing.T) {
	request := httptest.NewRequest("POST", "/v1/items/I1/plan/approve", nil)
	revision := int64(3)
	first, err := boardFingerprint(request, ApproveRequest{Revision: &revision, Decisions: []flow.DecisionOverride{{Decision: 1, Answer: "Export"}}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := boardFingerprint(request, ApproveRequest{ProposalRevision: &revision, Decisions: []flow.DecisionOverride{{Decision: 1, Answer: "Download"}}})
	if err != nil || first == second {
		t.Fatal(first, second, err)
	}
}
