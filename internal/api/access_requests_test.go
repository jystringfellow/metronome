package api_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestAccessRequestHTTP(t *testing.T) {
	cfg := flow.DefaultConfig()
	cfg.SignIn = true
	cfg.Operators = []string{"ops"}
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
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
	must(eng.CreateWorkstream(t.Context(), "pat", "", "team", flow.PartialLimits{}))
	must(eng.AddOwner(t.Context(), "ops", "", "team", "pat"))
	must(eng.AddCollaborator(t.Context(), "pat", "", "team", "sam"))
	must(eng.SyncBacklog(t.Context(), "pat", "", "team", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
	claim := must(eng.ClaimPlan(t.Context(), "pat", "", "runner", "team", "I1"))
	issuer := oidctest.New(t)
	tokens := map[string]string{}
	for _, actor := range []string{"pat", "ops", "sam", "reader", "stranger"} {
		tokens[actor] = oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": actor + "-id", "preferred_username": actor})
	}
	svc := api.NewService(api.AuthOptions{
		Authenticator:  oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}},
		AnonymousReads: true,
	})
	svc.Ready(eng, storage)
	do := func(method, path, actor, body, token string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set(api.HeaderRequestID, method+path+actor+body)
		if token == "" {
			token = tokens[actor]
		}
		if token != "" && token != "-" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s as %s: %d != %d: %s", method, path, actor, rec.Code, want, rec.Body)
		}
		return rec
	}
	list := func(actor string) api.AccessRequestsResponse {
		t.Helper()
		var out api.AccessRequestsResponse
		if err := json.Unmarshal(do("GET", "/v1/workstreams/team/access", actor, "", "", 200).Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	const base = "/v1/workstreams/team/access"
	do("POST", base+"/request", "reader", `{"message":"I review docs."}`, "", 200)
	do("POST", base+"/request", "reader", `{"message":"ghp_`+strings.Repeat("x", 36)+`"}`, "", 400)
	do("POST", base+"/request", "reader", `{"message":"`+strings.Repeat("x", flow.AccessTextLimit+1)+`"}`, "", 400)
	do("POST", base+"/request", "", `{}`, "none", 401)
	do("POST", base+"/request", "pat", "", claim.RunToken, 403)
	do("POST", base+"/A1/approve", "pat", "", claim.RunToken, 403)

	if owner := list("pat"); !owner.CanDecide || len(owner.Requests) != 1 || owner.Requests[0].Message != "I review docs." {
		t.Fatalf("owner list = %+v", owner)
	}
	if mine := list("reader"); mine.CanDecide || len(mine.Requests) != 1 || mine.Requests[0].Status != flow.AccessPending {
		t.Fatalf("requester list = %+v", mine)
	}
	if other := list("stranger"); other.CanDecide || len(other.Requests) != 0 {
		t.Fatalf("stranger list = %+v", other)
	}
	do("GET", base, "", "", "none", 401)
	var board api.Board
	if err := json.Unmarshal(do("GET", "/v1/board?workstream=team", "", "", "-", 200).Body.Bytes(), &board); err != nil {
		t.Fatal(err)
	}
	if view := board.Workstreams[0]; strings.Join(view.AccessRequesters, ",") != "reader" || view.AccessPending != 1 {
		t.Fatalf("board summary = %v %d", view.AccessRequesters, view.AccessPending)
	}
	if body := do("GET", "/v1/board?workstream=team", "", "", "-", 200).Body.String(); strings.Contains(body, "I review docs.") {
		t.Fatal("board exposed the request message")
	}

	var events []flow.Event
	if err := json.Unmarshal(do("GET", "/v1/events", "stranger", "", "", 200).Body.Bytes(), &events); err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == flow.EvAccessRequested && strings.Contains(string(event.Data), "I review docs.") {
			t.Fatal("a person who cannot decide read the request message from the event feed")
		}
	}
	if err := json.Unmarshal(do("GET", "/v1/events", "pat", "", "", 200).Body.Bytes(), &events); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(events[len(events)-1].Data), "I review docs.") {
		t.Fatalf("owner cannot read the message: %s", events[len(events)-1].Data)
	}

	do("POST", base+"/A1/approve", "sam", "", "", 403)
	do("POST", base+"/A1/decline", "stranger", "", "", 403)
	do("POST", base+"/A1/withdraw", "stranger", "", "", 403)
	var approved flow.Result
	if err := json.Unmarshal(do("POST", base+"/A1/approve", "pat", "", "", 200).Body.Bytes(), &approved); err != nil {
		t.Fatal(err)
	}
	if len(approved.Events) != 2 || approved.Events[0].Type != flow.EvAccessApproved || approved.Events[1].Type != flow.EvCollaboratorAdded {
		t.Fatalf("approve = %+v", approved.Events)
	}
	var collaborators api.CollaboratorsResponse
	if err := json.Unmarshal(do("GET", "/v1/workstreams/team/collaborators", "pat", "", "", 200).Body.Bytes(), &collaborators); err != nil {
		t.Fatal(err)
	}
	if strings.Join(collaborators.Collaborators, ",") != "reader,sam" {
		t.Fatal(collaborators)
	}
	if mine := list("reader"); mine.Requests[0].Status != flow.AccessApproved {
		t.Fatalf("requester list = %+v", mine)
	}

	do("POST", base+"/request", "stranger", "", "", 200)
	do("POST", base+"/A2/decline", "ops", `{"reason":"Not yet."}`, "", 200)
	if mine := list("stranger"); len(mine.Requests) != 1 || mine.Requests[0].Status != flow.AccessDeclined || mine.Requests[0].Reason != "Not yet." {
		t.Fatalf("declined list = %+v", mine)
	}
	do("POST", base+"/request", "stranger", `{"message":"Please?"}`, "", 409)
}
