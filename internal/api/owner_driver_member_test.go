package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestOwnerDriverMemberAPI(t *testing.T) {
	const actor, sourceOwner = "member", "acme-team"
	issuer := oidctest.New(t)
	personBearer := oidctest.Sign(t, "RS256", "first", map[string]any{
		"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(),
		"sub": "member-id", "preferred_username": actor,
	})
	auth := api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
		Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
	}}}
	for _, test := range []struct {
		name, membership, collision string
		authOff, runToken, transfer bool
	}{
		{name: "active collaborator", membership: "default", transfer: true},
		{name: "nonmember"},
		{name: "file member only", membership: "default"},
		{name: "runtime member only", membership: "default"},
		{name: "other workstream", membership: "other"},
		{name: "header only", membership: "default", authOff: true},
		{name: "reserved service", membership: "default", collision: "reserved service identity"},
		{name: "run_as", membership: "default", collision: "used as a workstream run_as identity"},
		{name: "run bearer", membership: "default", runToken: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := flow.DefaultConfig()
			cfg.SignIn = !test.authOff
			cfg.Operators = []string{"operator"}
			if test.membership != "" && test.name != "runtime member only" {
				cfg.Members = map[string][]string{test.membership: {actor}}
			}
			if test.name == "reserved service" {
				cfg.ServiceActors = map[string]bool{actor: true}
			}
			storage := store.NewMemory()
			engine, err := flow.NewEngine(ctx, cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			must := boardRequireResult(t)
			must(engine.CreateWorkstream(ctx, "operator", "", "other", flow.PartialLimits{}))
			must(engine.SetOwnerOnClaim(ctx, "operator", "", "default", "driver"))
			if test.name == "run_as" {
				must(engine.SetRunAs(ctx, "operator", "", "other", actor))
			}
			if test.membership != "" && test.name != "runtime member only" {
				engine.View(func(state *flow.State) {
					members := state.WorkstreamMembers(cfg, test.membership)
					if len(members) != 1 || members[0].Actor != actor || members[0].Active != (test.collision == "") || members[0].Reason != test.collision {
						t.Fatalf("unexpected effective members: %+v", members)
					}
				})
			}
			if test.membership != "" && test.name != "file member only" && test.name != "runtime member only" && test.name != "reserved service" {
				must(engine.SeedCollaborators(ctx, "operator", map[string][]string{test.membership: {actor}}))
			}
			if test.name == "runtime member only" {
				must(engine.AddMember(ctx, "operator", "", "default", actor))
			}
			must(engine.SyncBacklog(ctx, "operator", "", "default", []flow.BacklogItem{
				{Ref: "ACME-1", Title: "Start", Owner: sourceOwner},
				{Ref: "ACME-2", Title: "Claim", Owner: sourceOwner},
				{Ref: "ACME-3", Title: "Issue a run token", Owner: sourceOwner},
			}))
			options := auth
			if test.authOff {
				options = api.AuthOptions{}
			}
			service := api.NewService(options)
			service.Ready(engine, storage)
			server := httptest.NewServer(service)
			defer server.Close()
			client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: actor}
			if !test.authOff {
				client.Token = func(context.Context) (string, error) { return personBearer, nil }
			}
			if test.runToken {
				var claim flow.Result
				if err := client.Post(ctx, "/v1/plan/claims", "", api.PlanClaimRequest{ItemID: "I3", RunnerID: "planner"}, &claim); err != nil || claim.RunToken == "" {
					t.Fatalf("issuing run token: %v (token present: %v)", err, claim.RunToken != "")
				}
				client.Token = func(context.Context) (string, error) { return claim.RunToken, nil }
			}
			for _, command := range []struct {
				path, itemID string
				body         any
				claim        bool
			}{
				{"/v1/plan/start", "I1", api.PlanStartRequest{ItemID: "I1"}, false},
				{"/v1/plan/claims", "I2", api.PlanClaimRequest{ItemID: "I2", RunnerID: "planner"}, true},
			} {
				before := engine.LastSeq()
				var result flow.Result
				err := client.Post(ctx, command.path, "", command.body, &result)
				wantOwner, wantStatus := sourceOwner, flow.ItemPlanning
				if test.runToken || (!test.authOff && !test.transfer) {
					var status *api.StatusError
					if !errors.As(err, &status) || status.Code != http.StatusForbidden || engine.LastSeq() != before {
						t.Fatalf("%s: want forbidden with no writes, got %v", command.path, err)
					}
					wantStatus = flow.ItemReady
				} else {
					if err != nil {
						t.Fatalf("%s: %v", command.path, err)
					}
					wantEvents := []string{flow.EvPlanStarted}
					if test.transfer {
						wantOwner = actor
						wantEvents = append(wantEvents, flow.EvItemOwnerChanged)
					}
					if command.claim {
						wantEvents = append(wantEvents, flow.EvPlanClaimed)
					}
					var eventTypes []string
					for _, event := range result.Events {
						eventTypes = append(eventTypes, event.Type)
						if event.Type == flow.EvItemOwnerChanged {
							var change struct {
								ItemID string `json:"item_id"`
								Owner  string `json:"owner"`
								Driver bool   `json:"driver"`
								Source bool   `json:"source"`
							}
							if err := json.Unmarshal(event.Data, &change); err != nil || change.ItemID != command.itemID || change.Owner != actor || !change.Driver || change.Source {
								t.Fatalf("%s: unexpected owner change: %s (%v)", command.path, event.Data, err)
							}
						}
					}
					if !slices.Equal(eventTypes, wantEvents) {
						t.Fatalf("%s: got events %v, want %v", command.path, eventTypes, wantEvents)
					}
				}
				engine.View(func(state *flow.State) {
					item := state.Items[command.itemID]
					if item.Owner != wantOwner || item.Status != wantStatus {
						t.Fatalf("%s: owner/status = %s/%s, want %s/%s", command.path, item.Owner, item.Status, wantOwner, wantStatus)
					}
				})
			}
		})
	}
}
