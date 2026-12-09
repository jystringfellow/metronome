package flow_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func attemptRequest(h *harness, id string) flow.AutoMergeStart {
	h.t.Helper()
	sl := projected(h, id)
	if sl.PR == nil || sl.AutoMergeHold == nil || sl.AutoMergeHoldAsk == nil {
		h.t.Fatal("fixture has no active auto-merge hold", sl)
	}
	return flow.AutoMergeStart{SliceID: id, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, HoldID: sl.AutoMergeHoldAsk.ID, Generation: sl.AutoMergeHold.Generation, AttemptID: "nonce", Method: "merge"}
}
func TestAutoMergeStartFences(t *testing.T) {
	for _, mode := range []string{"ready", "hold", "head", "generation", "repo", "number", "nonce", "method", "early", "veto", "unconfirmed", "tier", "checks", "kind", "conflict hold", "recheck", "removed delegate", "multi repo", "verifier"} {
		t.Run(mode, func(t *testing.T) {
			var h *harness
			var id string
			if mode == "removed delegate" {
				h, id = autoDelegateHoldHarness(t)
			} else {
				h, id = autoHoldHarness(t)
			}
			readyHold(h, id)
			req := attemptRequest(h, id)
			h.clock.advance(10 * time.Minute)
			switch mode {
			case "hold":
				req.HoldID = "other"
			case "head":
				req.HeadSHA = "other"
			case "generation":
				req.Generation++
			case "repo":
				req.Repo = "acme/other"
			case "number":
				req.Number++
			case "nonce":
				req.AttemptID = ""
			case "method":
				req.Method = "invalid"
			case "removed delegate":
				if h.slice(id).PR.ApprovedKind != "delegate" {
					t.Fatal("fixture lacks delegate approval")
				}
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{Approvers: new([]string{})}))
			case "early":
				h.clock.advance(-time.Second)
			default:
				h.eng.View(func(s *flow.State) {
					sl := s.Slices[id]
					it := s.Items[sl.ItemID]
					switch mode {
					case "veto":
						sl.AutoMergeVeto = &flow.AutoMergeVeto{Reason: "stop"}
					case "unconfirmed":
						it.PlanConfirmedTier = false
					case "tier":
						it.ConfirmedTier = 3
					case "checks":
						sl.PR.ChecksGreen = false
					case "kind":
						sl.PR.ApprovedKind = ""
					case "conflict hold":
						sl.MergeHold = &flow.MergeHold{ExpiresAt: h.clock.Now().Add(time.Hour)}
					case "recheck":
						sl.MergeHold = &flow.MergeHold{Repo: sl.PR.Repo, HeadSHA: sl.PR.HeadSHA}
						data, e := json.Marshal(map[string]any{"slice_id": id, "keep_lifetime": true})
						if e != nil {
							t.Fatal(e)
						}
						if e := s.Apply(flow.Event{Type: flow.EvMergeHoldLifted, Data: data}); e != nil {
							t.Fatal(e)
						}
						if !s.SliceView(id).MergeHoldRecheck || sl.MergeHold != nil {
							t.Fatal("fixture lacks pending recheck")
						}
					case "multi repo":
						sibling := *sl
						pr := *sl.PR
						pr.Repo = "acme/other"
						sibling.ID, sibling.PR = "I1.2", &pr
						s.Slices[sibling.ID] = &sibling
						it.Slices = append(it.Slices, sibling.ID)
					}
				})
			}
			if mode == "verifier" {
				h.cfg.ApprovalVerifier = nil
				h.eng = h.reload()
			}
			result, err := h.eng.StartAutoMerge(ctx(), "github", "start", req)
			if mode != "ready" {
				wantCode(t, err, flow.CodeConflict)
				for _, ev := range result.Events {
					if ev.Type == flow.EvAutoMergeAttempted {
						t.Fatal("refusal attempted merge")
					}
				}
				return
			}
			h.ok(result, err)
			sl := projected(h, id)
			if sl.AutoMergeHold.AttemptID != req.AttemptID || sl.AutoMergeManualHead != req.HeadSHA || sl.LastAutoMergeAttempt.Record.ApprovedBy != "rev" {
				t.Fatal(sl)
			}
			replay := h.ok(h.eng.StartAutoMerge(ctx(), "github", "start", req))
			if !replay.Duplicate {
				t.Fatal("retry confers authority")
			}
			_, err = h.eng.StartAutoMerge(ctx(), "github", "second", req)
			wantCode(t, err, flow.CodeConflict)
			_, err = h.eng.VetoAutoMerge(ctx(), "pat", "", id, "stop")
			wantCode(t, err, flow.CodeConflict)
			_, err = h.eng.PRRework(ctx(), "github", "", id, req.HeadSHA, flow.ResumeConflictsWithBase, "conflict", flow.ReworkOutcome{})
			wantCode(t, err, flow.CodeConflict)
			identicalReplay(h, id)
		})
	}
}
func TestAutoMergeResultReplayAndProvenance(t *testing.T) {
	for _, outcome := range []string{"succeeded", "failed", "unknown"} {
		t.Run(outcome, func(t *testing.T) {
			h, id := autoHoldHarness(t)
			readyHold(h, id)
			h.clock.advance(10 * time.Minute)
			req := attemptRequest(h, id)
			h.ok(h.eng.StartAutoMerge(ctx(), "github", "start", req))
			identicalReplay(h, id)
			h.eng = h.reload()
			result := flow.AutoMergeResult{AutoMergeStart: req, Outcome: outcome, MergeDetails: flow.MergeDetails{MergeCommit: strings.Repeat("a", 40)}}
			stale := result
			stale.AttemptID = "other"
			_, err := h.eng.RecordAutoMergeResult(ctx(), "github", "", stale)
			wantCode(t, err, flow.CodeConflict)
			events := h.ok(h.eng.RecordAutoMergeResult(ctx(), "github", "result", result))
			if !h.ok(h.eng.RecordAutoMergeResult(ctx(), "github", "result", result)).Duplicate {
				t.Fatal("result retry")
			}
			sl := projected(h, id)
			if sl.AutoMergeHold != nil || sl.LastAutoMergeAttempt.Outcome != outcome || sl.AutoMergeManualHead != req.HeadSHA {
				t.Fatal(sl)
			}
			if outcome == "succeeded" {
				assertMergeRecord(t, events)
			} else {
				if sl.MergeAsk == nil {
					t.Fatal("missing manual fallback")
				}
			}
			identicalReplay(h, id)
			h.eng = h.reload()
			_, err = h.eng.StartAutoMerge(ctx(), "github", "restart", req)
			wantCode(t, err, flow.CodeConflict)
			if outcome == "unknown" {
				assertMergeRecord(t, h.ok(h.eng.PRMergedWith(ctx(), "github", "observed", id, "pat", flow.MergedPR{Repo: req.Repo, Number: req.Number, HeadSHA: req.HeadSHA}, flow.MergeDetails{})))
			}
		})
	}
}
func assertMergeRecord(t *testing.T, result flow.Result) {
	t.Helper()
	for _, ev := range result.Events {
		if ev.Type == flow.EvPRMerged {
			var p struct {
				AutoMerge *flow.AutoMergeRecord `json:"auto_merge"`
			}
			if json.Unmarshal(ev.Data, &p) != nil || p.AutoMerge == nil || p.AutoMerge.ApprovedBy != "rev" || p.AutoMerge.ApprovedKind != "human" || p.AutoMerge.Tier != 1 || len(p.AutoMerge.Policy.AutoTiers) != 1 {
				t.Fatal(string(ev.Data))
			}
			return
		}
	}
	t.Fatal("no merged event")
}
func TestAutoMergeAttemptSurvivesSettingsAndStatus(t *testing.T) {
	for _, mode := range []string{"settings", "checks", "drop"} {
		t.Run(mode, func(t *testing.T) {
			h, id := autoHoldHarness(t)
			readyHold(h, id)
			h.clock.advance(10 * time.Minute)
			req := attemptRequest(h, id)
			h.ok(h.eng.StartAutoMerge(ctx(), "github", "", req))
			switch mode {
			case "settings":
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{})}))
			case "checks":
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, req.HeadSHA, false))
			case "drop":
				_, err := h.eng.DropSlice(ctx(), "pat", "", id, "stop")
				wantCode(t, err, flow.CodeConflict)
			}
			if !(projected(h, id).AutoMergeHold != nil) {
				t.Fatal("attempt lost")
			}
			assertMergeRecord(t, h.ok(h.eng.RecordAutoMergeResult(ctx(), "github", "", flow.AutoMergeResult{AutoMergeStart: req, Outcome: "succeeded"})))
			identicalReplay(h, id)
		})
	}
}
func TestAutoMergeHeadReplacementRejectsLateResult(t *testing.T) {
	h, id := autoHoldHarness(t)
	readyHold(h, id)
	h.clock.advance(10 * time.Minute)
	req := attemptRequest(h, id)
	h.ok(h.eng.StartAutoMerge(ctx(), "github", "", req))
	h.ok(h.eng.PROpened(ctx(), "github", "", id, req.Repo, req.Number, "new-head"))
	if projected(h, id).AutoMergeHold != nil {
		t.Fatal("stale hold")
	}
	_, err := h.eng.RecordAutoMergeResult(ctx(), "github", "", flow.AutoMergeResult{AutoMergeStart: req, Outcome: "succeeded"})
	wantCode(t, err, flow.CodeConflict)
	identicalReplay(h, id)
}

