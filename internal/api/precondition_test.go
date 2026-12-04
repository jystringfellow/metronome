package api_test

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestPlanWriteHTTPPreconditions(t *testing.T) {
	const startPath, dropPath = "/v1/plan/start", "/v1/items/I1/plan/drop"
	for _, path := range []string{startPath, dropPath} {
		t.Run(path, func(t *testing.T) {
			engine, _ := boardEngine(t)
			ctx := t.Context()
			must := boardRequireResult(t)
			server := httptest.NewServer(api.Handler(engine))
			defer server.Close()
			client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
			must(engine.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{
				{Ref: "ACME-1", Title: "Export", Owner: "pat"}, {Ref: "ACME-2", Title: "Import", Owner: "pat"},
			}))
			must(engine.Assign(ctx, "pat", "assign", "I2", "desk"))
			must(engine.StartPlan(ctx, "pat", "legacy-start", "", "I2"))
			must(engine.DropPlan(ctx, "pat", "legacy-drop", "I2"))
			must(engine.CreateWorkstream(ctx, "operator", "management", "team", flow.PartialLimits{}))
			must(engine.AddRule(flow.WithAuth(ctx, "https://example.com", "pat-subject"), "pat", "rule", "default", flow.RuleSpec{Trigger: flow.EvItemDone}))
			must(engine.TickRequest(ctx, "tick"))
			body := map[string]any{"expected_status": flow.ItemReady, "expected_revision": 0, "expected_plan_run": ""}
			if path == startPath {
				body["item_id"] = "I1"
				body["expected_authored"] = &flow.PlanStartAuthored{}
			} else {
				must(engine.ClaimPlan(ctx, "planner", "", "laptop", "", "I1"))
				engine.View(func(state *flow.State) {
					body["expected_status"] = state.Items["I1"].Status
					body["expected_plan_run"] = state.Items["I1"].PlanRunID
				})
			}
			refuse := func(code int, route, actor, key string, payload any) {
				t.Helper()
				seq := engine.LastSeq()
				caller := client
				caller.Actor = actor
				err := caller.Post(ctx, route, key, payload, nil)
				var status *api.StatusError
				if !errors.As(err, &status) || status.Code != code || engine.LastSeq() != seq {
					t.Fatalf("POST %s (%s, %v): want %d and no append, got %v and %v", route, key, payload, code, err, engine.EventsAfter(seq, 0))
				}
			}
			wrong := map[string]any{"expected_status": flow.ItemDropped, "expected_revision": 42, "expected_plan_run": "R99"}
			for field, value := range wrong {
				changed := maps.Clone(body)
				changed[field] = value
				refuse(409, path, "pat", "stale", changed)
			}
			refuse(400, path, "pat", "unknown", map[string]any{"expected_run": "R1"})
			if path == startPath {
				for _, field := range []string{"expected_status", "expected_revision", "expected_plan_run", "expected_authored"} {
					refuse(400, path, "pat", "missing", map[string]any{field: body[field]})
					for _, id := range []string{"", " \t"} {
						refuse(400, path, "pat", "empty", map[string]any{"item_id": id, field: body[field]})
					}
				}
			}
			for _, key := range []string{"legacy-start", "legacy-drop", "assign", "management"} {
				refuse(409, path, "pat", key, body)
			}
			for _, key := range []string{"tick", "rule"} {
				refuse(403, path, "pat", key, body)
			}
			var first, retry flow.Result
			if err := client.Post(ctx, path, "confirmed", body, &first); err != nil {
				t.Fatal(err)
			}
			seq := engine.LastSeq()
			if err := client.Post(ctx, path, "confirmed", body, &retry); err != nil || !retry.Duplicate || !reflect.DeepEqual(first.Events, retry.Events) || engine.LastSeq() != seq {
				t.Fatal(first, retry, err)
			}
			refuse(409, path, "sam", "confirmed", body)
			for field, value := range wrong {
				changed := maps.Clone(body)
				changed[field] = value
				refuse(409, path, "pat", "confirmed", changed)
				delete(changed, field)
				refuse(409, path, "pat", "confirmed", changed)
			}
			if path == startPath {
				for field, value := range map[string]any{"item_id": "I2", "workstream": "default", "expected_authored": &flow.PlanStartAuthored{Propose: true}} {
					changed := maps.Clone(body)
					changed[field] = value
					refuse(409, path, "pat", "confirmed", changed)
				}
				refuse(409, dropPath, "pat", "confirmed", map[string]any{"expected_status": flow.ItemPlanning})
			} else {
				refuse(409, "/v1/items/I2/plan/drop", "pat", "confirmed", body)
				refuse(409, startPath, "pat", "confirmed", map[string]any{"item_id": "I1", "expected_status": flow.ItemReady})
			}
		})
	}
}

