package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestDispatcherUpdateOutcomesAndReleaseEvidence(t *testing.T) {
	for _, body := range []string{"", `{}`, `{"remote_terminated":true}`} {
		t.Run("release="+body, func(t *testing.T) {
			ctx := t.Context()
			storage := store.NewMemory()
			cfg := flow.DefaultConfig()
			cfg.SignIn = true
			cfg.Loops = managementTestPolicy{}
			cfg.Operators = []string{"owner"}
			eng, err := flow.NewEngine(ctx, cfg, storage, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			svc := api.NewService(api.AuthOptions{})
			svc.Ready(eng, storage)
			client := api.Client{BaseURL: "http://example.com", Actor: "owner", HTTP: api.LocalHTTP(svc)}
			const path = "/v1/workstreams/default/dispatchers/build"
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Stage, spec.Remote = "build", "worker", "planner", "plan", true
			if err := client.Post(ctx, "/v1/workstreams/default/dispatchers", "", spec, nil); err != nil {
				t.Fatal(err)
			}
			set := func(body any, want string) flow.Result {
				t.Helper()
				var result flow.Result
				if err := client.Post(ctx, path, "", body, &result); err != nil {
					t.Fatal(err)
				}
				if result.Dispatcher == nil || result.Dispatcher.Outcome != want {
					t.Fatalf("result=%+v", result)
				}
				return result
			}
			set(flow.DispatcherPatch{}, "unchanged")
			set(flow.DispatcherPatch{Concurrency: new(2)}, "applied_in_place")
			applied := set(flow.DispatcherPatch{Runner: new("new-planner")}, "applied")
			ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: applied.Events[0].Seq}
			hosted := flow.WithDispatcher(ctx, ref)
			if err := client.Post(ctx, "/v1/backlog/sync", "", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "EXAMPLE-1", Title: "Example", Owner: "owner"}}}, nil); err != nil {
				t.Fatal(err)
			}
			claimed, err := eng.ClaimPlan(hosted, "owner", "", "new-planner", "default", "I1")
			if err != nil {
				t.Fatal(err)
			}
			claim, _ := flow.PlanClaimFrom(claimed)
			set(flow.DispatcherPatch{Assigned: new(true)}, "pending")
			var status flow.DispatcherStatus
			if err := client.Get(ctx, path+"/status", &status); err != nil || status.PendingUpdate == nil || len(status.PendingUpdate.AffectedRuns) != 1 {
				t.Fatalf("status=%+v, %v", status, err)
			}
			var views []api.DispatcherView
			if err := client.Get(ctx, "/v1/workstreams/default/dispatchers", &views); err != nil || views[0].Pending == nil {
				t.Fatalf("views=%+v, %v", views, err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/runs/"+claim.RunID+"/release", strings.NewReader(body))
			req.Header.Set(api.HeaderActor, "owner")
			out := httptest.NewRecorder()
			svc.ServeHTTP(out, req)
			if out.Code != http.StatusOK {
				t.Fatalf("release=%d %s", out.Code, out.Body)
			}
			var closed flow.Result
			if err := json.Unmarshal(out.Body.Bytes(), &closed); err != nil {
				t.Fatal(err)
			}
			if len(closed.Events) != 2 || closed.Events[1].Type != flow.EvFlagRaised || !strings.Contains(string(closed.Events[1].Data), "unconfirmed_remote") {
				t.Fatalf("external release bypassed verification: %+v", closed)
			}
			for _, bad := range []string{`{"unknown":true}`, `{"command":["sh"]}`} {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(bad))
				req.Header.Set(api.HeaderActor, "owner")
				out := httptest.NewRecorder()
				svc.ServeHTTP(out, req)
				if out.Code != http.StatusBadRequest {
					t.Fatalf("unknown fields accepted: %d %s", out.Code, out.Body)
				}
			}
		})
	}
}

