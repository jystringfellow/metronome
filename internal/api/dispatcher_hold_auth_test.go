package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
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

func TestRemoteTerminationHoldResolutionAuthorization(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	issuer := oidctest.New(t)
	auth := api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
		Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
	}}}
	tokens := map[string]string{}
	for _, actor := range []string{"outsider", "claimant", "member", "ask-owner", "item-owner", "workstream-owner", "operator"} {
		tokens[actor] = oidctest.Sign(t, "RS256", "first", map[string]any{
			"iss": issuer.URL, "aud": "metronome", "exp": now.Add(time.Hour).Unix(), "sub": actor + "-id", "preferred_username": actor,
		})
	}
	for _, stage := range []string{"execute", "plan"} {
		t.Run(stage, func(t *testing.T) {
			storage := store.NewMemory()
			cfg := flow.DefaultConfig()
			cfg.SignIn = true
			cfg.Operators = []string{"operator"}
			cfg.Loops = managementTestPolicy{}
			eng, err := flow.NewEngine(ctx, cfg, storage, func() time.Time { return now })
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
			must(eng.SeedOwners(ctx, "operator", map[string][]string{"default": {"workstream-owner", "ask-owner"}}))
			for _, actor := range []string{"member", "planner", "claimant", "item-owner"} {
				must(eng.AddCollaborator(ctx, "operator", "", "default", actor))
			}
			must(eng.SyncBacklog(ctx, "operator", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "item-owner"}}))
			if stage == "execute" {
				must(eng.StartPlan(ctx, "planner", "", "default", "I1"))
				must(eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}, ""))
				must(eng.ApprovePlan(ctx, "item-owner", "", "I1", nil))
			}
			must(eng.Assign(ctx, "ask-owner", "", "I1", "runner"))
			must(eng.RemoveOwner(ctx, "operator", "", "default", "ask-owner"))
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Stage, spec.Remote = "build", "worker", "runner", stage, true
			added := must(eng.AddDispatcher(ctx, "workstream-owner", "", "default", spec))
			ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
			hosted := flow.WithLocalLoop(flow.WithDispatcher(ctx, ref))
			var runID string
			claim := func(engine *flow.Engine, actor, requestID string) (flow.Result, error) {
				if stage == "plan" {
					return engine.ClaimPlan(ctx, actor, requestID, "runner", "default", "I1")
				}
				return engine.Claim(ctx, actor, requestID, "runner", "default", "I1.1")
			}
			if stage == "plan" {
				c, _ := flow.PlanClaimFrom(must(eng.ClaimPlan(hosted, "claimant", "", "runner", "default", "I1")))
				runID = c.RunID
			} else {
				c, _ := flow.ClaimFrom(must(eng.Claim(hosted, "claimant", "", "runner", "default", "I1.1")))
				runID = c.RunID
			}
			must(eng.RecordRemoteTask(hosted, "claimant", "", runID, "T1", []string{"example-status"}))
			must(eng.SetDispatcher(ctx, "workstream-owner", "", "default", "build", flow.DispatcherPatch{SourcePatch: flow.SourcePatch{Command: new("updated-worker")}}))
			must(eng.ReleaseRun(hosted, "claimant", "", runID))
			var hold flow.Flag
			eng.View(func(s *flow.State) {
				for _, f := range s.Flags {
					if f.UnconfirmedRemote != nil {
						hold = *f
					}
				}
			})
			if hold.ID == "" || hold.Owner != "ask-owner" || hold.UnconfirmedRemote.Task != "T1" {
				t.Fatalf("missing independent termination hold: %+v", hold)
			}
			snapshot := eng.EventsAfter(0, 1000)
			for _, resolver := range []string{"ask-owner", "item-owner", "workstream-owner", "operator"} {
				t.Run(resolver, func(t *testing.T) {
					disk := store.NewMemory()
					if _, err := disk.Append(ctx, snapshot); err != nil {
						t.Fatal(err)
					}
					replay, err := flow.NewEngine(ctx, cfg, disk, func() time.Time { return now })
					if err != nil {
						t.Fatal(err)
					}
					svc := api.NewService(auth)
					svc.Ready(replay, disk)
					request := func(actor, path, key, body string, want int) flow.Result {
						t.Helper()
						req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
						if actor != "" {
							req.Header.Set("Authorization", "Bearer "+tokens[actor])
							req.Header.Set(api.HeaderActor, actor)
						}
						req.Header.Set(api.HeaderRequestID, key)
						out := httptest.NewRecorder()
						svc.ServeHTTP(out, req)
						if out.Code != want {
							t.Fatalf("%s %s: got %d, want %d: %s", actor, path, out.Code, want, out.Body)
						}
						var result flow.Result
						if want == http.StatusOK {
							if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil {
								t.Fatal(err)
							}
						}
						return result
					}
					path := "/v1/flags/" + hold.ID + "/resolve"
					request("", path, "", `{"answer":"unverified"}`, http.StatusUnauthorized)
					before := replay.LastSeq()
					for _, actor := range []string{"outsider", "claimant", "member"} {
						request(actor, path, "refused-"+actor, `{"answer":"unverified"}`, http.StatusForbidden)
						request(actor, path, "refused-owner-"+actor, fmt.Sprintf(`{"answer":"unverified","owner":%q}`, hold.Owner), http.StatusForbidden)
						if replay.LastSeq() != before {
							t.Fatal("refused answer appended events")
						}
						want := flow.CodeConflict
						if actor == "outsider" {
							want = flow.CodeForbidden
						}
						if _, err := claim(replay, actor, "reclaim-"+actor); flow.CodeOf(err) != want {
							t.Fatalf("refused answer reopened work: %v", err)
						}
					}
					replay.View(func(s *flow.State) {
						if s.Flags[hold.ID].Closed || len(s.Runs) != 1 {
							t.Fatal("outsider cleared hold or started replacement work")
						}
					})
					ordinary := must(replay.RaiseFlag(ctx, "item-owner", "", hold.Subject, flow.AskVerify, "Check the example", "item-owner"))
					var raised struct {
						FlagID string `json:"flag_id"`
					}
					if err := json.Unmarshal(ordinary.Events[0].Data, &raised); err != nil {
						t.Fatal(err)
					}
					request("member", "/v1/flags/"+raised.FlagID+"/resolve", "ordinary-answer", `{"answer":"checked"}`, http.StatusOK)
					request("outsider", path, "ordinary-answer", `{"answer":"unverified"}`, http.StatusForbidden)
					must(replay.RemoveCollaborator(ctx, "operator", "", "default", "item-owner"))
					beforeRevoked := replay.LastSeq()
					request("item-owner", path, "ordinary-answer", `{"answer":"unverified"}`, http.StatusForbidden)
					if replay.LastSeq() != beforeRevoked {
						t.Fatal("unroled item owner appended events")
					}
					must(replay.AddCollaborator(ctx, "operator", "", "default", "item-owner"))
					result := request(resolver, path, "verified-answer", `{"answer":"Confirmed the platform task ended"}`, http.StatusOK)
					if len(result.Events) != 1 || result.Events[0].Actor != resolver || result.Events[0].Auth == nil {
						t.Fatalf("resolution lost verified identity: %+v", result)
					}
					duplicate := request(resolver, path, "verified-answer", `{"answer":"Confirmed the platform task ended"}`, http.StatusOK)
					if !duplicate.Duplicate {
						t.Fatal("authorized answer did not replay")
					}
					request("outsider", path, "verified-answer", `{"answer":"unverified"}`, http.StatusForbidden)
					if resolver == "item-owner" {
						must(replay.RemoveCollaborator(ctx, "operator", "", "default", resolver))
						beforeRevoked := replay.LastSeq()
						request(resolver, path, "verified-answer", `{"answer":"Confirmed the platform task ended"}`, http.StatusForbidden)
						if replay.LastSeq() != beforeRevoked {
							t.Fatal("revoked resolver replay appended events")
						}
					}
					must(claim(replay, "claimant", "replacement"))
					replay.View(func(s *flow.State) {
						if !s.Flags[hold.ID].Closed || s.Flags[hold.ID].AnsweredBy != resolver || len(s.Runs) != 2 {
							t.Fatal("authorized answer did not reopen exactly one claim")
						}
					})
				})
			}
		})
	}
}