func TestAutoMergeDelegateRemovalDefersUntilResult(t *testing.T) {
	for _, outcome := range []string{"succeeded", "failed", "unknown"} {
		t.Run(outcome, func(t *testing.T) {
			h, id := autoDelegateHoldHarness(t)
			readyHold(h, id)
			h.clock.advance(10 * time.Minute)
			req := attemptRequest(h, id)
			h.ok(h.eng.StartAutoMerge(ctx(), "github", "", req))
			h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{Approvers: new([]string{})}))
			if sl := projected(h, id); sl.Status != flow.SliceApproved || sl.PR.ApprovedKind != "delegate" || sl.AutoMergeHold.AttemptID != req.AttemptID {
				t.Fatal("premature withdrawal", sl)
			}
			result := h.ok(h.eng.RecordAutoMergeResult(ctx(), "github", "", flow.AutoMergeResult{AutoMergeStart: req, Outcome: outcome}))
			cancelled := 0
			for _, event := range result.Events {
				if event.Type == flow.EvAutoMergeHoldCancelled {
					cancelled++
				}
			}
			sl := projected(h, id)
			if cancelled != 1 || sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.AutoMergeHoldGen != req.Generation+1 {
				t.Fatal("result must finalize the hold exactly once", result, sl)
			}
			if outcome != "succeeded" && !sl.HoldsReview {
				t.Fatal("delegate withdrawal lost the review reservation", sl)
			}
			if outcome == "succeeded" {
				if sl.Status != flow.SliceMerged {
					t.Fatal(sl)
				}
				found := false
				for _, ev := range result.Events {
					if ev.Type == flow.EvPRMerged {
						var p struct {
							AutoMerge flow.AutoMergeRecord `json:"auto_merge"`
						}
						_ = json.Unmarshal(ev.Data, &p)
						if p.AutoMerge.ApprovedKind != "delegate" || !p.AutoMerge.Policy.ApproverMatches("rev") {
							t.Fatal(string(ev.Data))
						}
						found = true
					}
				}
				if !found {
					t.Fatal("missing automatic merge record")
				}
			} else if sl.Status == flow.SliceApproved {
				t.Fatal("removed delegate retained approval", sl)
			}
			identicalReplay(h, id)
		})
	}
}
func TestStartAutoMergeLiveEvidenceFence(t *testing.T) {
	for _, mode := range []string{"denied", "transient", "concurrent settings"} {
		t.Run(mode, func(t *testing.T) {
			h, id := autoHoldHarness(t)
			readyHold(h, id)
			h.clock.advance(10 * time.Minute)
			req := attemptRequest(h, id)
			h.cfg.ApprovalVerifier = approvalVerifierFunc(func(c context.Context, s flow.ApprovalScope) (flow.ApprovalEvidence, error) {
				switch mode {
				case "denied":
					return flow.ApprovalEvidence{}, flow.ErrApprovalDenied
				case "transient":
					return flow.ApprovalEvidence{}, errors.New("GitHub unavailable")
				case "concurrent settings":
					h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoMergeDelay: new("20m")}))
				}
				return verifiedApproval(c, s)
			})
			h.eng = h.reload()
			result, err := h.eng.StartAutoMerge(ctx(), "github", "start", req)
			wantCode(t, err, flow.CodeConflict)
			for _, ev := range result.Events {
				if ev.Type == flow.EvAutoMergeAttempted {
					t.Fatal("stale evidence attempted merge")
				}
			}
			if sl := projected(h, id); sl.LastAutoMergeAttempt != nil {
				t.Fatal(sl)
			}
		})
	}
}

