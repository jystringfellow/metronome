package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestCriteriaRevisionAPI(t *testing.T) {
	ctx := context.Background()
	storage := store.NewMemory()
	engine, err := flow.NewEngine(ctx, flow.DefaultConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "acme#1", Title: "Example", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Slice", Repo: "acme/app", Criteria: []string{"old"}}}}}))
	must(engine.StartPlan(ctx, "pat", "", "", "I1"))
	must(engine.ApprovePlan(ctx, "pat", "", "I1", nil))
	service := api.NewService()
	service.Ready(engine, storage)
	server := httptest.NewServer(service)
	defer server.Close()
	client := api.Client{BaseURL: server.URL, Actor: "pat"}
	revision := int64(0)
	req := flow.ReviseCriteriaRequest{Target: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, Revision: &revision, Criteria: []string{"current"}, Reason: "correct"}
	// Custom request decoding must retain the API's unknown-field rejection.
	before := engine.LastSeq()
	if err := client.Post(ctx, "/v1/criteria/revise", "", map[string]any{
		"target": req.Target, "revision": revision, "criteria": req.Criteria, "reason": req.Reason, "unexpected": true,
	}, nil); flow.CodeOf(err) != flow.CodeInvalid || engine.LastSeq() != before {
		t.Fatal("unknown fields were accepted or changed state", err)
	}
	client.Actor = "operator"
	if err := client.Post(ctx, "/v1/criteria/revise", "", req, nil); flow.CodeOf(err) != flow.CodeForbidden {
		t.Fatal(err)
	}
	client.Actor = "pat"
	for _, field := range []string{"reason", "criterion"} {
		oversized := req
		if field == "reason" {
			oversized.Reason = strings.Repeat("界", 2001)
		} else {
			oversized.Criteria = []string{strings.Repeat("界", 1001)}
		}
		if err := client.Post(ctx, "/v1/criteria/revise", "edit", oversized, nil); flow.CodeOf(err) != flow.CodeInvalid || engine.LastSeq() != before {
			t.Fatal("oversized "+field, err)
		}
	}
	var result flow.Result
	if err := client.Post(ctx, "/v1/criteria/revise", "edit", req, &result); err != nil || len(result.Events) != 1 {
		t.Fatal(result, err)
	}
	if err := client.Post(ctx, "/v1/criteria/revise", "", req, nil); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatal(err)
	}
	claimResult, err := engine.Claim(ctx, "runner", "", "runner", "", "I1.1")
	if err != nil {
		t.Fatal(err)
	}
	var brief api.Brief
	if err := client.Get(ctx, "/v1/runs/R1/brief", &brief); err != nil || brief.Slice.CriteriaRevision != 1 || brief.Slice.CriteriaRevisedBy != "pat" || brief.Slice.Criteria[0] != "current" {
		t.Fatal(brief, err)
	}
	client.Token = func(context.Context) (string, error) { return claimResult.RunToken, nil }
	if err := client.Post(ctx, "/v1/criteria/revise", "", req, nil); flow.CodeOf(err) != flow.CodeForbidden {
		t.Fatal(err)
	}
}

// Send raw bodies: json.Marshal would replace the invalid bytes before HTTP sees them.
func TestCriteriaRevisionRejectsRawInvalidUTF8(t *testing.T) {
	issuer := oidctest.New(t)
	token := oidctest.Sign(t, "RS256", "first", map[string]any{
		"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": "pat-id", "preferred_username": "pat",
	})
	for _, target := range []flow.Subject{{Kind: flow.SubjectSlice, ID: "I1.1"}, {Kind: flow.SubjectItem, ID: "I1"}} {
		for _, field := range []string{"criterion", "reason"} {
			t.Run(string(target.Kind)+"/"+field, func(t *testing.T) {
				storage := store.NewMemory()
				engine, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), storage, nil)
				if err != nil {
					t.Fatal(err)
				}
				must := func(_ flow.Result, err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				must(engine.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{{Ref: "acme#1", Title: "Example", Owner: "pat", Criteria: []string{"original item"}, Slices: []flow.SliceSpec{{Title: "Slice", Repo: "acme/app", Criteria: []string{"original slice"}}}}}))
				must(engine.StartPlan(t.Context(), "pat", "", "", "I1"))
				must(engine.ApprovePlan(t.Context(), "pat", "", "I1", nil))
				service := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}}})
				service.Ready(engine, storage)
				server := httptest.NewServer(service)
				defer server.Close()
				before := engine.LastSeq()
				criterion, reason := "current criterion", "correction"
				if field == "criterion" {
					criterion = "invalid \xff"
				} else {
					reason = "invalid \xff"
				}
				body := `{"target":{"kind":"` + string(target.Kind) + `","id":"` + target.ID + `"},"revision":0,"criteria":["` + criterion + `"],"reason":"` + reason + `"}`
				request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/criteria/revise", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Authorization", "Bearer "+token)
				request.Header.Set(api.HeaderActor, "pat")
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set(api.HeaderRequestID, "utf8-edit")
				response, err := server.Client().Do(request)
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				data, err := io.ReadAll(response.Body)
				if err != nil {
					t.Fatal(err)
				}
				if response.StatusCode != http.StatusBadRequest {
					t.Errorf("status %d, want 400: %s", response.StatusCode, data)
				}
				var failure struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				}
				if err := json.Unmarshal(data, &failure); err != nil || failure.Code != string(flow.CodeInvalid) || !strings.Contains(failure.Message, "UTF-8") {
					t.Errorf("invalid UTF-8 response: %s (%v)", data, err)
				}
				if engine.LastSeq() != before {
					t.Error("malformed request appended an event")
				}
				engine.View(func(s *flow.State) {
					item, slice := s.Items["I1"], s.Slices["I1.1"]
					if item.CriteriaRevision != 0 || slice.CriteriaRevision != 0 || len(item.CriteriaHistory) != 0 || len(slice.CriteriaHistory) != 0 || item.Criteria[0] != "original item" || slice.Criteria[0] != "original slice" {
						t.Error("malformed request changed criteria state")
					}
				})
				// A genuine replacement character is valid Unicode, unlike a decoder substitution.
				revision := int64(0)
				valid := flow.ReviseCriteriaRequest{Target: target, Revision: &revision, Criteria: []string{"café �\n\tcomplete"}, Reason: "修正 �"}
				client := api.Client{BaseURL: server.URL, Actor: "pat", HTTP: server.Client(), Token: func(context.Context) (string, error) { return token, nil }}
				var result flow.Result
				if err := client.Post(t.Context(), "/v1/criteria/revise", "utf8-edit", valid, &result); err != nil || len(result.Events) != 1 {
					t.Fatal("valid Unicode or rejected-request retry failed", result, err)
				}
				var change flow.CriteriaChange
				if err := json.Unmarshal(result.Events[0].Data, &change); err != nil || change.Revision != 1 || change.Criteria[0] != valid.Criteria[0] || change.Reason != valid.Reason {
					t.Fatal("valid Unicode was not preserved", change, err)
				}
			})
		}
	}
}