func TestPlanWriteHTTPLegacyCompatibility(t *testing.T) {
	for _, mode := range []string{"bodyless", "empty object", "omitted", "authored-only"} {
		t.Run(mode, func(t *testing.T) {
			engine, _ := boardEngine(t)
			ctx := t.Context()
			server := httptest.NewServer(api.Handler(engine))
			defer server.Close()
			client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
			boardRequireResult(t)(engine.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
			var start, drop any
			switch mode {
			case "empty object":
				start, drop = struct{}{}, struct{}{}
			case "omitted":
				start = api.PlanStartRequest{ItemID: "I1"}
			case "authored-only":
				start = api.PlanStartRequest{ItemID: "I1", ExpectedAuthored: &flow.PlanStartAuthored{}}
			}
			post := func(path, key, kind string, body any) flow.Result {
				t.Helper()
				var result flow.Result
				err := client.Post(ctx, path, key, body, &result)
				if err != nil || len(result.Events) != 1 || result.Events[0].Type != kind || string(result.Events[0].Data) != `{"item_id":"I1"}` {
					t.Fatal(result, err)
				}
				return result
			}
			first := post("/v1/plan/start", "start", flow.EvPlanStarted, start)
			seq := engine.LastSeq()
			retry := post("/v1/plan/start", "start", flow.EvPlanStarted, api.PlanStartRequest{ItemID: "I1", ExpectedAuthored: &flow.PlanStartAuthored{}})
			if !retry.Duplicate || !reflect.DeepEqual(first.Events, retry.Events) || engine.LastSeq() != seq {
				t.Fatal(first, retry)
			}
			post("/v1/items/I1/plan/drop", "drop", flow.EvPlanDropped, drop)
		})
	}
}

func TestPlanDropHTTPPreconditionsAfterLeaseExpiry(t *testing.T) {
	cfg := operatedConfig()
	for _, test := range []struct {
		name   string
		delay  time.Duration
		status flow.ItemStatus
		events []string
	}{
		{"close only", cfg.Lease, flow.ItemPlanning, []string{flow.EvRunClosed}},
		{"close and park", cfg.Lease + cfg.StallTimeout, flow.ItemReady, []string{flow.EvRunClosed, flow.EvItemParked}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
			engine, err := flow.NewEngine(ctx, cfg, store.NewMemory(), func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			must := boardRequireResult(t)
			must(engine.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
			must(engine.ClaimPlan(ctx, "planner", "", "laptop", "", "I1"))
			var item flow.Item
			engine.View(func(state *flow.State) { item = state.ItemView("I1") })
			if item.Status != flow.ItemPlanning || item.PlanRunID == "" {
				t.Fatalf("want an open planning claim, got %s with run %q", item.Status, item.PlanRunID)
			}
			now = now.Add(test.delay)
			server := httptest.NewServer(api.Handler(engine))
			defer server.Close()
			client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
			seq := engine.LastSeq()
			wantPreconditionConflict(t, client.Post(ctx, "/v1/items/I1/plan/drop", "stale", api.PlanDropRequest{
				PlanPreconditions: flow.PlanPreconditions{ExpectedPlanRun: &item.PlanRunID, ExpectedStatus: &item.Status},
			}, nil))
			events := engine.EventsAfter(seq, 0)
			var types []string
			for _, event := range events {
				types = append(types, event.Type)
			}
			if !reflect.DeepEqual(types, test.events) {
				t.Fatalf("want only housekeeping events %v, got %v", test.events, types)
			}
			var closed struct {
				RunID  string `json:"run_id"`
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(events[0].Data, &closed); err != nil || closed.RunID != item.PlanRunID || closed.Reason != flow.CloseLeaseExpired {
				t.Fatalf("want expiry of %s, got %s (%v)", item.PlanRunID, events[0].Data, err)
			}
			if test.status == flow.ItemReady {
				var parked struct {
					ItemID string `json:"item_id"`
				}
				if err := json.Unmarshal(events[1].Data, &parked); err != nil || parked.ItemID != item.ID {
					t.Fatalf("want park of %s, got %s (%v)", item.ID, events[1].Data, err)
				}
			}
			engine.View(func(state *flow.State) {
				current := state.ItemView(item.ID)
				if current.Status != test.status || current.PlanRunID != "" {
					t.Errorf("want %s with no open planning run, got %s with run %q", test.status, current.Status, current.PlanRunID)
				}
			})
		})
	}
}

func TestPlanDropHTTPPreconditionUsesDeclinedProposalRevision(t *testing.T) {
	engine, _ := boardEngine(t)
	ctx := t.Context()
	must := boardRequireResult(t)
	must(engine.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	must(engine.StartPlan(ctx, "pat", "", "", "I1"))
	must(engine.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, ""))
	var revision int64
	engine.View(func(state *flow.State) { revision = state.Items["I1"].ProposalRevision })
	must(engine.SendBackPlanAtRevision(ctx, "pat", "", "I1", "Needs detail", &revision))
	server := httptest.NewServer(api.Handler(engine))
	defer server.Close()
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	const path = "/v1/items/I1/plan/drop"
	seq := engine.LastSeq()
	wantPreconditionConflict(t, client.Post(ctx, path, "stale", json.RawMessage(`{"expected_revision":0}`), nil))
	if engine.LastSeq() != seq {
		t.Fatal(engine.EventsAfter(seq, 0))
	}
	if err := client.Post(ctx, path, "drop", api.PlanDropRequest{PlanPreconditions: flow.PlanPreconditions{ExpectedRevision: &revision}}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPlanStartHTTPPreconditionUsesParkedProposalRevision(t *testing.T) {
	ctx := t.Context()
	cfg := operatedConfig()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	engine, err := flow.NewEngine(ctx, cfg, store.NewMemory(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	must := boardRequireResult(t)
	must(engine.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	must(engine.StartPlan(ctx, "pat", "", "", "I1"))
	must(engine.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, ""))
	var revision int64
	engine.View(func(state *flow.State) { revision = state.Items["I1"].ProposalRevision })
	must(engine.SendBackPlanAtRevision(ctx, "pat", "", "I1", "Needs detail", &revision))
	must(engine.ClaimPlan(ctx, "planner", "", "laptop", "", "I1"))
	now = now.Add(cfg.Lease + cfg.StallTimeout)
	must(engine.Tick(ctx))
	var parked flow.Item
	engine.View(func(state *flow.State) { parked = state.ItemView("I1") })
	if parked.Status != flow.ItemReady || parked.PlanRunID != "" || len(parked.Proposal) != 0 || revision == 0 || parked.ProposalRevision != revision {
		t.Fatal(parked)
	}
	server := httptest.NewServer(api.Handler(engine))
	defer server.Close()
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	var expectedRevision int64
	request := api.PlanStartRequest{ItemID: "I1", PlanPreconditions: flow.PlanPreconditions{
		ExpectedStatus: &parked.Status, ExpectedRevision: &expectedRevision, ExpectedPlanRun: &parked.PlanRunID,
	}}
	seq := engine.LastSeq()
	wantPreconditionConflict(t, client.Post(ctx, "/v1/plan/start", "stale", request, nil))
	if engine.LastSeq() != seq {
		t.Fatal(engine.EventsAfter(seq, 0))
	}
	expectedRevision = revision
	var result flow.Result
	if err := client.Post(ctx, "/v1/plan/start", "current", request, &result); err != nil || len(result.Events) != 1 || result.Events[0].Type != flow.EvPlanStarted {
		t.Fatal(result, err)
	}
}

func TestItemWriteHTTPPreconditions(t *testing.T) {
	for _, mode := range []string{"owner", "conditioned release", "bodyless release", "empty release"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			engine, err := flow.NewEngine(ctx, operatedConfig(), store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(api.Handler(engine))
			defer server.Close()
			client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
			must := func(_ flow.Result, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			post := func(path, id string, body any) flow.Result {
				t.Helper()
				var result flow.Result
				if err := client.Post(ctx, path, id, body, &result); err != nil {
					t.Fatal(err)
				}
				return result
			}
			tier := 2
			must(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: &tier}}))
			const path = "/v1/items/I1/"
			if mode == "owner" {
				for _, test := range []struct{ route, payload, unknown string }{
					{"assign", `{"runner":"deploy","expected_owner":"pat"}`, "expected_owner"},
					{"unassign", `{"expected_wait":{"kind":"unclaimed"}}`, "expected_wait"},
					{"owner", `{"owner":"sam","expected_owne":"pat"}`, "expected_owne"},
					{"release-done", `{"expected_wait":{"kind":"unclaimed","runner":"deploy"}}`, "runner"},
				} {
					before := engine.LastSeq()
					err := client.Post(ctx, path+test.route, "", json.RawMessage(test.payload), nil)
					var status *api.StatusError
					if !errors.As(err, &status) || status.Code != 400 || !strings.Contains(err.Error(), `unknown field "`+test.unknown+`"`) || engine.LastSeq() != before {
						t.Fatal(err)
					}
				}
				body := json.RawMessage(`{"owner":"sam","expected_owner":"pat"}`)
				first := post(path+"owner", "change", body)
				duplicate := post(path+"owner", "change", body)
				if !duplicate.Duplicate || !reflect.DeepEqual(first.Events, duplicate.Events) {
					t.Fatal(first, duplicate)
				}
				wantPreconditionConflict(t, client.Post(ctx, path+"owner", "other", body, nil))
				var status *api.StatusError
				if err := client.Post(ctx, path+"owner", "legacy", api.ItemOwnerRequest{Owner: "lee"}, nil); !errors.As(err, &status) || status.Code != 403 {
					t.Fatal(err)
				}
				return
			}
			must(engine.StartPlan(ctx, "pat", "", "", "I1"))
			must(engine.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, ""))
			must(engine.ApprovePlan(ctx, "pat", "", "I1", &tier))
			must(engine.Claim(ctx, "builder", "", "builder", "", "I1.1"))
			must(engine.Submit(ctx, "builder", "", "R1", "export"))
			must(engine.PROpened(ctx, "github", "", "I1.1", "acme/app", 7, "head"))
			must(engine.PRMerged(ctx, "github", "", "I1.1", "pat"))
			wait := api.ReleaseDoneRequest{ExpectedWait: &flow.ReleaseWaitRef{Kind: "unclaimed"}}
			var body any
			if mode == "conditioned release" {
				body = wait
			} else if mode == "empty release" {
				body = struct{}{}
			}
			must(engine.RaiseFlag(ctx, "outsider", "flag", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskVerify, "Verify?", "outsider"))
			outsider := client
			outsider.Actor = "outsider"
			before := engine.LastSeq()
			var unauthorized flow.Result
			wantItemWriteForbidden(t, engine, before, outsider.Post(ctx, path+"release-done", "flag", body, &unauthorized))
			first := post(path+"release-done", "finish", body)
			wantItemWriteForbidden(t, engine, engine.LastSeq(), outsider.Post(ctx, path+"release-done", "finish", body, &unauthorized))
			if unauthorized.Duplicate || len(unauthorized.Events) != 0 {
				t.Fatal(unauthorized)
			}
			for _, event := range first.Events {
				if event.Type != flow.EvReleaseDone {
					continue
				}
				var recorded api.ReleaseDoneRequest
				if err := json.Unmarshal(event.Data, &recorded); err != nil {
					t.Fatal(err)
				}
				if mode == "conditioned release" {
					if !reflect.DeepEqual(recorded, wait) {
						t.Fatal(string(event.Data))
					}
					duplicate := post(path+"release-done", "finish", wait)
					if !duplicate.Duplicate || !reflect.DeepEqual(first.Events, duplicate.Events) {
						t.Fatal(first, duplicate)
					}
					wantPreconditionConflict(t, client.Post(ctx, "/v1/items/I2/release-done", "finish", wait, nil))
					wait.ExpectedWait.RunID = "R2"
				} else if strings.Contains(string(event.Data), `"expected_wait"`) {
					t.Fatal(string(event.Data))
				}
				wantPreconditionConflict(t, client.Post(ctx, path+"release-done", "finish", wait, nil))
				return
			}
			t.Fatal("missing release_done", first)
		})
	}
}

func wantItemWriteForbidden(t *testing.T, engine *flow.Engine, before int64, err error) {
	t.Helper()
	var status *api.StatusError
	if !errors.As(err, &status) || status.Code != http.StatusForbidden || engine.LastSeq() != before {
		t.Fatalf("want 403 with unchanged sequence %d, got %v at %d", before, err, engine.LastSeq())
	}
}

func TestReleaseDoneHTTPAuthorization(t *testing.T) {
	for _, scenario := range []struct {
		actor         string
		signoff, past bool
	}{
		{actor: "pat"}, {actor: "approver"}, {actor: "operator"},
		{actor: "pat", signoff: true}, {actor: "operator", signoff: true}, {actor: "approver", past: true},
	} {
		name := scenario.actor
		if scenario.signoff {
			name += "/signoff"
		}
		if scenario.past {
			name += "/expired"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now()
			cfg := operatedConfig()
			storage := store.NewMemory()
			engine, err := flow.NewEngine(ctx, cfg, storage, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			must := boardRequireResult(t)
			must(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: new(2)}}))
			must(engine.StartPlan(ctx, "pat", "", "", "I1"))
			must(engine.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, "approver"))
			must(engine.ApprovePlan(ctx, "pat", "", "I1", new(2)))
			must(engine.Claim(ctx, "builder", "", "builder", "", "I1.1"))
			must(engine.Submit(ctx, "builder", "", "R1", "export"))
			must(engine.PROpened(ctx, "github", "", "I1.1", "acme/app", 7, "head"))
			must(engine.PRMerged(ctx, "github", "", "I1.1", "pat"))
			claim, err := engine.ClaimRelease(ctx, "pat", "", flow.ReleaseClaimRequest{Runner: "deploy", Item: "I1"})
			must(claim, err)
			if claim.RunToken == "" {
				t.Fatal("release claim did not issue a run token")
			}
			service := api.NewService()
			service.Ready(engine, storage)
			post := func(actor, token string, want int) {
				t.Helper()
				before := engine.LastSeq()
				req := httptest.NewRequest(http.MethodPost, "/v1/items/I1/release-done", nil)
				if token == "" {
					req.Header.Set(api.HeaderActor, actor)
				} else {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				response := httptest.NewRecorder()
				service.ServeHTTP(response, req)
				if response.Code != want || (want == 403 && engine.LastSeq() != before) {
					t.Fatalf("%s: want %d, got %d %s (seq %d -> %d)", actor, want, response.Code, response.Body, before, engine.LastSeq())
				}
			}
			post("run token", claim.RunToken, 403)
			if scenario.signoff {
				must(engine.ReportRelease(ctx, "pat", "", "R2", flow.ReleaseReport{Outcome: "released", Summary: "Verified", Evidence: "https://example.com/releases/42"}))
				post("approver", "", 403)
			}
			if scenario.past {
				now = now.Add(cfg.Lease + 1)
			}
			post("outsider", "", 403)
			post(scenario.actor, "", 200)
			engine.View(func(s *flow.State) {
				if s.Items["I1"].Status != flow.ItemDone || (scenario.past && s.Runs["R2"].ClosedReason != flow.CloseLeaseExpired) {
					t.Fatal(s.Items["I1"], s.Runs["R2"])
				}
			})
		})
	}
}

