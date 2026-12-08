package flow

import (
	"encoding/json"
	"testing"
)

func TestLegacyApprovalWithdrawalKeepsProvenance(t *testing.T) {
	for _, clear := range []bool{false, true} {
		s := NewState()
		s.Items["I1"] = &Item{ID: "I1", Status: ItemReleasing, HoldsRelease: true, Slices: []string{"I1.1"}}
		s.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: "I1", Status: SliceApproved, PR: &PR{HeadSHA: "head", ApprovedSHA: "head", ApprovedBy: "rev", ApprovedKind: "human"}}
		data, err := json.Marshal(approvalWithdrawn{SliceID: "I1.1", HeadSHA: "head", WithdrawnSHA: "head", ClearApproved: clear})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(Event{Type: EvApprovalWithdrawn, Data: data}); err != nil {
			t.Fatal(err)
		}
		pr := s.Slices["I1.1"].PR
		if clear {
			if pr.ApprovedSHA != "" || pr.ApprovedBy != "" || pr.ApprovedKind != "" {
				t.Fatal(pr)
			}
		} else if pr.ApprovedSHA != "head" || pr.ApprovedBy != "rev" || pr.ApprovedKind != "human" {
			t.Fatal("legacy replay cleared provenance", pr)
		}
	}
}