func TestCriteriaSyncAuthenticatedAuthorization(t *testing.T) {
	issuer := oidctest.New(t)
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	cfg.CriteriaSyncActor = "poller"
	cfg.ServiceActors = map[string]bool{"intake": true}
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(eng.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{{Ref: "acme#1", Title: "Example", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Slice", Repo: "acme/app", Criteria: []string{"old"}}}}}))
	must(eng.StartPlan(t.Context(), "pat", "", "", "I1"))
	must(eng.ApprovePlan(t.Context(), "pat", "", "I1", nil))
	must(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "abc"))
	eng.View(func(s *flow.State) { s.Workstreams["default"].Owners = []string{"workstream-owner"} })
	revision := int64(0)
	must(eng.ReviseCriteria(t.Context(), "pat", "", flow.ReviseCriteriaRequest{Target: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, Revision: &revision, Criteria: []string{"current"}, Reason: "correct"}))
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}}})
	svc.Ready(eng, storage)
	server := httptest.NewServer(svc)
	defer server.Close()
	client := func(who, header string) api.Client {
		token := oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": who + "-id", "preferred_username": who})
		return api.Client{BaseURL: server.URL, Actor: header, ExplicitActor: true, Token: func(context.Context) (string, error) { return token, nil }}
	}
	req := flow.CriteriaPRSyncedRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, Revision: 1, CommentID: "genuine-review"}
	seq := eng.LastSeq()
	for _, who := range []string{"pat", "outsider", "github", "intake", "workstream-owner"} {
		c := client(who, who)
		if err := c.Post(t.Context(), "/v1/github/criteria-synced", "ack", req, nil); flow.CodeOf(err) != flow.CodeForbidden {
			t.Fatal(who, err)
		}
	}
	for _, who := range []string{"outsider", "poller"} {
		c := client(who, "operator")
		if err := c.Post(t.Context(), "/v1/github/criteria-synced", "ack", req, nil); flow.CodeOf(err) != flow.CodeForbidden {
			t.Fatal("mismatched header", who, err)
		}
	}
	if seq != eng.LastSeq() {
		t.Fatal("refused acknowledgement wrote events")
	}
	eng.View(func(s *flow.State) {
		sl := s.SliceView("I1.1")
		if len(sl.PendingCriteriaSync) != 1 || len(sl.CriteriaSyncComments) != 0 {
			t.Fatal("refused ack hid review", sl)
		}
		counted, err := github.Counted(github.Comment{ID: "genuine-review", Author: github.Author{Login: "reviewer", Person: true}, Body: "/metronome fix"}, flow.DefaultReviewSettings(), sl, &github.Activity{Viewer: "poller"}, func(string) (bool, error) { return true, nil })
		if err != nil || !counted {
			t.Fatal("refused ack suppressed genuine review", err)
		}
	})
	req.CommentID = "notice"
	for _, who := range []string{"poller", "operator"} {
		c := client(who, who)
		var result flow.Result
		if err := c.Post(t.Context(), "/v1/github/criteria-synced", "ack-"+who, req, &result); err != nil {
			t.Fatal(who, err)
		}
		if err := c.Post(t.Context(), "/v1/github/criteria-synced", "ack-"+who, req, &result); err != nil || !result.Duplicate {
			t.Fatal("retry", result, err)
		}
		other := client("pat", "pat")
		if err := other.Post(t.Context(), "/v1/github/criteria-synced", "ack-"+who, req, nil); flow.CodeOf(err) != flow.CodeForbidden {
			t.Fatal("unauthorized replay", err)
		}
		if who == "poller" {
			revision = 1
			must(eng.ReviseCriteria(t.Context(), "pat", "", flow.ReviseCriteriaRequest{Target: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, Revision: &revision, Criteria: []string{"newest"}, Reason: "correct again"}))
			req.Revision = 2
		}
	}
}
