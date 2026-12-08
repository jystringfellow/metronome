package oidc_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/oidc"
)

func TestEmailActorMapping(t *testing.T) {
	for _, tc := range []struct{ claim, input, domain, want string }{
		{"email", "Pat.Lee@EXAMPLE.COM", "", "pat.lee@example.com"},
		{"preferred_username", "Pat.Lee@EXAMPLE.COM", "", "pat.lee@example.com"},
		{"preferred_username", "Pat.Lee@EXAMPLE.COM", "example.com", "pat.lee"},
		{"email", "Pat.K@EXAMPLE.COM", "", "pat.K@example.com"},
		{"username", "Pat.Lee", "", "Pat.Lee"},
		{"email", "Pat <Pat@example.com>", "", "Pat <Pat@example.com>"},
	} {
		t.Run(tc.claim+"/"+tc.input+"/"+tc.domain, func(t *testing.T) {
			raw, _ := json.Marshal(tc.input)
			identity, err := (oidc.Mapping{Claim: tc.claim, Domain: tc.domain, RequireEmailVerified: true}).Identity(oidc.Claims{
				tc.claim: raw, "sub": json.RawMessage(`"person-id"`), "iss": json.RawMessage(`"https://issuer.example.com"`), "email_verified": json.RawMessage(`true`),
			})
			if err != nil || identity.Actor != tc.want || identity.Subject != "person-id" || identity.Issuer != "https://issuer.example.com" {
				t.Fatalf("identity: %+v, %v", identity, err)
			}
		})
	}
	for _, tc := range []struct{ input, domain, subject, refusal string }{
		{"Pat@other.example.com", "example.com", `"person-id"`, "domain"},
		{" Pat@example.com", "", `"person-id"`, "invalid actor"},
		{"", "", `"person-id"`, "invalid actor"},
		{"Pat@example.com", "", `""`, "missing subject"},
	} {
		raw, _ := json.Marshal(tc.input)
		_, err := (oidc.Mapping{Claim: "email", Domain: tc.domain}).Identity(oidc.Claims{"email": raw, "sub": json.RawMessage(tc.subject)})
		if err == nil || !strings.Contains(err.Error(), tc.refusal) {
			t.Fatalf("wanted %s: %v", tc.refusal, err)
		}
	}
}
