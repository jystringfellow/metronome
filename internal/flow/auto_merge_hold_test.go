package flow_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

type approvalVerifierFunc func(context.Context, flow.ApprovalScope) (flow.ApprovalEvidence, error)

func (f approvalVerifierFunc) VerifyApproval(ctx context.Context, s flow.ApprovalScope) (flow.ApprovalEvidence, error) {
	return f(ctx, s)
}
func verifiedApproval(_ context.Context, s flow.ApprovalScope) (flow.ApprovalEvidence, error) {
	kind, allowed := s.Merge.ApprovalKind(s.Item, s.Review, s.Slice.Approvers, s.By, "User", true)
	if !allowed {
		return flow.ApprovalEvidence{}, errors.New("ineligible")
	}
	return flow.ApprovalEvidence{SliceID: s.Slice.ID, ReviewID: "review-1", HeadSHA: s.Slice.PR.HeadSHA, By: s.By, AuthorType: "User", CanWrite: true, Kind: kind}, nil
}
func autoHoldHarness(t *testing.T) (*harness, string) {
	h := newHarness(t, func(c *flow.Config) { c.ApprovalVerifier = approvalVerifierFunc(verifiedApproval) })
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	tiers := []int{1}
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers}))
	id := h.claim("runner").SliceID
	h.toReview(id)
	h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, h.slice(id).PR.HeadSHA, "rev", "User", true))
	return h, id
}
func readyHold(h *harness, id string) flow.Result {
	h.t.Helper()
	pr := h.slice(id).PR
	return h.ok(h.eng.MergeReadiness(ctx(), "github", "", id, pr.Repo, pr.Number, pr.HeadSHA, "", true, ""))
}
func projected(h *harness, id string) flow.Slice {
	var sl flow.Slice
	h.eng.View(func(s *flow.State) { sl = s.SliceView(id) })
	return sl
}
func identicalReplay(h *harness, id string) {
	h.t.Helper()
	before := projected(h, id)
	var beforeState, afterState []byte
	h.eng.View(func(s *flow.State) { beforeState, _ = json.Marshal(s) })
	reloaded := h.reload()
	var after flow.Slice
	reloaded.View(func(s *flow.State) { after = s.SliceView(id); afterState, _ = json.Marshal(s) })
	if string(beforeState) != string(afterState) {
		h.t.Fatal("complete state differs after replay")
	}
	if !reflect.DeepEqual(before, after) {
		h.t.Fatalf("replay differs:\n%+v\n%+v", before, after)
	}
}
func TestAutoMergeHoldLifecycleAndReplay(t *testing.T) {
	h, id := autoHoldHarness(t)
	result := readyHold(h, id)
	wantEventTypes(t, result, flow.EvAutoMergeHoldStarted, flow.EvFlagRaised)
	sl := projected(h, id)
	if sl.AutoMergeHold == nil || sl.AutoMergeHoldAsk == nil || !sl.AutoMergeHoldAsk.TimeoutAt.IsZero() || sl.HoldsExecute || sl.HoldsReview || sl.MergeAsk != nil || sl.AutoMergeHoldGen != 1 {
		t.Fatal(sl)
	}
	expiry := sl.AutoMergeHold.ExpiresAt
	identicalReplay(h, id)
	if len(readyHold(h, id).Events) != 0 || !projected(h, id).AutoMergeHold.ExpiresAt.Equal(expiry) {
		t.Fatal("duplicate ready extended hold")
	}
	_, err := h.eng.ProposeAction(proposalAuth("bot"), "bot", "", answerRequest(sl.AutoMergeHoldAsk.ID))
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ResolveFlag(ctx(), "pat", "", sl.AutoMergeHoldAsk.ID, "yes")
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.MergeReadiness(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, "", false, "not ready"))
	if got := projected(h, id); got.AutoMergeHold != nil || got.AutoMergeHoldAsk != nil || got.AutoMergeHoldGen != 2 {
		t.Fatal(got)
	}
	identicalReplay(h, id)
	readyHold(h, id)
	if got := projected(h, id); got.AutoMergeHoldGen != 3 {
		t.Fatal(got)
	}
	h.ok(h.eng.WithdrawMergeAsk(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, sl.AutoMergeHoldAsk.ID, "stale withdrawal"))
	if projected(h, id).AutoMergeHold == nil {
		t.Fatal("stale withdrawal cancelled newer hold")
	}
	// Views cannot mutate hold provenance or policy.
	copy := projected(h, id)
	copy.AutoMergeHold.Approvals[0].By = "other"
	copy.AutoMergeHold.Policy.AutoTiers[0] = 3
	if got := projected(h, id); got.AutoMergeHold.Approvals[0].By != "rev" || got.AutoMergeHold.Policy.AutoTiers[0] != 1 {
		t.Fatal(got)
	}
}
func TestAutoMergeVetoPreservesHoldSnapshot(t *testing.T) {
	h, id := autoHoldHarness(t)
	readyHold(h, id)
	before := projected(h, id)
	want, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "", id, "Please revise"))
	got, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatal("veto mutated the earlier approved PR, hold or ask snapshot")
	}
	current := projected(h, id)
	if current.PR.ApprovedSHA != "" || current.AutoMergeHold != nil || current.AutoMergeHoldAsk != nil || current.AutoMergeVeto == nil {
		t.Fatal("fresh view does not reflect the veto", current)
	}
	// A board reader must not be able to change the persistent veto or PR.
	current.AutoMergeVeto.Reason = "changed by reader"
	current.PR.HeadSHA = "changed by reader"
	fresh := projected(h, id)
	if fresh.AutoMergeVeto.Reason != "Please revise" || fresh.PR.HeadSHA != before.PR.HeadSHA {
		t.Fatal("slice view shares veto or PR state with the tracker", fresh)
	}
	identicalReplay(h, id)
}