func TestManualMergeAfterDeterministicFailureHasNoAutomaticRecord(t *testing.T) {
	h, id := autoHoldHarness(t)
	readyHold(h, id)
	h.clock.advance(10 * time.Minute)
	req := attemptRequest(h, id)
	h.ok(h.eng.StartAutoMerge(ctx(), "github", "", req))
	h.ok(h.eng.RecordAutoMergeResult(ctx(), "github", "", flow.AutoMergeResult{AutoMergeStart: req, Outcome: "failed"}))
	result := h.ok(h.eng.PRMergedWith(ctx(), "github", "", id, "pat", flow.MergedPR{Repo: req.Repo, Number: req.Number, HeadSHA: req.HeadSHA}, flow.MergeDetails{AutoMerge: &flow.AutoMergeRecord{ApprovedBy: "forged"}}))
	for _, ev := range result.Events {
		if ev.Type == flow.EvPRMerged {
			var p struct {
				AutoMerge *flow.AutoMergeRecord `json:"auto_merge"`
			}
			_ = json.Unmarshal(ev.Data, &p)
			if p.AutoMerge != nil {
				t.Fatal("manual merge has fabricated provenance", string(ev.Data))
			}
		}
	}
	if sl := projected(h, id); sl.PR.ApprovedKind != "human" || sl.PR.ApprovedBy != "rev" {
		t.Fatal("manual merge lost approval evidence", sl.PR)
	}
}

