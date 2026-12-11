package cli_test

import (
	"bytes"
	"context"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestSignInRenewsAfterAnHourAndKeepsWorkingWhenRenewalFails(t *testing.T) {
	t.Setenv("METRONOME_ACTOR", "")
	t.Setenv("METRONOME_TOKEN", "")
	t.Setenv("METRONOME_CREDENTIALS", "")
	i := oidctest.New(t)
	now := time.Now()
	access := oidctest.Sign(t, "RS256", "first", map[string]any{"iss": i.URL, "aud": "metronome", "exp": now.Add(6 * time.Hour).Unix(), "preferred_username": "pat", "sub": "pat-id"})
	var renewals atomic.Int32
	renewalFails := false
	i.Token = func(v url.Values) map[string]any {
		if v.Get("grant_type") == "refresh_token" {
			renewals.Add(1)
			if renewalFails {
				return map[string]any{"error": "temporarily_unavailable"}
			}
		}
		return map[string]any{"access_token": access, "refresh_token": "example-refresh", "expires_in": 6 * 3600}
	}
	s := api.NewService(api.AuthOptions{
		Authenticator: oidc.Issuers{i.URL: {Keys: &oidc.KeySet{Issuer: i.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}},
		Config:        api.AuthConfig{Issuer: i.URL, Audience: "metronome", ClientID: "example-cli", CLIToken: "access_token"},
	})
	mem := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), mem, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Ready(eng, mem)
	server := httptest.NewServer(s)
	defer server.Close()
	deps := cli.Deps{ConfigDir: t.TempDir(), Now: func() time.Time { return now }, Wait: func(context.Context, time.Duration) error { return nil }, OpenBrowser: func(string) error { return nil }}
	run := func(args ...string) {
		t.Helper()
		var out bytes.Buffer
		if got := cli.RunWithDeps(t.Context(), args, &out, &out, deps); got != 0 {
			t.Fatalf("%v = %d: %s", args, got, out.String())
		}
	}
	run("--server", server.URL, "login")
	renewalsAfterLogin := renewals.Load()

	now = now.Add(30 * time.Minute)
	run("--server", server.URL, "board")
	if got := renewals.Load() - renewalsAfterLogin; got != 0 {
		t.Fatalf("renewed %d times within the first hour", got)
	}

	now = now.Add(45 * time.Minute)
	run("--server", server.URL, "board")
	if got := renewals.Load() - renewalsAfterLogin; got != 1 {
		t.Fatalf("renewed %d times after an hour, want 1", got)
	}

	now = now.Add(2 * time.Hour)
	renewalFails = true
	run("--server", server.URL, "board")
	if got := renewals.Load() - renewalsAfterLogin; got != 2 {
		t.Fatalf("renewal attempts = %d, want 2", got)
	}

	now = now.Add(30 * time.Minute)
	run("--server", server.URL, "board")
	if got := renewals.Load() - renewalsAfterLogin; got != 2 {
		t.Fatalf("retried a failed renewal within the hour: attempts = %d, want 2", got)
	}

	now = now.Add(45 * time.Minute)
	run("--server", server.URL, "board")
	if got := renewals.Load() - renewalsAfterLogin; got != 3 {
		t.Fatalf("renewal attempts after the hour = %d, want 3", got)
	}
}
