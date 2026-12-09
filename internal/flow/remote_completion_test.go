package flow_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestPendingRemoteCompletionConfirmation(t *testing.T) {
	for _, stage := range []string{"execute", "plan", "amend", "release"} {
		for _, caller := range []string{"hosted", "hosted-token", "wrong-revision", "wrong-dispatcher", "unaffiliated", "external-token", "hosted-unconfirmed"} {
			t.Run(stage+"/"+caller, func(t *testing.T) {
				var h *harness
				if stage == "amend" {
					h = amendHarness(t, true, false)
					h.cfg.Loops = loopTestPolicy{}
					h.eng = h.reload()
					decideAmend(h, "", 2, "JSON")
				} else {
					h = newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
					if stage == "release" {
						h.readyRelease(2)
					} else {
						h.backlog(1)
						if stage == "execute" {
							h.approvedItem("I1", 1)
						}
					}
				}
				h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
				h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "default", "runner"))
				h.cfg.SignIn = true
				h.eng = h.reload()
				spec := flow.DefaultDispatcherSpec()
				spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
				switch stage {
				case "plan", "amend":
					spec.Stage = "plan"
				case "release":
					spec.Stage = "release"
				}
				added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
				ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
				hosted := flow.WithDispatcher(ctx(), ref)
				var claimed flow.Result
				var runID string
				switch stage {
				case "plan", "amend":
					claimed = h.ok(h.eng.ClaimPlan(hosted, "runner", "", "runner", "default", "I1"))
					c, _ := flow.PlanClaimFrom(claimed)
					runID = c.RunID
				case "release":
					claimed = h.ok(h.eng.ClaimRelease(hosted, "runner", "", flow.ReleaseClaimRequest{Runner: "runner", Item: "I1"}))
					c, _ := flow.ReleaseClaimFrom(claimed)
					runID = c.RunID
				default:
					claimed = h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.1"))
					c, _ := flow.ClaimFrom(claimed)
					runID = c.RunID
				}
				grant, err := h.eng.RunGrant(claimed.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", runID, "T1", []string{"status"}))
				h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
				closeCtx := hosted
				switch caller {
				case "hosted-token":
					closeCtx = flow.WithRunGrant(hosted, grant)
				case "wrong-revision":
					wrong := ref
					wrong.Revision++
					closeCtx = flow.WithDispatcher(ctx(), wrong)
				case "wrong-dispatcher":
					wrong := ref
					wrong.Name = "other"
					closeCtx = flow.WithDispatcher(ctx(), wrong)
				case "unaffiliated":
					closeCtx = ctx()
				case "external-token":
					closeCtx = flow.WithRunGrant(ctx(), grant)
				}
				requested := caller != "hosted-unconfirmed"
				confirmed := caller == "hosted" || (caller == "hosted-token" && stage != "execute")
				var result flow.Result
				switch stage {
				case "plan":
					result = h.ok(h.eng.ProposeRunPlanWithConfirmation(closeCtx, "runner", "complete", runID, "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}, nil, requested))
				case "amend":
					result = h.ok(h.eng.ProposeRunPlanWithConfirmation(closeCtx, "runner", "complete", runID, "I1", amendPatch(), nil, requested))
				case "release":
					result = h.ok(h.eng.ReportReleaseWithConfirmation(closeCtx, "runner", "complete", runID, released, requested))
				default:
					_, err := h.eng.SubmitHeadWithConfirmation(closeCtx, "runner", "invalid-head", runID, "example/complete", "invalid", nil, flow.LiveReplies{}, requested)
					wantCode(t, err, flow.CodeInvalid)
					result = h.ok(h.eng.SubmitHeadWithConfirmation(closeCtx, "runner", "complete", runID, "example/complete", strings.Repeat("ab", 20), nil, flow.LiveReplies{}, requested))
					seq := h.eng.LastSeq()
					replay := h.ok(h.eng.SubmitHeadWithConfirmation(closeCtx, "runner", "complete", runID, "example/complete", strings.Repeat("ab", 20), nil, flow.LiveReplies{}, requested))
					if !replay.Duplicate || h.eng.LastSeq() != seq {
						t.Fatal("submission replay emitted new events")
					}
				}
				foundClose, foundHold := false, false
				for _, ev := range result.Events {
					if ev.Type == flow.EvRunClosed {
						var p struct {
							RemoteTerminated bool `json:"remote_terminated"`
						}
						if err := json.Unmarshal(ev.Data, &p); err != nil {
							t.Fatal(err)
						}
						if p.RemoteTerminated != confirmed {
							t.Fatalf("confirmation=%v want=%v: %s", p.RemoteTerminated, confirmed, ev.Data)
						}
						foundClose = true
					}
					if ev.Type == flow.EvFlagRaised {
						var p struct {
							UnconfirmedRemote *flow.UnconfirmedRemoteHold `json:"unconfirmed_remote"`
						}
						if err := json.Unmarshal(ev.Data, &p); err != nil {
							t.Fatal(err)
						}
						foundHold = foundHold || p.UnconfirmedRemote != nil
					}
					if caller == "hosted-token" && (ev.Type == flow.EvPlanProposed || ev.Type == flow.EvAmendProposed || ev.Type == flow.EvReleaseReported) {
						var p struct {
							Source string `json:"source"`
						}
						if err := json.Unmarshal(ev.Data, &p); err != nil {
							t.Fatal(err)
						}
						if p.Source != "run" {
							t.Fatalf("lost run-token provenance: %s", ev.Data)
						}
					}
				}
				if !foundClose || foundHold == confirmed {
					t.Fatalf("close=%v hold=%v confirmed=%v", foundClose, foundHold, confirmed)
				}
				h.eng = h.reload()
				h.eng.View(func(s *flow.State) {
					if stage == "execute" && s.Slices["I1.1"].SubmittedHead != strings.Repeat("ab", 20) {
						t.Fatal("submitted head lost on reload")
					}
					if d := s.Workstreams["default"].Dispatchers["build"]; d.Pending != nil || d.Runner != "next" {
						t.Fatalf("not promoted: %+v", d)
					}
					held := false
					for _, flag := range s.Flags {
						held = held || (flag.UnconfirmedRemote != nil && flag.UnconfirmedRemote.RunID == runID && !flag.Closed)
					}
					if held == confirmed {
						t.Fatalf("replayed hold=%v confirmed=%v", held, confirmed)
					}
				})
			})
		}
	}
}