func TestAutoMergeSuccessRestoresReleaseAfterConcurrentWithdrawal(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.ApprovalVerifier = approvalVerifierFunc(verifiedApproval) })
	h.backlog(1)
	h.approvedItemAt("I1", 1, 2)
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{2})}))
	id := h.claim("runner").SliceID
	h.toReview(id)
	h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, h.slice(id).PR.HeadSHA, "rev", "User", true))
	readyHold(h, id)
	h.clock.advance(10 * time.Minute)
	req := attemptRequest(h, id)
	h.ok(h.eng.StartAutoMerge(ctx(), "github", "", req))
	h.ok(h.eng.PRChangesRequested(ctx(), "github", "", id, "rev"))
	if h.item("I1").Status != flow.ItemExecuting {
		t.Fatal("fixture did not withdraw release")
	}
	claim := h.claim("rework-runner")
	if claim.SliceID != id || !h.slice(id).HoldsExecute {
		t.Fatal("rework not claimed")
	}
	h.ok(h.eng.RecordAutoMergeResult(ctx(), "github", "", flow.AutoMergeResult{AutoMergeStart: req, Outcome: "succeeded"}))
	if h.slice(id).HoldsExecute || h.usage().Execute != 0 {
		t.Fatal("execute slot leaked", h.slice(id), h.usage())
	}
	h.eng.View(func(s *flow.State) {
		if !s.Runs[claim.RunID].Closed {
			t.Fatal("rework run left open")
		}
	})
	if h.item("I1").Status != flow.ItemReleasing || !h.item("I1").HoldsRelease || h.slice(id).Status != flow.SliceMerged {
		t.Fatal("merge skipped release", h.item("I1"), h.slice(id))
	}
	identicalReplay(h, id)
}

