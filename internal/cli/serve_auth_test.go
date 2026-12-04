package cli

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
)

func TestServiceAuthRequiresVerifiedEmail(t *testing.T) {
	issuer := oidctest.New(t)
	app := &app{errOut: io.Discard}
	config := &instance.Auth{Issuer: issuer.URL, Audience: "metronome", ActorClaim: "email", ActorDomain: "example.com", RequireEmailVerified: true}
	options := app.serviceAuth(t.Context(), config)
	claims := map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": "example-id", "email": "Pat@EXAMPLE.COM"}
	authenticate := func() (string, error) {
		identity, err := options.Authenticator.Authenticate(t.Context(), oidctest.Sign(t, "RS256", "first", claims))
		return identity.Actor, err
	}
	if _, err := authenticate(); err == nil {
		t.Fatal("service accepted a signed token with no email_verified")
	}
	claims["email_verified"] = "true"
	if _, err := authenticate(); err == nil {
		t.Fatal("service accepted a non-boolean email_verified")
	}
	claims["email_verified"] = true
	if who, err := authenticate(); err != nil || who != "Pat" {
		t.Fatalf("service changed the verified actor: %q, %v", who, err)
	}
}

func TestServiceAuthBoardOrigin(t *testing.T) {
	issuer := oidctest.New(t)
	app := &app{errOut: io.Discard}
	config := &instance.Auth{Issuer: issuer.URL, ClientID: "board", Audience: "metronome", ActorClaim: "email", BoardOrigin: "https://board.example.com"}
	options := app.serviceAuth(t.Context(), config)
	if options.BoardOrigin != config.BoardOrigin || !options.Config.BrowserSessions || options.Context != t.Context() {
		t.Fatal("service auth did not enable browser sessions at the configured origin")
	}
	config.BoardOrigin = ""
	if app.serviceAuth(t.Context(), config).Config.BrowserSessions {
		t.Fatal("browser sessions enabled without a board origin")
	}
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	authFlags(flags)
	if flags.Lookup("auth-board-origin") != nil {
		t.Fatal("board origin must only be configurable in the instance file")
	}
}

func TestAuthFlagsMergeBeforeValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instance.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"auth":{"issuer":"https://issuer.example","actor_claim":"email","anonymous_reads":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	merge := authFlags(fs)
	if err := fs.Parse([]string{"--auth-audience", "metronome", "--auth-anonymous-reads=false", "--auth-scopes", "openid,email"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := instance.Load(path, merge)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.Issuer != "https://issuer.example" || cfg.Auth.ActorClaim != "email" || cfg.Auth.Audience != "metronome" ||
		cfg.Auth.AnonymousReads || cfg.Auth.CLIToken != "access_token" || strings.Join(cfg.Auth.Scopes, ",") != "openid,email" {
		t.Fatalf("auth: %+v", cfg.Auth)
	}
	if _, err := instance.Load(path); err == nil {
		t.Fatal("accepted auth without audience")
	}
}