func TestPlanStartAuthoredPrecondition(t *testing.T) {
	engine, _ := boardEngine(t)
	ctx := t.Context()
	authored := []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}, {Title: "Import", Repo: "acme/app"}}
	boardRequireResult(t)(engine.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Work", Owner: "pat", Slices: authored},
	}))
	server := httptest.NewServer(api.Handler(engine))
	defer server.Close()
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	const path = "/v1/plan/start"
	before := engine.LastSeq()
	for _, itemID := range []string{"", " \t"} {
		var status *api.StatusError
		request := api.PlanStartRequest{ItemID: itemID, ExpectedAuthored: &flow.PlanStartAuthored{Propose: true, Slices: authored}}
		if err := client.Post(ctx, path, "start", request, nil); !errors.As(err, &status) || status.Code != 400 || engine.LastSeq() != before {
			t.Fatalf("conditioned start with item ID %q: %v", itemID, err)
		}
	}
	for _, expected := range []flow.PlanStartAuthored{{}, {Propose: true, Slices: []flow.SliceSpec{authored[1], authored[0]}}} {
		request := api.PlanStartRequest{ItemID: "I1", ExpectedAuthored: &expected}
		wantPreconditionConflict(t, client.Post(ctx, path, "start", request, nil))
		if engine.LastSeq() != before {
			t.Fatal("stale plan start appended events")
		}
	}
	var result flow.Result
	if err := client.Post(ctx, path, "start", api.PlanStartRequest{}, &result); err != nil || result.Duplicate ||
		len(result.Events) < 2 || result.Events[0].Type != flow.EvPlanStarted || result.Events[1].Type != flow.EvPlanProposed {
		t.Fatalf("unconditioned next-ready start: %+v (%v)", result, err)
	}
}

