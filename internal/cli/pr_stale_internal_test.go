package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/github"
)

func TestReusePRIgnoresAStalePR(t *testing.T) {
	claimed := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name    string
		pr      github.Snapshot
		found   bool
		wantErr bool
	}{
		{"merged before the claim", github.Snapshot{Number: 5, State: github.PRMerged, MergedAt: claimed.Add(-time.Hour)}, false, false},
		{"closed before the claim", github.Snapshot{Number: 5, State: github.PRClosed, ClosedAt: claimed.Add(-time.Hour)}, false, false},
		{"merged after the claim", github.Snapshot{Number: 5, State: github.PRMerged, MergedAt: claimed.Add(time.Hour)}, false, true},
		{"closed with no time", github.Snapshot{Number: 5, State: github.PRClosed}, false, true},
		{"open", github.Snapshot{Number: 5, State: github.PROpen}, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			a := &app{errOut: &out}
			found, err := a.reusePR("acme/app", "metronome/I1.1", &tt.pr, nil, claimed)
			if found != tt.found || (err != nil) != tt.wantErr {
				t.Fatal(found, err)
			}
			if stale := strings.Contains(out.String(), "ignoring stale"); stale != strings.HasSuffix(tt.name, "before the claim") {
				t.Fatalf("stale note = %t: %s", stale, out.String())
			}
		})
	}
}