func TestAutoMergeHoldEligibility(t *testing.T) {
	for _, test := range []string{"human", "no verifier", "unverified kind", "non auto tier", "unconfirmed", "adopted", "manual head", "veto", "sibling unverified", "multiple repos", "merged foreign sibling", "delegate removed"} {
		t.Run(test, func(t *testing.T) {
			h, id := autoHoldHarness(t)
			h.eng.View(func(s *flow.State) {
				sl := s.Slices[id]
				it := s.Items[sl.ItemID]
				switch test {
				case "unverified kind":
					sl.PR.ApprovedKind = ""
				case "unconfirmed":
					it.PlanConfirmedTier = false
				case "adopted":
					sl.Adopted = &flow.AdoptedPR{}
				case "manual head":
					sl.AutoMergeManualHead = sl.PR.HeadSHA
				case "veto":
					sl.AutoMergeVeto = &flow.AutoMergeVeto{Reason: "stop"}
				case "sibling unverified", "multiple repos", "merged foreign sibling":
					sib := *sl
					pr := *sl.PR
					sib.PR = &pr
					sib.ID = "I1.2"
					sib.Seq = 2
					if test == "sibling unverified" {
						sib.PR.ApprovedKind = ""
					} else {
						sib.PR.Repo = "acme/other"
					}
					if test == "merged foreign sibling" {
						sib.Status = flow.SliceMerged
					}
					s.Slices[sib.ID] = &sib
					it.Slices = append(it.Slices, sib.ID)
				case "delegate removed":
					sl.PR.ApprovedKind = "delegate"
					sl.PR.ApprovedBy = "team[bot]"
				}
			})
			if test == "non auto tier" {
				tiers := []int{2}
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers}))
			}
			if test == "no verifier" {
				h.cfg.ApprovalVerifier = nil
				h.eng = h.reload()
			}
			readyHold(h, id)
			got := projected(h, id)
			hold := test == "human" || test == "merged foreign sibling"
			if (got.AutoMergeHold != nil) != hold || (got.MergeAsk == nil) != hold {
				t.Fatal(got)
			}
		})
	}
}
func TestAutoMergeHoldCancellations(t *testing.T) {
	for _, test := range []string{"unready", "dropped unready", "failed checks", "head", "rework", "review settings", "merge settings", "inherit settings", "merged", "sibling withdrawal", "drop plan", "parked", "append amend", "PR replaced"} {
		t.Run(test, func(t *testing.T) {
			h, id := autoHoldHarness(t)
			readyHold(h, id)
			sl := projected(h, id)
			switch test {
			case "unready", "dropped unready":
				if test == "dropped unready" {
					h.eng.View(func(s *flow.State) { s.Items["I1"].Status = flow.ItemDropped })
				}
				h.ok(h.eng.MergeReadiness(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, "", false, "lost readiness"))
			case "failed checks":
				h.ok(h.eng.ChecksCompletedWith(ctx(), "github", "", id, sl.PR.HeadSHA, false, false))
			case "head":
				h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, "new-head"))
			case "rework":
				h.ok(h.eng.PRRework(ctx(), "github", "", id, sl.PR.HeadSHA, flow.ResumeConflictsWithBase, "conflict", flow.ReworkOutcome{}))
			case "review settings":
				h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{TrustedBots: new([]string{"example"})}))
			case "merge settings":
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{})}))
			case "inherit settings":
				h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"merge.auto_tiers"}))
			case "merged":
				h.ok(h.eng.PRMerged(ctx(), "github", "", id, "pat"))
			case "drop plan":
				h.eng.View(func(s *flow.State) { s.Items["I1"].Status = flow.ItemPlanning })
				h.ok(h.eng.DropPlan(ctx(), "pat", "", "I1"))
			case "parked":
				h.eng.View(func(s *flow.State) {
					s.Slices[id].Status = flow.SliceStalled
					s.Slices[id].StalledAt = h.clock.now.Add(-h.cfg.StallTimeout)
				})
				h.ok(h.eng.Tick(ctx()))
			case "append amend":
				h.eng.View(func(s *flow.State) {
					s.Items["I1"].Amend = &flow.PlanAmend{Revision: 123, Phase: "proposed", Source: "hand", Approver: "pat", ProposedBy: "planner", Patch: []flow.SliceSpec{{Title: "Additional slice", Repo: "acme/app"}}}
				})
				revision := int64(123)
				h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "", "I1", nil, &revision))
			case "PR replaced":
				h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number+1, sl.PR.HeadSHA))

			case "sibling withdrawal":
				h.eng.View(func(s *flow.State) {
					sib := *s.Slices[id]
					pr := *sib.PR
					sib.ID = "I1.2"
					sib.PR = &pr
					sib.AutoMergeHold = nil
					s.Slices[sib.ID] = &sib
					s.Items["I1"].Slices = append(s.Items["I1"].Slices, sib.ID)
				})
				h.ok(h.eng.PROpened(ctx(), "github", "", "I1.2", sl.PR.Repo, sl.PR.Number, "new-head"))
			}
			got := projected(h, id)
			if got.AutoMergeHold != nil || got.AutoMergeHoldAsk != nil || got.AutoMergeHoldGen != 2 {
				t.Fatal(got)
			}
			if test != "dropped unready" && test != "sibling withdrawal" && test != "drop plan" && test != "parked" && test != "append amend" {
				identicalReplay(h, id)
			}
		})
	}
}
func TestAutoMergeVetoPersistenceAuthorityAndHumanClear(t *testing.T) {
	h, id := autoHoldHarness(t)
	readyHold(h, id)
	_, err := h.eng.VetoAutoMerge(ctx(), "other", "", id, "stop")
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.VetoAutoMerge(ctx(), "pat", "", id, " ")
	wantCode(t, err, flow.CodeInvalid)
	h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "veto-1", id, "Please revise"))
	identicalReplay(h, id)
	if got := projected(h, id); got.Status != flow.SliceQueued || got.AutoMergeHold != nil || got.AutoMergeVeto == nil || got.ReworkReason != flow.ResumeAutoMergeVeto || got.PR.ApprovedSHA != "" {
		t.Fatal(got)
	}
	if !h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "veto-1", id, "Please revise")).Duplicate {
		t.Fatal("veto retry not idempotent")
	}
	claim := h.claim("runner")
	if h.history(claim.RunID).AutoMergeVetoReason != "Please revise" || len(h.history(claim.RunID).Asks) != 0 {
		t.Fatal(h.history(claim.RunID))
	}
	_, err = h.eng.Submit(ctx(), "runner", "", claim.RunID, "wrong-branch")
	wantCode(t, err, flow.CodeConflict)
	branch := h.history(claim.RunID).Branch
	h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, branch))
	pr := h.slice(id).PR
	h.ok(h.eng.PROpened(ctx(), "github", "", id, pr.Repo, pr.Number, "next-head"))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, "next-head", true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "", id))
	if h.slice(id).AutoMergeVeto == nil {
		t.Fatal("head change lost veto")
	}
	// A verified human may override even after auto_tiers is cleared.
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{})}))
	h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, "next-head", "rev", "User", true))
	readyHold(h, id)
	if got := projected(h, id); got.AutoMergeVeto != nil || got.AutoMergeHold != nil || got.MergeAsk == nil || got.AutoMergeManualHead != "next-head" {
		t.Fatal(got)
	}
	identicalReplay(h, id)
}
func TestAutoMergeHoldExpiryAndClearReplay(t *testing.T) {
	h, id := autoHoldHarness(t)
	readyHold(h, id)
	sl := projected(h, id)
	hold := sl.AutoMergeHold
	expire := func(gen int) flow.Result {
		return h.ok(h.eng.ExpireAutoMergeHold(ctx(), "github", "", id, hold.Repo, hold.Number, hold.HeadSHA, gen))
	}
	if len(expire(hold.Generation).Events) != 0 {
		t.Fatal("early expiry")
	}
	h.clock.advance(10 * time.Minute)
	if len(expire(hold.Generation+1).Events) != 0 {
		t.Fatal("stale generation expired hold")
	}
	wantEventTypes(t, expire(hold.Generation), flow.EvAutoMergeHoldExpired, flow.EvFlagResolved, flow.EvFlagRaised)
	if len(expire(hold.Generation).Events) != 0 {
		t.Fatal("duplicate expiry")
	}
	readyHold(h, id)
	got := projected(h, id)
	if got.AutoMergeHold != nil || got.MergeAsk == nil || got.AutoMergeManualHead != hold.HeadSHA {
		t.Fatal(got)
	}
	identicalReplay(h, id)
	h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "", id, "wait"))
	h.ok(h.eng.ClearAutoMergeVeto(ctx(), "pat", "", id))
	if got := h.slice(id); got.AutoMergeVeto != nil || got.Status != flow.SliceQueued || got.PR.ApprovedSHA != "" {
		t.Fatal(got)
	}
	identicalReplay(h, id)
}