func TestPlanRevisionPreconditions(t *testing.T) {
	for _, command := range []string{"approve", "send-back", "decline"} {
		t.Run(command, func(t *testing.T) {
			ctx := t.Context()
			config := flow.DefaultConfig()
			config.Operators = []string{"operator"}
			engine, err := flow.NewEngine(ctx, config, store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			must := func(_ flow.Result, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			tier := 2
			must(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: &tier}}))
			specs := []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}
			var proposal flow.Result
			if command == "send-back" {
				must(engine.SetPlanGate(ctx, "operator", "", "default", flow.PlanGate{Approval: "never"}))
				claim, err := engine.ClaimPlan(flow.WithAuth(ctx, "https://example.com", "planner"), "planner", "", "laptop", "", "I1")
				must(claim, err)
				plan, ok := flow.PlanClaimFrom(claim)
				if !ok {
					t.Fatal(claim)
				}
				grant, err := engine.RunGrant(claim.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				proposal, err = engine.ProposePlanForRun(flow.WithRunGrant(ctx, grant), "planner", "", plan.RunID, "I1", specs)
				must(proposal, err)
			} else {
				must(engine.StartPlan(ctx, "pat", "", "", "I1"))
				proposal, err = engine.ProposePlan(ctx, "planner", "", "I1", specs, "")
				must(proposal, err)
			}
			must(engine.RaiseFlag(ctx, "pat", "foreign-command", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
			must(engine.SetPlanGate(ctx, "operator", "management-command", "default", flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 3}))
			server := httptest.NewServer(api.Handler(engine))
			t.Cleanup(server.Close)
			client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
			item := func() flow.Item {
				t.Helper()
				var board api.Board
				if err := client.Get(ctx, "/v1/board", &board); err != nil {
					t.Fatal(err)
				}
				return board.Items[0]
			}
			var revision int64
			for _, event := range proposal.Events {
				if event.Type == flow.EvPlanProposed {
					revision = event.Seq
				}
			}
			if revision <= 0 || item().ProposalRevision != revision {
				t.Fatal(revision, item())
			}
			post := func(requestID string, revision int64, result *flow.Result) error {
				if command == "approve" {
					return client.Post(ctx, "/v1/items/I1/plan/approve", requestID, api.ApproveRequest{Revision: &revision, Tier: &tier}, result)
				}
				return client.Post(ctx, "/v1/items/I1/plan/send-back", requestID, api.SendBackRequest{Revision: &revision, Reason: "More detail"}, result)
			}
			refuse := func(requestID string, revision int64) {
				t.Helper()
				before, seq := item(), engine.LastSeq()
				var ignored flow.Result
				wantPreconditionConflict(t, post(requestID, revision, &ignored))
				if after := item(); !reflect.DeepEqual(before, after) {
					t.Fatalf("item changed: %+v → %+v", before, after)
				}
				for _, event := range engine.EventsAfter(seq, 0) {
					if event.Type == flow.EvPlanApproved || event.Type == flow.EvPlanSentBack || event.Type == flow.EvPlanDeclined {
						var target struct {
							ItemID string `json:"item_id"`
						}
						if err := json.Unmarshal(event.Data, &target); err != nil || target.ItemID == "I1" {
							t.Fatal(event, err)
						}
					}
				}
			}
			refuse("stale", revision+1)
			refuse("foreign-command", revision)
			refuse("management-command", revision)
			var first, replay flow.Result
			if err := post("confirmed", revision, &first); err != nil {
				t.Fatal(err)
			}
			if command == "decline" {
				after := item()
				if after.Status != flow.ItemPlanning || len(after.Proposal) != 0 || !after.PlanSentBack || after.SendBackReason != "More detail" {
					t.Fatal(after)
				}
			}
			if err := post("confirmed", revision, &replay); err != nil {
				t.Fatal(err)
			}
			if !replay.Duplicate || len(first.Events) == 0 || !reflect.DeepEqual(first.Events, replay.Events) || item().ProposalRevision != revision {
				t.Fatal(first, replay, item())
			}
			beforeConflict := engine.LastSeq()
			refuse("confirmed", revision+1)
			if events := engine.EventsAfter(beforeConflict, 0); len(events) != 0 {
				t.Fatalf("different-revision replay appended events: %+v", events)
			}
			client.Actor = "sam"
			refuse("confirmed", revision)
		})
	}
}

