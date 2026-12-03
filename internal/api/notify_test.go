package api_test

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestNotifyRoutes(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	eng, err := flow.NewEngine(ctx, cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(result flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	must(eng.CreateWorkstream(ctx, "operator", "", "other", flow.PartialLimits{}))
	must(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
	must(eng.SyncBacklog(ctx, "pat", "", "other", []flow.BacklogItem{{Ref: "ACME-2", Title: "Other", Owner: "pat"}, {Ref: "ACME-3", Title: "Claim", Owner: "pat"}}))
	for _, id := range []string{"I1", "I2"} {
		must(eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: id}, flow.AskAnswer, "Example question", "pat"))
	}
	runToken := must(eng.ClaimPlan(ctx, "pat", "", "planner", "other", "I3")).RunToken
	if runToken == "" {
		t.Fatal("test needs a live run token")
	}
	issuer := oidctest.New(t)
	server := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
		Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
	}}})
	server.Ready(eng, storage)
	open := api.NewService()
	open.Ready(eng, storage)
	const path = "/v1/workstreams/default/notify"
	check := func(service *api.Service, route, actor, token string, want int, guard bool) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(`not a JSON body`))
		if actor != "" {
			req.Header.Set(api.HeaderActor, actor)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		service.ServeHTTP(response, req)
		if response.Code != want || (guard && !strings.Contains(response.Body.String(), "notify requires an in-process loop")) {
			t.Fatalf("%s as %q: got %d %s; want %d (guard: %t)", route, actor, response.Code, response.Body, want, guard)
		}
	}
	for _, route := range []string{path + "/batch", path + "/record", "/v1/team-notify/candidates", "/v1/team-notify/ended", "/v1/team-notify/record"} {
		check(server, route, "", "", http.StatusUnauthorized, false)
		check(server, route, "", runToken, http.StatusForbidden, false)
		check(open, route, "", "", http.StatusForbidden, true)
		check(open, route, "", runToken, http.StatusForbidden, false)
		for _, actor := range []string{"pat", "operator", "instance"} {
			token := oidctest.Sign(t, "RS256", "first", map[string]any{
				"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": actor + "-id", "preferred_username": actor,
			})
			check(server, route, actor, token, http.StatusForbidden, true)
			check(open, route, actor, token, http.StatusForbidden, true)
		}
	}
	client := &api.Client{BaseURL: "http://127.0.0.1", Actor: "instance", HTTP: api.LocalHTTP(server)}
	for _, suffix := range []string{"/batch", "/record"} {
		if err := client.Post(ctx, path+suffix, "", nil, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("local %s without body: %v", suffix, err)
		}
	}
	var batch api.NotifyBatchResponse
	if err := client.Post(ctx, path+"/batch", "", struct{}{}, &batch); err != nil || batch.Workstream != "default" || len(batch.Waits) != 1 || batch.Waits[0].Wait != "ask:F1" {
		t.Fatalf("local batch: %+v, %v", batch, err)
	}
	valid := flow.NotifiedPair{Wait: batch.Waits[0].Wait, Person: batch.Waits[0].Person}
	missingActor := *client
	missingActor.Actor = ""
	if err := missingActor.Post(ctx, path+"/record", "", api.NotifyRecordRequest{Waits: []flow.NotifiedPair{valid}}, nil); flow.CodeOf(err) != flow.CodeInvalid {
		t.Fatalf("record without actor: %v", err)
	}
	tooMany := make([]flow.NotifiedPair, 1001)
	for index := range tooMany {
		tooMany[index] = valid
	}
	for _, body := range []any{
		api.NotifyRecordRequest{Waits: tooMany},
		api.NotifyRecordRequest{Waits: []flow.NotifiedPair{{Wait: "ask:F2", Person: "pat"}}},
		api.NotifyRecordRequest{Waits: []flow.NotifiedPair{{Wait: "ask:F99", Person: "pat"}}},
		api.NotifyRecordRequest{Waits: []flow.NotifiedPair{{Wait: valid.Wait}}},
		api.NotifyRecordRequest{Waits: []flow.NotifiedPair{{Wait: valid.Wait, Person: strings.Repeat("x", 1<<20)}}},
		map[string]any{"waits": []flow.NotifiedPair{valid}, "extra": true},
	} {
		if err := client.Post(ctx, path+"/record", "", body, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("invalid record (%T): %v", body, err)
		}
	}
	for _, key := range []string{"ask:", "review:S1", "review:S1@0", "review:S1@+1", "invalid:F1"} {
		body := api.NotifyRecordRequest{Waits: []flow.NotifiedPair{valid, {Wait: key, Person: "pat"}}}
		if err := client.Post(ctx, path+"/record", "", body, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("invalid key %q: %v", key, err)
		}
	}
	must(eng.ResolveFlag(ctx, "pat", "", "F1", "Example answer"))
	for round := range 2 {
		var result flow.Result
		if err := client.Post(ctx, path+"/record", "", api.NotifyRecordRequest{Waits: []flow.NotifiedPair{valid, valid}}, &result); err != nil || len(result.Events) != 1-round {
			t.Fatalf("local record %d: %+v, %v", round, result, err)
		}
	}
	var events []flow.Event
	if err := client.Get(ctx, "/v1/events", &events); err != nil {
		t.Fatal(err)
	}
	var recorded []string
	for _, event := range events {
		if event.Type == flow.EvWaitsNotified {
			if event.Actor != "instance" {
				t.Fatal(event.Actor)
			}
			recorded = append(recorded, string(event.Data))
		}
	}
	if !reflect.DeepEqual(recorded, []string{`{"waits":[{"wait":"ask:F1","person":"pat"}]}`}) {
		t.Fatal(recorded)
	}
}