func TestAutoMergeVerifierCannotRacePolicyOrHead(t *testing.T) {
	for _, change := range []string{"policy", "head", "veto"} {
		t.Run(change, func(t *testing.T) {
			h, id := autoHoldHarness(t)
			h.cfg.ApprovalVerifier = approvalVerifierFunc(func(ctx context.Context, s flow.ApprovalScope) (flow.ApprovalEvidence, error) {
				// Reentrant engine access proves no writer lock is held during GitHub reads.
				switch change {
				case "policy":
					h.ok(h.eng.SetMergeSettings(ctx, "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{})}))
				case "head":
					h.ok(h.eng.PROpened(ctx, "github", "", id, s.Slice.PR.Repo, s.Slice.PR.Number, "new-head"))
				case "veto":
					h.ok(h.eng.VetoAutoMerge(ctx, "pat", "", id, "wait"))
				}
				return verifiedApproval(ctx, s)
			})
			h.eng = h.reload()
			pr := h.slice(id).PR
			result, err := h.eng.MergeReadiness(ctx(), "github", "", id, pr.Repo, pr.Number, pr.HeadSHA, "", true, "")
			if err != nil && flow.CodeOf(err) != flow.CodeConflict {
				t.Fatal(result, err)
			}
			if h.slice(id).AutoMergeHold != nil {
				t.Fatal("stale evidence started a hold")
			}
		})
	}
}

func TestAutoMergeVetoCannotBeClearedWithForgedApproval(t *testing.T) {
	h, id := autoHoldHarness(t)
	readyHold(h, id)
	h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "", id, "wait"))
	// Rework is brought back to review, retaining the standing veto.
	pr := h.slice(id).PR
	h.ok(h.eng.ReworkFixed(ctx(), "github", "", id, pr.Repo, pr.Number, "new-head", "runner"))
	h.cfg.ApprovalVerifier = approvalVerifierFunc(func(context.Context, flow.ApprovalScope) (flow.ApprovalEvidence, error) {
		return flow.ApprovalEvidence{}, errors.New("review missing")
	})
	h.eng = h.reload()
	_, err := h.eng.PRApprovedWith(ctx(), "github", "", id, "new-head", "rev", "User", true)
	wantCode(t, err, flow.CodeConflict)
	if h.slice(id).AutoMergeVeto == nil || h.slice(id).Status != flow.SliceInReview {
		t.Fatal(h.slice(id))
	}
}

