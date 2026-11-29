package cli

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/instance"
)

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
