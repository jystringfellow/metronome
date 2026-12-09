package cli_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestOwnerOnClaimSignedInCLI(t *testing.T) {
	issuer := oidctest.New(t)
	for _, test := range []struct{ actor, owner string }{
		{"alice", "alice"}, {"visitor", "acme-team"}, {"machine-ops", "acme-team"},
		{"intake-svc", "acme-team"}, {"review-bot", "acme-team"}, {"ops", "ops"},
	} {
		t.Run(test.actor, func(t *testing.T) {
			ctx := t.Context()
			cfg := flow.DefaultConfig()
			cfg.SignIn = true
			cfg.Operators = []string{"ops", "machine-ops", "intake-svc"}
			cfg.IntakeActors = []string{"intake-svc"}
			cfg.WorkstreamDefaults.Review.TrustedBots = new([]string{"review-bot"})
			storage := store.NewMemory()
			engine, err := flow.NewEngine(ctx, cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			seed := func(_ flow.Result, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			seed(engine.SeedOwners(ctx, "ops", map[string][]string{"default": {"alice", "review-bot"}}))
			seed(engine.CreateWorkstream(ctx, "ops", "", "example", flow.PartialLimits{}))
			seed(engine.SetRunAs(ctx, "ops", "", "example", "machine-ops"))
			seed(engine.SetOwnerOnClaim(ctx, "ops", "", "default", "driver"))
			seed(engine.IntakeBacklog(ctx, "intake-svc", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "acme-team"}}))
			service := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{
				issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}},
			}})
			service.Ready(engine, storage)
			server := httptest.NewServer(service)
			defer server.Close()
			token := oidctest.Sign(t, "RS256", "first", map[string]any{
				"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(),
				"sub": test.actor + "-id", "preferred_username": test.actor,
			})
			var output, diagnostics bytes.Buffer
			deps := cli.Deps{HTTP: &http.Client{Timeout: 5 * time.Second}, ConfigDir: t.TempDir(), Getenv: func(key string) string {
				if key == "METRONOME_TOKEN" {
					return token
				}
				return ""
			}}
			args := []string{"--server", server.URL, "--as", test.actor, "next", "--stage", "plan", "--runner", test.actor, "--item", "I1", "--json"}
			code := cli.RunWithDeps(ctx, args, &output, &diagnostics, deps)
			if test.actor == "visitor" {
				if code == 0 {
					t.Fatal("unroled caller claimed work")
				}
				return
			}
			if code != 0 {
				t.Fatalf("next exited %d: %s", code, diagnostics.String())
			}
			engine.View(func(state *flow.State) {
				if item := state.Items["I1"]; item.PlanRunID == "" || item.Owner != test.owner || item.OwnerDriven != (test.owner == test.actor) {
					t.Fatalf("claim by %s: run %q, owner %q, driven %t; want owner %q", test.actor, item.PlanRunID, item.Owner, item.OwnerDriven, test.owner)
				}
			})
		})
	}
}