func TestRestoreApprovalDoesNotResurrectRemovedDelegate(t *testing.T) {
	for _, field := range []string{"approvers", "auto_tiers", "inherit approvers", "inherit auto_tiers", "unchanged"} {
		t.Run(field, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItemAt("I1", 1, 1)
			h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1}), Approvers: new([]string{"rev"})}))
			id := h.claim("runner").SliceID
			h.toReview(id)
			head := h.slice(id).PR.HeadSHA
			h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, head, "rev", "Bot", false))
			if h.slice(id).PR.ApprovedKind != "delegate" {
				t.Fatal("fixture did not record a delegate approval")
			}
			h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, false))
			h.ok(h.eng.PRRework(ctx(), "github", "", id, head, flow.ResumeChecksFailedAfterApproval, "red", flow.ReworkOutcome{}))
			switch field {
			case "approvers":
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{Approvers: new([]string{})}))
			case "auto_tiers":
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{})}))
			case "inherit approvers":
				h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"merge.approvers"}))
			case "inherit auto_tiers":
				h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"merge.auto_tiers"}))
			}
			pr := h.slice(id).PR
			h.ok(h.eng.ReworkFixed(ctx(), "github", "", id, pr.Repo, pr.Number, head, ""))
			got := h.slice(id)
			if field == "unchanged" {
				if got.Status != flow.SliceApproved || got.PR.ApprovedKind != "delegate" {
					t.Fatal("eligible delegate was not restored", got)
				}
			} else if got.Status == flow.SliceApproved || got.PR.ApprovedKind == "delegate" {
				t.Fatal("stale delegate restored", got)
			}
			identicalReplay(h, id)
		})
	}
}