func TestAutoMergeRecoveryUsesTrackerClock(t *testing.T) {
	h, id := autoHoldHarness(t)
	readyHold(h, id)
	h.clock.advance(10 * time.Minute)
	req := attemptRequest(h, id)
	h.ok(h.eng.StartAutoMerge(ctx(), "github", "", req))
	result := flow.AutoMergeResult{AutoMergeStart: req, Outcome: "unknown", Recover: true}
	_, err := h.eng.RecordAutoMergeResult(ctx(), "github", "", result)
	wantCode(t, err, flow.CodeConflict)
	h.clock.advance(flow.AutoMergeRecoveryDelay)
	h.ok(h.eng.RecordAutoMergeResult(ctx(), "github", "", result))
	if sl := projected(h, id); sl.AutoMergeHold != nil || sl.MergeAsk == nil {
		t.Fatal(sl)
	}
	identicalReplay(h, id)
}

func TestObservedAutoMergeUsesRecordedHeadWhenOmitted(t *testing.T) {
	h, id := autoHoldHarness(t)
	readyHold(h, id)
	h.clock.advance(10 * time.Minute)
	req := attemptRequest(h, id)
	h.ok(h.eng.StartAutoMerge(ctx(), "github", "", req))
	h.ok(h.eng.RecordAutoMergeResult(ctx(), "github", "", flow.AutoMergeResult{AutoMergeStart: req, Outcome: "unknown"}))
	h.eng = h.reload()
	assertMergeRecord(t, h.ok(h.eng.PRMerged(ctx(), "github", "", id, "pat")))
	identicalReplay(h, id)
}

func autoDelegateHoldHarness(t *testing.T) (*harness, string) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.ApprovalVerifier = approvalVerifierFunc(func(_ context.Context, s flow.ApprovalScope) (flow.ApprovalEvidence, error) {
			kind, allowed := s.Merge.ApprovalKind(s.Item, s.Review, s.Slice.Approvers, s.By, "Bot", false)
			if !allowed {
				return flow.ApprovalEvidence{}, flow.ErrApprovalDenied
			}
			return flow.ApprovalEvidence{SliceID: s.Slice.ID, ReviewID: "review", HeadSHA: s.Slice.PR.HeadSHA, By: s.By, AuthorType: "Bot", Kind: kind}, nil
		})
	})
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1}), Approvers: new([]string{"rev"})}))
	id := h.claim("runner").SliceID
	h.toReview(id)
	h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, h.slice(id).PR.HeadSHA, "rev", "Bot", false))
	return h, id
}

func TestObservedMergeFinalizesActiveAutoMergeHoldOnce(t *testing.T) {
	h, id := autoHoldHarness(t)
	readyHold(h, id)
	h.clock.advance(10 * time.Minute)
	req := attemptRequest(h, id)
	h.ok(h.eng.StartAutoMerge(ctx(), "github", "", req))
	result := h.ok(h.eng.PRMergedWith(ctx(), "github", "observed", id, "pat", flow.MergedPR{Repo: req.Repo, Number: req.Number, HeadSHA: req.HeadSHA}, flow.MergeDetails{}))
	assertMergeRecord(t, result)
	cancelled := 0
	for _, event := range result.Events {
		if event.Type == flow.EvAutoMergeHoldCancelled {
			cancelled++
		}
	}
	sl := projected(h, id)
	if cancelled != 1 || sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.AutoMergeHoldGen != req.Generation+1 || sl.Status != flow.SliceMerged {
		t.Fatal("observed merge must finalize the active hold once", result, sl)
	}
	identicalReplay(h, id)
}

