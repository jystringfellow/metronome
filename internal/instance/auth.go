package instance

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/jystringfellow/metronome/internal/oidc"
)

type Auth struct {
	Issuer         string   `json:"issuer"`
	Audience       string   `json:"audience"`
	ActorClaim     string   `json:"actor_claim"`
	ActorDomain    string   `json:"actor_domain"`
	ClientID       string   `json:"client_id"`
	CLIToken       string   `json:"cli_token"`
	Scopes         []string `json:"scopes"`
	AnonymousReads bool     `json:"anonymous_reads"`
}

func (a *Auth) Validate() error {
	if !oidc.ValidIssuer(a.Issuer) {
		return fmt.Errorf("auth requires a valid HTTPS issuer (HTTP allowed on loopback)")
	}
	if strings.TrimSpace(a.Audience) == "" || strings.TrimSpace(a.ActorClaim) == "" {
		return fmt.Errorf("auth requires audience and actor_claim")
	}
	if strings.ContainsAny(a.ActorDomain, "@/\\:?#") || strings.ContainsFunc(a.ActorDomain, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("auth actor_domain must be a bare domain")
	}
	if a.CLIToken == "" {
		a.CLIToken = "access_token"
	}
	if a.CLIToken != "access_token" && a.CLIToken != "id_token" {
		return fmt.Errorf("auth cli_token must be access_token or id_token")
	}
	if a.Scopes == nil {
		a.Scopes = []string{"openid", "profile", "email", "offline_access"}
	}
	if len(a.Scopes) == 0 {
		return fmt.Errorf("auth scopes cannot be empty")
	}
	for _, scope := range a.Scopes {
		if scope == "" || strings.ContainsFunc(scope, func(r rune) bool { return r < 0x21 || r > 0x7e || r == '"' || r == '\\' }) {
			return fmt.Errorf("invalid auth scope")
		}
	}
	return nil
}
