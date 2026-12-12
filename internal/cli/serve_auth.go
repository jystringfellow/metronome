package cli

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/oidc"
)

func authFlags(fs *flag.FlagSet) func(*instance.Config) {
	stringsByFlag := map[string]func(*instance.Auth) *string{
		"auth-issuer":       func(c *instance.Auth) *string { return &c.Issuer },
		"auth-audience":     func(c *instance.Auth) *string { return &c.Audience },
		"auth-actor-claim":  func(c *instance.Auth) *string { return &c.ActorClaim },
		"auth-actor-domain": func(c *instance.Auth) *string { return &c.ActorDomain },
		"auth-client-id":    func(c *instance.Auth) *string { return &c.ClientID },
		"auth-cli-token":    func(c *instance.Auth) *string { return &c.CLIToken },
	}
	var values instance.Auth
	for name, field := range stringsByFlag {
		fs.StringVar(field(&values), name, "", "")
	}
	scopes := fs.String("auth-scopes", "", "")
	fs.BoolVar(&values.AnonymousReads, "auth-anonymous-reads", false, "")
	return func(cfg *instance.Config) {
		disabled := false
		fs.Visit(func(f *flag.Flag) {
			field := stringsByFlag[f.Name]
			if field == nil && f.Name != "auth-scopes" && f.Name != "auth-anonymous-reads" {
				return
			}
			if cfg.Auth == nil {
				cfg.Auth = &instance.Auth{}
			}
			switch f.Name {
			case "auth-issuer":
				disabled = values.Issuer == ""
				cfg.Auth.Issuer = values.Issuer
			case "auth-scopes":
				cfg.Auth.Scopes = strings.Split(*scopes, ",")
			case "auth-anonymous-reads":
				cfg.Auth.AnonymousReads = values.AnonymousReads
			default:
				*field(cfg.Auth) = *field(&values)
			}
		})
		if disabled {
			cfg.Auth = nil
		}
	}
}

func (a *app) serviceAuth(ctx context.Context, cfg *instance.Auth) api.AuthOptions {
	if cfg == nil {
		return api.AuthOptions{}
	}
	keys := &oidc.KeySet{Issuer: cfg.Issuer, Now: a.now}
	warm, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := keys.Warm(warm); err != nil {
		fmt.Fprintf(a.errOut, "auth: warning: %s\n", err)
	} else {
		fmt.Fprintf(a.errOut, "auth: OIDC issuer %s, audience %s, actor claim %s\n", cfg.Issuer, cfg.Audience, cfg.ActorClaim)
	}
	mapping := oidc.Mapping{Claim: cfg.ActorClaim, Domain: cfg.ActorDomain, RequireEmailVerified: cfg.RequireEmailVerified}
	var board *oidc.IDTokenVerifier
	if cfg.BoardClientID != "" {
		board = &oidc.IDTokenVerifier{Keys: keys, ClientID: cfg.BoardClientID, Mapping: mapping}
	}
	return api.AuthOptions{
		Authenticator:        oidc.Issuers{cfg.Issuer: {Keys: keys, Audience: cfg.Audience, ExcludeAudience: cfg.BoardClientID, Mapping: mapping}},
		BoardClientID:        cfg.BoardClientID,
		BoardAutoSignIn:      cfg.BoardAutoSignIn,
		BoardDurableSessions: cfg.BoardDurableSessions,
		BoardIDVerifier:      board,
		Config:               api.AuthConfig{CLISignIn: cfg.CLISignIn, CLICodeClientID: cfg.CLICodeClientID, IDPHint: cfg.IDPHint, IDPHintParam: cfg.IDPHintParam, Issuer: cfg.Issuer, Audience: cfg.Audience, ClientID: cfg.ClientID, Scopes: cfg.Scopes, CLIToken: cfg.CLIToken, BrowserSessions: cfg.BoardOrigin != ""},
		AnonymousReads:       cfg.AnonymousReads,
		BoardOrigin:          cfg.BoardOrigin,
		BoardSignIn:          cfg.BoardSignIn,
		BoardSignInTimeout:   cfg.BoardSignInDuration(),
		TrustedProxies:       cfg.TrustedProxyPrefixes(),
		Context:              ctx,
		Now:                  a.now,
	}
}
