package identity_test

import (
	"testing"

	"github.com/jystringfellow/metronome/internal/identity"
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
			if got := identity.NormaliseEmailOwner(tc.input); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsBareEmail(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  bool
	}{
		{"Pat@EXAMPLE.COM", true}, {"pat.K@example.com", true}, {"pat.ſ@example.com", true},
		{"", false}, {"Pat Lee", false}, {"Pat..Lee@example.com", false},
		{"Pat <Pat@example.com>", false}, {"<Pat@example.com>", false},
		{`"Pat"@example.com`, false}, {`Pat\Lee@example.com`, false},
		{"Pat@@example.com", false}, {"Pat@", false},
		{" Pat@example.com", false}, {"Pat@example.com ", false},
	} {
		if got := identity.IsBareEmail(tc.input); got != tc.want {
			t.Errorf("IsBareEmail(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}

func TestASCIILower(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"", ""}, {"abc", "abc"}, {"ABC xyz Z", "abc xyz z"},
		{"Pat.K.ſ@EXAMPLE.COM", "pat.K.ſ@example.com"}, {"ÉΣ", "ÉΣ"},
	} {
		if got := identity.ASCIILower(tc.input); got != tc.want {
			t.Errorf("ASCIILower(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestEqualASCIICase(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"", "", true}, {"same", "same", true}, {"Pat Lee", "pat lee", true},
		{"Pat..Lee@EXAMPLE.COM", "pat..lee@example.com", true},
		{"a", "", false}, {"a", "ab", false}, {"a", "b", false},
		{"K@example.com", "k@example.com", false}, {"ſ@example.com", "s@example.com", false},
		{"Pat.K@example.com", "pat.K@EXAMPLE.COM", true},
	} {
		if got := identity.EqualASCIICase(tc.a, tc.b); got != tc.want {
			t.Errorf("EqualASCIICase(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