func TestAutoMergeVetoAuthorizedRoles(t *testing.T) {
	for _, role := range []string{"owner", "item approver", "slice approver", "workstream owner", "operator"} {
		t.Run(role, func(t *testing.T) {
			h, id := autoHoldHarness(t)
			readyHold(h, id)
			actor := "pat"
			switch role {
			case "item approver":
				actor = "other"
				h.eng.View(func(s *flow.State) { s.Items["I1"].Approver = actor })
			case "slice approver":
				actor = "rev"
			case "workstream owner":
				actor = "other"
				h.ok(h.eng.AddOwner(ctx(), "operator", "", "default", actor))
			case "operator":
				actor = "operator"
			}
			h.ok(h.eng.VetoAutoMerge(ctx(), actor, "", id, "wait"))
			h.ok(h.eng.ClearAutoMergeVeto(ctx(), actor, "", id))
			if h.slice(id).AutoMergeVeto != nil {
				t.Fatal("clear failed")
			}
		})
	}
}

func TestAutoMergeDelegateHoldAndPolicyCancellation(t *testing.T) {
	for _, field := range []string{"approvers", "auto_tiers", "inherit approvers", "inherit auto_tiers"} {
		t.Run(field, func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) {
				cfg.ApprovalVerifier = approvalVerifierFunc(func(_ context.Context, s flow.ApprovalScope) (flow.ApprovalEvidence, error) {
					kind, allowed := s.Merge.ApprovalKind(s.Item, s.Review, s.Slice.Approvers, s.By, "Bot", false)
					if !allowed {
						return flow.ApprovalEvidence{}, errors.New("delegate ineligible")
					}
					return flow.ApprovalEvidence{SliceID: s.Slice.ID, ReviewID: "delegate-review", HeadSHA: s.Slice.PR.HeadSHA, By: s.By, AuthorType: "Bot", Kind: kind}, nil
				})
			})
			h.backlog(1)
			h.approvedItemAt("I1", 1, 1)
			h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1}), Approvers: new([]string{"rev"})}))
			id := h.claim("runner").SliceID
			h.toReview(id)
			h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, h.slice(id).PR.HeadSHA, "rev", "Bot", false))
			readyHold(h, id)
			if h.slice(id).AutoMergeHold == nil {
				t.Fatal("eligible delegate did not start a hold")
			}
			identicalReplay(h, id)
			switch field {
			case "approvers":
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{Approvers: new([]string{})}))
			case "auto_tiers":
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{})}))
			case "inherit approvers":
				h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"merge.approvers"}))
			case "inherit auto_tiers":
				h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"merge.auto_tiers"}))
			}
			if sl := projected(h, id); sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.AutoMergeHoldGen != 2 {
				t.Fatal(sl)
			}
			identicalReplay(h, id)
		})
	}
}

