package github

import (
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestBranchScopeKeepsOldBehaviourWithoutAClaimTimeOrHead(t *testing.T) {
	const branch, repo = "metronome/I1.1", "acme/app"
	claimed := t0.Add(24 * time.Hour)
	old := BranchPRCandidate{Number: 7, State: "closed", UpdatedAt: t0, MergedAt: t0, HeadRef: branch, HeadRepo: repo, HeadSHA: "aaa"}
	for _, tt := range []struct {
		name  string
		slice flow.Slice
		want  int
	}{
		{"no claim time and no head adopts the earlier merge", flow.Slice{Branch: branch}, 7},
		{"a claim time without a head still refuses a merge before the claim", flow.Slice{Branch: branch, RunWindows: []flow.RunWindow{{RunID: "R1", Start: claimed}}}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scope := branchScope(tt.slice)
			if scope.Head != "" {
				t.Fatalf("scope head = %q, want none", scope.Head)
			}
			number, _, _ := chooseBranchPR(repo, branch, []BranchPRCandidate{old}, scope)
			if number != tt.want {
				t.Fatalf("chose %d, want %d (scope %+v)", number, tt.want, scope)
			}
		})
	}
}