func TestPendingCompletionEvidenceRequiresHostedDispatcher(t *testing.T) {
	for _, stage := range []string{"execute", "execute-live", "plan", "release"} {
		for _, caller := range []string{"external", "external-token", "wrong-revision", "hosted", "hosted-token", "unauthorized"} {
			t.Run(stage+"/"+caller, func(t *testing.T) {
				ctx := t.Context()
				storage := store.NewMemory()
				cfg := flow.DefaultConfig()
				cfg.SignIn = true
				cfg.Loops = managementTestPolicy{}
				cfg.Operators = []string{"owner"}
				eng, err := flow.NewEngine(ctx, cfg, storage, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				ok := func(result flow.Result, err error) flow.Result {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
					return result
				}
				ok(eng.SeedOwners(ctx, "owner", map[string][]string{"default": {"owner"}}))
				specs := []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}
				authored := specs
				if stage == "plan" {
					authored = nil
				}
				ok(eng.SyncBacklog(ctx, "owner", "", "default", []flow.BacklogItem{{Ref: "EXAMPLE-1", Title: "Example", Owner: "owner", PredictedTier: new(2), Slices: authored}}))
				if stage != "plan" {
					ok(eng.StartPlan(ctx, "owner", "", "default", "I1"))
					ok(eng.ApprovePlan(ctx, "owner", "", "I1", new(2)))
				}
				if stage == "release" {
					c, _ := flow.ClaimFrom(ok(eng.Claim(ctx, "owner", "", "builder", "default", "I1.1")))
					ok(eng.Submit(ctx, "owner", "", c.RunID, "example/complete"))
					ok(eng.PROpened(ctx, "owner", "", "I1.1", "acme/app", 42, "abc"))
					ok(eng.PRMerged(ctx, "owner", "", "I1.1", "owner"))
				}
				spec := flow.DefaultDispatcherSpec()
				spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
				if !strings.HasPrefix(stage, "execute") {
					spec.Stage = stage
				}
				added := ok(eng.AddDispatcher(ctx, "owner", "", "default", spec))
				ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
				hosted := flow.WithDispatcher(ctx, ref)

				if stage == "execute-live" {
					c, _ := flow.ClaimFrom(ok(eng.Claim(ctx, "owner", "", "builder", "default", "I1.1")))
					ok(eng.Submit(ctx, "owner", "", c.RunID, "example/complete"))
					ok(eng.PROpened(ctx, "owner", "", "I1.1", "acme/app", 42, "abc"))
					ok(eng.ChecksCompleted(ctx, "owner", "", "I1.1", "abc", true))
					ok(eng.ReadyForReview(ctx, "owner", "", "I1.1"))
					ok(eng.ReviewReworkWith(ctx, "owner", "", "I1.1", "abc", "comments", "reviewer", []flow.ReviewComment{{ID: "stored", Kind: "conversation", Text: "Feedback"}}, flow.ReviewOverflow{Omitted: 1}))
				}
				var claimed flow.Result
				var runID, action string
				var body any
				switch stage {
				case "plan":
					claimed = ok(eng.ClaimPlan(hosted, "owner", "", "runner", "default", "I1"))
					c, _ := flow.PlanClaimFrom(claimed)
					runID, action = c.RunID, "propose"
					body = api.RunProposeRequest{ItemID: "I1", Slices: specs, RemoteTerminated: true}
				case "release":
					claimed = ok(eng.ClaimRelease(hosted, "owner", "", flow.ReleaseClaimRequest{Runner: "runner", Item: "I1"}))
					c, _ := flow.ReleaseClaimFrom(claimed)
					runID, action = c.RunID, "release-report"
					body = api.ReleaseReportRequest{ReleaseReport: flow.ReleaseReport{Outcome: "released", Summary: "Verified", Evidence: "https://example.com/deploy/42"}, RemoteTerminated: true}
				default:
					claimed = ok(eng.Claim(hosted, "owner", "", "runner", "default", "I1.1"))
					c, _ := flow.ClaimFrom(claimed)
					runID, action = c.RunID, "submit"
					body = api.SubmitRequest{Branch: "example/complete", Head: strings.Repeat("ab", 20), RemoteTerminated: true}
					if stage == "execute-live" {
						body = api.SubmitRequest{Branch: "example/complete", Head: strings.Repeat("ab", 20), RemoteTerminated: true, Replies: []flow.ReviewReply{{Comment: "live", Addressed: true}}}
					}
				}
				ok(eng.SetDispatcher(ctx, "owner", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
				svc := api.NewService(api.AuthOptions{})
				reader := &completionReviewReader{}
				svc.Reviews(reader)
				svc.Ready(eng, storage)
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				path := "/v1/runs/" + runID + "/" + action
				request := func(data string) *http.Request {
					req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(data))
					if caller == "external-token" || caller == "hosted-token" {
						req.Header.Set("Authorization", "Bearer "+claimed.RunToken)
					} else {
						req.Header.Set(api.HeaderActor, "owner")
						if caller == "unauthorized" {
							req.Header.Set(api.HeaderActor, "outsider")
						}
					}
					if caller == "hosted" || caller == "hosted-token" {
						req = req.WithContext(flow.WithDispatcher(req.Context(), ref))
					}
					if caller == "wrong-revision" {
						wrong := ref
						wrong.Revision++
						req = req.WithContext(flow.WithDispatcher(req.Context(), wrong))
					}
					return req
				}
				if caller == "unauthorized" {
					before := eng.LastSeq()
					out := httptest.NewRecorder()
					svc.ServeHTTP(out, request(string(raw)))
					if out.Code != http.StatusForbidden || eng.LastSeq() != before || reader.calls != 0 {
						t.Fatalf("unauthorized callback: %d %s calls=%d seq=%d", out.Code, out.Body, reader.calls, eng.LastSeq())
					}
					return
				}
				bad := []string{strings.Replace(string(raw), "{", `{"unknown":true,`, 1)}
				if strings.HasPrefix(stage, "execute") {
					bad = append(bad, strings.Replace(string(raw), strings.Repeat("ab", 20), "invalid", 1))
				}
				if stage == "release" {
					bad = append(bad, "{\"outcome\":\"released\",\"summary\":\""+string([]byte{0xff})+"\",\"remote_terminated\":true}")
				}
				for _, data := range bad {
					out := httptest.NewRecorder()
					svc.ServeHTTP(out, request(data))
					if out.Code != http.StatusBadRequest {
						t.Fatalf("invalid body accepted: %d %s", out.Code, out.Body)
					}
				}
				out := httptest.NewRecorder()
				svc.ServeHTTP(out, request(string(raw)))
				if out.Code != http.StatusOK {
					t.Fatalf("completion: %d %s", out.Code, out.Body)
				}
				var result flow.Result
				if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if strings.HasPrefix(stage, "execute") {
					eng.View(func(s *flow.State) {
						if s.Slices["I1.1"].SubmittedHead != strings.Repeat("ab", 20) {
							t.Fatal("API lost submitted head")
						}
					})
				}
				confirmed := caller == "hosted" || (caller == "hosted-token" && !strings.HasPrefix(stage, "execute"))
				closed, hold := false, false
				for _, ev := range result.Events {
					if ev.Type == flow.EvRunClosed {
						var p struct {
							RemoteTerminated bool `json:"remote_terminated"`
						}
						if err := json.Unmarshal(ev.Data, &p); err != nil {
							t.Fatal(err)
						}
						closed = true
						if p.RemoteTerminated != confirmed {
							t.Fatalf("confirmation: %s", ev.Data)
						}
					}
					if ev.Type == flow.EvFlagRaised && strings.Contains(string(ev.Data), `"unconfirmed_remote"`) {
						hold = true
					}
					if caller == "hosted-token" && (ev.Type == flow.EvPlanProposed || ev.Type == flow.EvReleaseReported) && !strings.Contains(string(ev.Data), `"source":"run"`) {
						t.Fatalf("lost proposal provenance: %s", ev.Data)
					}
				}
				if !closed || hold == confirmed {
					t.Fatalf("closed=%v hold=%v confirmed=%v", closed, hold, confirmed)
				}
			})
		}
	}
}

type completionReviewReader struct{ calls int }

func (r *completionReviewReader) LiveReviewEntries(context.Context, flow.ReviewScope) ([]flow.ReviewComment, error) {
	r.calls++
	return []flow.ReviewComment{{ID: "live", Kind: "conversation", URL: "https://example.com/comment"}}, nil
}