func TestAutoMergePlanGateConfirmedHold(t *testing.T) {
	h := planGateHarness(t, flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}, new(1))
	h.cfg.ApprovalVerifier = approvalVerifierFunc(verifiedApproval)
	h.eng = h.reload()
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1})}))
	proposeWithToken(h, claimGatePlan(h))
	id := h.claim("runner").SliceID
	h.toReview(id)
	h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, h.slice(id).PR.HeadSHA, "rev", "User", true))
	readyHold(h, id)
	if h.slice(id).AutoMergeHold == nil || h.item("I1").PlanApprovedBy != "" {
		t.Fatal(h.slice(id), h.item("I1"))
	}
	identicalReplay(h, id)
}

func TestAutoMergeHoldSlackProjection(t *testing.T) {
	h, id := autoHoldHarness(t)
	readyHold(h, id)
	asks := h.eng.SlackAsks()
	found := false
	for _, ask := range asks {
		if ask.SliceID == id && ask.Ask == flow.AskAutoMergeHold {
			found = true
		}
	}
	if !found {
		t.Fatal(asks)
	}
}

// Both siblings are created, approved and withdrawn through commands so replay
// also verifies the item-wide cancellation and release-capacity accounting.
func TestAutoMergeSiblingWithdrawalCancelsAllHolds(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.ApprovalVerifier = approvalVerifierFunc(verifiedApproval) })
	h.backlog(1)
	h.approvedItemAt("I1", 2, 1)
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1})}))
	for i := range 2 {
		claim := h.claim("runner")
		id, head := claim.SliceID, "head-"+claim.SliceID
		h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "metronome/"+id))
		h.ok(h.eng.PROpened(ctx(), "github", "", id, "acme/app", 10+i, head))
		h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, true))
		h.ok(h.eng.ReadyForReview(ctx(), "github", "", id))
		h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, head, "rev", "User", true))
	}
	for _, id := range []string{"I1.1", "I1.2"} {
		readyHold(h, id)
		if projected(h, id).AutoMergeHold == nil {
			t.Fatal("missing sibling hold", id)
		}
	}
	identicalReplay(h, "I1.1")
	pr := h.slice("I1.2").PR
	result := h.ok(h.eng.PROpened(ctx(), "github", "", "I1.2", pr.Repo, pr.Number, "new-sibling-head"))
	cancelled := 0
	for _, event := range result.Events {
		if event.Type == flow.EvAutoMergeHoldCancelled {
			cancelled++
		}
	}
	if cancelled != 2 {
		t.Fatal("expected one cancellation per sibling", result)
	}
	for _, id := range []string{"I1.1", "I1.2"} {
		if sl := projected(h, id); sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.AutoMergeHoldGen != 2 {
			t.Fatal(sl)
		}
		identicalReplay(h, id)
	}
	readyHold(h, "I1.1")
	if sl := projected(h, "I1.1"); sl.AutoMergeHold != nil || sl.MergeAsk != nil {
		t.Fatal("unapproved sibling allowed readiness", sl)
	}
}