func wantPreconditionConflict(t *testing.T, err error) {
	t.Helper()
	var status *api.StatusError
	if !errors.As(err, &status) || status.Code != 409 {
		t.Fatalf("want HTTP 409, got %v", err)
	}
}

func TestResolveOwnerPrecondition(t *testing.T) {
	ctx := t.Context()
	server := testServer(t, store.NewMemory())
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	post := func(path, id string, body any) flow.Result {
		t.Helper()
		var result flow.Result
		if err := client.Post(ctx, path, id, body, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	post("/v1/backlog/sync", "", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}})
	post("/v1/flags", "created", api.FlagRequest{Subject: flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, Ask: flow.AskAnswer, Question: "Which format?"})
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil || len(board.Flags) != 1 {
		t.Fatal(board.Flags, err)
	}
	flag := board.Flags[0]
	path := "/v1/flags/" + flag.ID + "/resolve"
	wantPreconditionConflict(t, client.Post(ctx, path, "", api.AnswerRequest{Answer: "CSV", Owner: "sam"}, nil))
	wantPreconditionConflict(t, client.Post(ctx, path, "created", api.AnswerRequest{Answer: "CSV", Owner: "pat"}, nil))
	post("/v1/items/I1/owner", "", api.ItemOwnerRequest{Owner: "sam"})
	wantPreconditionConflict(t, client.Post(ctx, path, "", api.AnswerRequest{Answer: "CSV", Owner: "pat"}, nil))
	var events []flow.Event
	if err := client.Get(ctx, "/v1/events", &events); err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == flow.EvFlagResolved {
			t.Fatalf("resolved pinned flag after refusal: %s", event.Data)
		}
	}
	client.Actor = "sam"
	first := post(path, "confirmed", api.AnswerRequest{Answer: "CSV", Owner: "sam"})
	replay := post(path, "confirmed", api.AnswerRequest{Answer: "CSV", Owner: "sam"})
	if !replay.Duplicate || !reflect.DeepEqual(first.Events, replay.Events) {
		t.Fatal(first, replay)
	}
	wantPreconditionConflict(t, client.Post(ctx, path, "confirmed", api.AnswerRequest{Answer: "CSV", Owner: "pat"}, nil))
	post("/v1/flags", "", api.FlagRequest{Subject: flag.Subject, Ask: flow.AskAnswer, Question: "Which encoding?"})
	board = api.Board{}
	if err := client.Get(ctx, "/v1/board", &board); err != nil || len(board.Flags) != 1 {
		t.Fatal(board.Flags, err)
	}
	post("/v1/flags/"+board.Flags[0].ID+"/resolve", "", api.AnswerRequest{Answer: "UTF-8"})
}
