package flow

import (
	"context"
	"fmt"
	"testing"
)

func TestOwnerDriverRunTokenMarkerAlone(t *testing.T) {
	for _, signIn := range []bool{false, true} {
		t.Run(fmt.Sprintf("signIn=%t", signIn), func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.SignIn, cfg.Operators = signIn, []string{"operator"}
			ctx := t.Context()
			engine, err := NewEngine(ctx, cfg, &holdTestStore{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = engine.SetOwnerOnClaim(ctx, "operator", "", "default", "driver"); err != nil {
				t.Fatal(err)
			}
			if _, err = engine.SyncBacklog(ctx, "operator", "", "", []BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "acme-team"}}); err != nil {
				t.Fatal(err)
			}
			marked := context.WithValue(ctx, authContextKey{}, &EventAuth{Issuer: "https://login.example.com", Subject: "operator-id", RunToken: "marker"})
			result, err := engine.StartPlan(marked, "operator", "", "", "I1")
			if err != nil || len(result.Events) != 1 || result.Events[0].Type != EvPlanStarted {
				t.Fatal(result, err)
			}
			engine.View(func(state *State) {
				if owner := state.Items["I1"].Owner; owner != "acme-team" {
					t.Fatal(owner)
				}
			})
		})
	}
}
