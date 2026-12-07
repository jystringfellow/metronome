package flow_test

import (
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestNormaliseEmailOwner(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"Pat.Lee@EXAMPLE.COM", "pat.lee@example.com"},
		{"pat.lee@example.com", "pat.lee@example.com"},
		{"Pat.K@EXAMPLE.COM", "pat.K@example.com"},
		{"", ""}, {"Pat Lee", "Pat Lee"}, {`TEAM\Pat`, `TEAM\Pat`},
		{"Pat@", "Pat@"}, {"Pat@@example.com", "Pat@@example.com"},
		{"Pat <Pat@example.com>", "Pat <Pat@example.com>"},
		{"<Pat@example.com>", "<Pat@example.com>"},
		{`"Pat"@example.com`, `"Pat"@example.com`},
		{`Pat\Lee@example.com`, `Pat\Lee@example.com`},
		{"Pat..Lee@example.com", "Pat..Lee@example.com"},
		{" Pat@example.com", " Pat@example.com"},
		{"Pat@example.com ", "Pat@example.com "},
	} {
		t.Run(tc.input, func(t *testing.T) {
			if got := flow.NormaliseEmailOwner(tc.input); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