func TestAutoMergeAttemptFencesSliceAndItemDrops(t *testing.T) {
	for _, target := range []string{"last slice", "attempted sibling", "other sibling"} {
		for _, outcome := range []string{"failed", "unknown", "recovered", "succeeded"} {
			for _, conditional := range []bool{false, true} {
				t.Run(target+"/"+outcome+"/conditional="+fmt.Sprint(conditional), func(t *testing.T) {
					var h *harness
					var id string
					if target == "last slice" {
						h, id = autoHoldHarness(t)
					} else {
						h, id = approvedHoldSiblings(t, "siblings", approvalVerifierFunc(verifiedApproval))
						readyHold(h, "I1.2")
					}
					readyHold(h, id)
					h.clock.advance(10 * time.Minute)
					req := attemptRequest(h, id)
					h.ok(h.eng.StartAutoMerge(ctx(), "github", "start", req))
					dropID := id
					if target == "other sibling" {
						dropID = "I1.2"
					}
					pre := flow.SliceDropPreconditions{}
					if conditional {
						sl := projected(h, dropID)
						pre.ExpectedStatus, pre.ExpectedRun = new(sl.Status), new(sl.RunID)
					}
					before := ""
					h.eng.View(func(s *flow.State) {
						data, err := json.Marshal(s)
						if err != nil {
							t.Fatal(err)
						}
						before = string(data)
					})
					seq := h.eng.LastSeq()
					result, err := h.eng.DropSliceExpected(ctx(), "pat", "drop", dropID, "Refile", pre)
					wantCode(t, err, flow.CodeConflict)
					if !strings.Contains(err.Error(), req.AttemptID) || !strings.Contains(err.Error(), id) || len(result.Events) != 0 || h.eng.LastSeq() != seq || h.eng.Seen("drop") {
						t.Fatal("drop refusal lost fence or wrote events", result, err)
					}
					h.eng.View(func(s *flow.State) {
						data, err := json.Marshal(s)
						if err != nil {
							t.Fatal(err)
						}
						if string(data) != before {
							t.Fatal("refused drop changed state")
						}
					})
					identicalReplay(h, id)
					h.eng = h.reload()
					completion := flow.AutoMergeResult{AutoMergeStart: req, Outcome: outcome}
					if outcome == "recovered" {
						completion.Outcome, completion.Recover = "unknown", true
						h.clock.advance(flow.AutoMergeRecoveryDelay)
					}
					h.ok(h.eng.RecordAutoMergeResult(ctx(), "github", "result", completion))
					identicalReplay(h, id)
					h.eng = h.reload()
					if outcome == "succeeded" && dropID == id {
						_, err = h.eng.DropSliceExpected(ctx(), "pat", "drop", dropID, "Refile", pre)
						wantCode(t, err, flow.CodeConflict)
						if projected(h, id).Status != flow.SliceMerged {
							t.Fatal("success lost merged state")
						}
						return
					}
					h.ok(h.eng.DropSliceExpected(ctx(), "pat", "drop", dropID, "Refile", pre))
					identicalReplay(h, dropID)
					h.eng = h.reload()
					if !h.ok(h.eng.DropSliceExpected(ctx(), "pat", "drop", dropID, "Refile", pre)).Duplicate {
						t.Fatal("drop retry")
					}
					_, err = h.eng.RecordAutoMergeResult(ctx(), "github", "late", flow.AutoMergeResult{AutoMergeStart: req, Outcome: "succeeded"})
					wantCode(t, err, flow.CodeConflict)
					h.eng.View(func(s *flow.State) {
						for _, sl := range s.Slices {
							if sl.Status == flow.SliceDropped && sl.AutoMergeHold != nil && sl.AutoMergeHold.AttemptID != "" {
								t.Fatal("dropped slice retained active attempt", sl)
							}
						}
					})
					if target == "last slice" && h.item("I1").Status != flow.ItemDropped {
						t.Fatal("last slice did not drop item")
					}
					sl := projected(h, dropID)
					observation := flow.DroppedPRObservation{SliceID: dropID, Repo: sl.PR.Repo, Number: sl.PR.Number}
					h.ok(h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(observation), observation))
					if sl = projected(h, dropID); sl.Status != flow.SliceDropped || sl.DroppedPRMerged == nil {
						t.Fatal("retained PR merge lost drop", sl)
					}
					identicalReplay(h, dropID)
				})
			}
		}
	}
}
