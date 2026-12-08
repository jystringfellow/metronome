package flow_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	current.AutoMergeVeto.Reason = "changed by reader"
	current.PR.HeadSHA = "changed by reader"
	fresh := projected(h, id)
	if fresh.AutoMergeVeto.Reason != "Please revise" || fresh.PR.HeadSHA != before.PR.HeadSHA {
		t.Fatal("slice view shares veto or PR state with the tracker", fresh)
	}
	identicalReplay(h, id)
}

func approvedHoldSiblings(t *testing.T, mode string, verifier flow.ApprovalVerifier) (*harness, string) {
	t.Helper()
	h := newHarness(t, func(c *flow.Config) { c.ApprovalVerifier = verifier })
	h.backlog(1)
	h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
	repo := "acme/app"
	if mode == "multiple repos" || mode == "merged foreign sibling" {
		repo = "acme/other"
	}
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{{Title: "First", Repo: "acme/app", Approvers: []string{"rev"}}, {Title: "Second", Repo: repo, Approvers: []string{"rev"}}}, ""))
	tier := 1
	if mode == "release" {
		tier = 2
	} else if mode == "release3" {
		tier = 3
	}
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", &tier))
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{tier})}))
	for i, repo := range []string{"acme/app", repo} {
		claim := h.claim("runner")
		id, head := claim.SliceID, "head-"+claim.SliceID
		h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "metronome/"+id))
		h.ok(h.eng.PROpened(ctx(), "github", "", id, repo, 10+i, head))
		h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, true))
		h.ok(h.eng.ReadyForReview(ctx(), "github", "", id))
		if mode == "sibling unverified" && i == 1 {
			h.ok(h.eng.PRApproved(ctx(), "github", "", id, head, "rev"))
		} else {
			h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, head, "rev", "User", true))
		}
	}
	if mode == "merged foreign sibling" {
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.2", "pat"))
	}
	return h, "I1.1"
}

func TestAutoMergeHoldEligibility(t *testing.T) {
	for _, test := range []string{"human", "siblings", "unverified kind", "non auto tier", "adopted unconfirmed", "manual head", "veto", "sibling unverified", "multiple repos", "merged foreign sibling", "delegate removed", "checks blocked"} {
		t.Run(test, func(t *testing.T) {
			calls := 0
			verifier := approvalVerifierFunc(func(ctx context.Context, scope flow.ApprovalScope) (flow.ApprovalEvidence, error) {
				calls++
				return verifiedApproval(ctx, scope)
			})
			h, id := autoHoldHarness(t)
			switch test {
			case "siblings", "sibling unverified", "multiple repos", "merged foreign sibling":
				h, id = approvedHoldSiblings(t, test, verifier)
			case "unverified kind":
				pr := h.slice(id).PR
				h.ok(h.eng.PROpened(ctx(), "github", "", id, pr.Repo, pr.Number, "next-head"))
				h.reapprove(id, "next-head")
			case "adopted unconfirmed":
				h = newHarness(t, nil)
				req := adoption()
				h.ok(h.eng.AdoptPR(ctx(), "github", "", req))
				id = "I1.1"
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{0, 1, 2, 3})}))
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, req.HeadSHA, true))
				h.ok(h.eng.ReadyForReview(ctx(), "github", "", id))
				h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, req.HeadSHA, "rev", "User", true))
			case "non auto tier":
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{2})}))
			case "manual head":
				readyHold(h, id)
				hold := h.slice(id).AutoMergeHold
				h.clock.advance(10 * time.Minute)
				h.ok(h.eng.ExpireAutoMergeHold(ctx(), "github", "", id, hold.Repo, hold.Number, hold.HeadSHA, hold.Generation))
			case "veto":
				h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "", id, "wait"))
			case "delegate removed":
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{Approvers: new([]string{"rev"})}))
				pr := h.slice(id).PR
				h.ok(h.eng.PROpened(ctx(), "github", "", id, pr.Repo, pr.Number, "delegate-head"))
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, "delegate-head", true))
				h.ok(h.eng.ReadyForReview(ctx(), "github", "", id))
				h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, "delegate-head", "rev", "Bot", false))
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{Approvers: new([]string{})}))
			case "checks blocked":
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, h.slice(id).PR.HeadSHA, false))
			}
			h.cfg.ApprovalVerifier = verifier
			h.eng = h.reload()
			readyHold(h, id)
			got := projected(h, id)
			hold := test == "human" || test == "siblings" || test == "merged foreign sibling"
			blocked := test == "checks blocked" || test == "veto"
			if (got.AutoMergeHold != nil) != hold || (got.MergeAsk != nil) != (!hold && !blocked) {
				t.Fatal(got)
			}
			wantCalls := 0
			if hold {
				wantCalls = 1
			}
			if test == "siblings" {
				wantCalls = 2
			}
			if calls != wantCalls {
				t.Fatalf("verifier calls = %d, want %d", calls, wantCalls)
			}
			identicalReplay(h, id)
		})
	}
}

func TestAutoMergeHoldRequiresLiveSiblingApproval(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		t.Run(fmt.Sprint("unavailable=", unavailable), func(t *testing.T) {
			var checked []string
			missing := true
			verifier := approvalVerifierFunc(func(ctx context.Context, scope flow.ApprovalScope) (flow.ApprovalEvidence, error) {
				checked = append(checked, scope.Slice.ID)
				if missing && scope.Slice.ID == "I1.2" {
					if unavailable {
						return flow.ApprovalEvidence{}, errors.New("GitHub unavailable")
					}
					return flow.ApprovalEvidence{}, flow.ErrApprovalDenied
				}
				return verifiedApproval(ctx, scope)
			})
			h, id := approvedHoldSiblings(t, "human", verifier)
			pr := h.slice(id).PR
			call := func() (flow.Result, error) {
				return h.eng.MergeReadiness(ctx(), "github", "sibling-ready", id, pr.Repo, pr.Number, pr.HeadSHA, "", true, "")
			}
			seq := h.eng.LastSeq()
			_, err := call()
			if !reflect.DeepEqual(checked, []string{"I1.1", "I1.2"}) {
				t.Fatal("not every sibling approval was verified", checked)
			}
			got := projected(h, id)
			if got.AutoMergeHold != nil || got.AutoMergeHoldAsk != nil || projected(h, "I1.2").AutoMergeHold != nil {
				t.Fatal("recorded sibling approval started a hold without live evidence")
			}
			if unavailable {
				if err == nil || h.eng.LastSeq() != seq || h.eng.Seen("sibling-ready") || got.MergeAsk != nil {
					t.Fatal("unavailable sibling evidence changed readiness", got, err)
				}
				identicalReplay(h, id)
				h.eng = h.reload()
				missing = false
				h.ok(call())
				if hold := projected(h, id).AutoMergeHold; hold == nil || len(hold.Approvals) != 2 {
					t.Fatal("same-ID retry did not capture both live approvals", hold)
				}
			} else if err != nil || got.MergeAsk == nil {
				t.Fatal("denied sibling approval did not fall back to manual merge", got, err)
			}
			identicalReplay(h, id)
		})
	}
}

func TestAutoMergeHoldCancellations(t *testing.T) {
	for _, test := range []string{"unready", "failed checks", "head", "rework", "review settings", "merge settings", "inherit settings", "merged", "parked", "PR replaced"} {
		t.Run(test, func(t *testing.T) {
			h, id := autoHoldHarness(t)
			readyHold(h, id)
			sl := projected(h, id)
			switch test {
			case "unready":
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
			case "parked":
				h.ok(h.eng.PRRework(ctx(), "github", "", id, sl.PR.HeadSHA, flow.ResumeConflictsWithBase, "conflict", flow.ReworkOutcome{}))
				claim := h.claim("runner")
				h.ok(h.eng.ReleaseRun(ctx(), "runner", "", claim.RunID))
				h.clock.advance(h.cfg.StallTimeout)
				h.ok(h.eng.Tick(ctx()))
				if !h.slice(id).Front || h.slice(id).Status != flow.SliceQueued {
					t.Fatal("slice was not parked", h.slice(id))
				}
			case "PR replaced":
				h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number+1, sl.PR.HeadSHA))

			}
			got := projected(h, id)
			if got.AutoMergeHold != nil || got.AutoMergeHoldAsk != nil || got.AutoMergeHoldGen != 2 {
				t.Fatal(got)
			}
			identicalReplay(h, id)
		})
	}
}

func TestAutoMergeHoldCombinedInheritance(t *testing.T) {
	h, id := autoHoldHarness(t)
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{TrustedBots: new([]string{"example"})}))
	readyHold(h, id)
	before := projected(h, id)
	if before.AutoMergeHold == nil || before.AutoMergeHoldGen != 1 || before.AutoMergeHoldAsk == nil {
		t.Fatal(before)
	}
	result := h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"merge.auto_tiers", "review.trusted_bots"}))
	count := 0
	const reason = "merge policy eligibility changed"
	for _, event := range result.Events {
		if event.Type == flow.EvAutoMergeHoldCancelled {
			count++
			var data struct {
				SliceID string `json:"slice_id"`
				Reason  string `json:"reason"`
			}
			if err := json.Unmarshal(event.Data, &data); err != nil || data.SliceID != id || data.Reason != reason {
				t.Fatal(data, err)
			}
		}
	}
	if got := projected(h, id); count != 1 || got.AutoMergeHoldGen != 2 || got.AutoMergeHold != nil || got.AutoMergeHoldAsk != nil {
		t.Fatal(count, got)
	}
	h.eng.View(func(s *flow.State) {
		if ask := s.Flags[before.AutoMergeHoldAsk.ID]; !ask.Closed || ask.Answer != reason {
			t.Fatal(ask)
		}
	})
	identicalReplay(h, id)
}

func TestAutoMergeHoldWaitsForSiblingChecksRerun(t *testing.T) {
	calls := 0
	verifier := approvalVerifierFunc(func(ctx context.Context, scope flow.ApprovalScope) (flow.ApprovalEvidence, error) {
		calls++
		return verifiedApproval(ctx, scope)
	})
	h, id := approvedHoldSiblings(t, "siblings", verifier)
	for _, sibling := range []string{id, "I1.2"} {
		readyHold(h, sibling)
	}
	sibling := projected(h, "I1.2")
	h.ok(h.eng.ChecksCompletedWith(ctx(), "github", "", sibling.ID, sibling.PR.HeadSHA, false, false))
	for _, siblingID := range []string{id, sibling.ID} {
		if sl := projected(h, siblingID); sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.AutoMergeHoldGen != 2 {
			t.Fatal("failed sibling checks retained a hold", sl)
		}
	}
	if projected(h, sibling.ID).Status != flow.SliceApproved {
		t.Fatal("checks rerun must preserve approval")
	}
	calls = 0
	readyHold(h, id)
	if sl := projected(h, id); sl.AutoMergeHold != nil || sl.MergeAsk == nil || calls != 0 {
		t.Fatal("red sibling checks admitted a hold or live verification", sl, calls)
	}
	identicalReplay(h, id)
	h.eng = h.reload()
	h.ok(h.eng.ChecksCompletedWith(ctx(), "github", "", sibling.ID, sibling.PR.HeadSHA, true, false))
	readyHold(h, id)
	if sl := projected(h, id); sl.AutoMergeHold == nil || sl.AutoMergeHoldGen != 3 || sl.MergeAsk != nil || calls != 2 {
		t.Fatal("green sibling rerun did not restore hold eligibility", sl, calls)
	}
	identicalReplay(h, id)
}

func TestAutoMergeChangeRequestCancelsSiblingHolds(t *testing.T) {
	h, id := approvedHoldSiblings(t, "siblings", approvalVerifierFunc(verifiedApproval))
	for _, sibling := range []string{id, "I1.2"} {
		readyHold(h, sibling)
	}
	before := projected(h, "I1.2")
	_, err := h.eng.PRChangesRequested(ctx(), "github", "invalid-changes", "I1.2", "rev", []flow.ReviewComment{{Kind: "review"}})
	wantCode(t, err, flow.CodeInvalid)
	if !reflect.DeepEqual(before, projected(h, "I1.2")) || projected(h, id).AutoMergeHold == nil {
		t.Fatal("invalid feedback cancelled holds or withdrew approval")
	}
	comments := []flow.ReviewComment{{Kind: "review", ID: "changes", Author: "rev", Text: "Please handle the error", CreatedAt: h.clock.now}}
	result := h.ok(h.eng.PRChangesRequested(ctx(), "github", "change-request", "I1.2", "rev", comments))
	cancelled, withdrawn := 0, false
	for _, event := range result.Events {
		if event.Type == flow.EvAutoMergeHoldCancelled {
			cancelled++
		}
		withdrawn = withdrawn || event.Type == flow.EvApprovalWithdrawn
	}
	if cancelled != 2 || !withdrawn {
		t.Fatal("change request did not withdraw approval and cancel both holds", result)
	}
	for _, sibling := range []string{id, "I1.2"} {
		sl := projected(h, sibling)
		if sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.MergeAsk != nil || sl.AutoMergeHoldGen != 2 {
			t.Fatal("change request retained sibling readiness", sl)
		}
		identicalReplay(h, sibling)
	}
	sl := projected(h, "I1.2")
	if sl.Status != flow.SliceQueued || !sl.Rework || sl.Resume != flow.ResumeChangesRequested || sl.ChangesRequestedBy != "rev" || sl.PR.ApprovedSHA != "" || sl.PR.ApprovedBy != "" || sl.PR.ApprovedKind != "" || !reflect.DeepEqual(sl.ReviewComments, comments) {
		t.Fatal("change request did not queue rework with withdrawn approval and feedback", sl)
	}
	seq := h.eng.LastSeq()
	result = h.ok(h.eng.PRChangesRequested(ctx(), "github", "change-request", "I1.2", "rev", comments))
	if !result.Duplicate || h.eng.LastSeq() != seq {
		t.Fatal("repeated change request wrote events", result)
	}
	readyHold(h, id)
	if sl := projected(h, id); sl.AutoMergeHold != nil || sl.MergeAsk != nil {
		t.Fatal("sibling rework allowed readiness to restart", sl)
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
	before := h.eng.LastSeq()
	_, err = h.eng.VetoAutoMerge(ctx(), "pat", "veto-1", id, "Different reason")
	wantCode(t, err, flow.CodeConflict)
	if h.eng.LastSeq() != before || h.slice(id).AutoMergeVeto.Reason != "Please revise" {
		t.Fatal("changed retry mutated veto")
	}
	h.eng = h.reload()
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

func TestAutoMergeVerifierCannotRaceSiblingOrReviewPolicy(t *testing.T) {
	for _, change := range []string{"sibling head", "sibling withdrawal", "sibling merge", "review policy"} {
		t.Run(change, func(t *testing.T) {
			h, id := approvedHoldSiblings(t, "human", approvalVerifierFunc(verifiedApproval))
			changed := false
			var seq int64
			h.cfg.ApprovalVerifier = approvalVerifierFunc(func(ctx context.Context, scope flow.ApprovalScope) (flow.ApprovalEvidence, error) {
				if !changed {
					changed = true
					sibling := h.slice("I1.2")
					switch change {
					case "sibling head":
						h.ok(h.eng.PROpened(ctx, "github", "", sibling.ID, sibling.PR.Repo, sibling.PR.Number, "new-head"))
					case "sibling withdrawal":
						h.ok(h.eng.PRChangesRequested(ctx, "github", "", sibling.ID, "rev"))
					case "sibling merge":
						h.ok(h.eng.PRMerged(ctx, "github", "", sibling.ID, "pat"))
					case "review policy":
						h.ok(h.eng.SetReviewSettings(ctx, "operator", "", "default", flow.PartialReviewSettings{RequiredAIReviewers: new([]string{"example"})}))
					}
					seq = h.eng.LastSeq()
				}
				return verifiedApproval(ctx, scope)
			})
			h.eng = h.reload()
			pr := h.slice(id).PR
			_, err := h.eng.MergeReadiness(ctx(), "github", "racing-readiness", id, pr.Repo, pr.Number, pr.HeadSHA, "", true, "")
			if err != nil && flow.CodeOf(err) != flow.CodeConflict {
				t.Fatal(err)
			}
			if !changed || h.eng.LastSeq() != seq || h.eng.Seen("racing-readiness") {
				t.Fatal("stale readiness wrote events or consumed its request ID")
			}
			for _, sliceID := range []string{id, "I1.2"} {
				if sl := projected(h, sliceID); sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.MergeAsk != nil {
					t.Fatal("stale sibling evidence raised a merge action", sl)
				}
				identicalReplay(h, sliceID)
			}
		})
	}
}

func TestAutoMergeExpiryCannotExpireReplacementHold(t *testing.T) {
	for _, change := range []string{"same head", "new head", "new PR"} {
		t.Run(change, func(t *testing.T) {
			h, id := autoHoldHarness(t)
			readyHold(h, id)
			old := *projected(h, id).AutoMergeHold
			h.clock.advance(5 * time.Minute)
			h.ok(h.eng.MergeReadiness(ctx(), "github", "", id, old.Repo, old.Number, old.HeadSHA, "", false, "readiness lost"))
			head, number := old.HeadSHA, old.Number
			if change == "new head" {
				head = "new-head"
			} else if change == "new PR" {
				number++
			}
			if change != "same head" {
				h.ok(h.eng.PROpened(ctx(), "github", "", id, old.Repo, number, head))
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, true))
				h.ok(h.eng.ReadyForReview(ctx(), "github", "", id))
				h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, head, "rev", "User", true))
			}
			readyHold(h, id)
			h.eng = h.reload()
			before := projected(h, id)
			if before.AutoMergeHold == nil || before.AutoMergeHold.Generation <= old.Generation {
				t.Fatal("fixture did not establish a replacement hold", before)
			}
			seq := h.eng.LastSeq()
			for range 2 {
				h.clock.advance(5 * time.Minute)
				result := h.ok(h.eng.ExpireAutoMergeHold(ctx(), "github", "stale-expiry", id, old.Repo, old.Number, old.HeadSHA, old.Generation))
				if len(result.Events) != 0 || h.eng.LastSeq() != seq || h.eng.Seen("stale-expiry") || !reflect.DeepEqual(before, projected(h, id)) {
					t.Fatal("old expiry changed the replacement hold")
				}
			}
			hold := before.AutoMergeHold
			result := h.ok(h.eng.ExpireAutoMergeHold(ctx(), "github", "stale-expiry", id, hold.Repo, hold.Number, hold.HeadSHA, hold.Generation))
			wantEventTypes(t, result, flow.EvAutoMergeHoldExpired, flow.EvFlagResolved, flow.EvFlagRaised)
			if sl := projected(h, id); sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.AutoMergeManualHead != head || sl.MergeAsk == nil {
				t.Fatal("current expiry did not require manual merge", sl)
			}
			identicalReplay(h, id)
		})
	}
}

func TestAutoMergeVetoCannotBeClearedWithForgedApproval(t *testing.T) {
	h, id := autoHoldHarness(t)
	readyHold(h, id)
	h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "", id, "wait"))
	pr := h.slice(id).PR
	h.ok(h.eng.ReworkFixed(ctx(), "github", "", id, pr.Repo, pr.Number, "new-head", "runner"))
	h.cfg.ApprovalVerifier = approvalVerifierFunc(func(context.Context, flow.ApprovalScope) (flow.ApprovalEvidence, error) {
		return flow.ApprovalEvidence{}, flow.ErrApprovalDenied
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

func TestAutoMergeHoldRestoresReviewCapacity(t *testing.T) {
	for _, end := range []string{"expiry", "policy cancel", "checks cancel"} {
		t.Run(end, func(t *testing.T) {
			h, id := autoHoldHarness(t)
			h.backlog(3)
			h.approvedItemAt("I2", 1, 1)
			h.approvedItemAt("I3", 1, 1)
			h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Review: new(1)}))
			if h.usage().Review != 1 {
				t.Fatal(h.usage())
			}
			readyHold(h, id)
			if h.usage().Review != 0 {
				t.Fatal(h.usage())
			}
			if next := h.claim("runner"); next.SliceID != "I2.1" {
				t.Fatal(next)
			}
			identicalReplay(h, id)
			h.eng = h.reload()
			hold := h.slice(id).AutoMergeHold
			switch end {
			case "expiry":
				h.clock.advance(10 * time.Minute)
				h.ok(h.eng.ExpireAutoMergeHold(ctx(), "github", "", id, hold.Repo, hold.Number, hold.HeadSHA, hold.Generation))
			case "policy cancel":
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{})}))
				readyHold(h, id)
			case "checks cancel":
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, hold.HeadSHA, false))
			}
			if sl := projected(h, id); !sl.HoldsReview || sl.HoldsExecute || sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || h.usage().Review != 2 {
				t.Fatal(sl, h.usage())
			}
			if end != "checks cancel" && projected(h, id).MergeAsk == nil {
				t.Fatal("missing manual merge ask")
			}
			var usage flow.StageUsage
			h.eng.View(func(s *flow.State) { usage = s.StageUsage("default") })
			if usage.Review != 2 {
				t.Fatal(usage)
			}
			_, err := h.eng.Claim(ctx(), "runner", "", "runner", "", "I3.1")
			wantCode(t, err, flow.CodeNoCapacity)
			identicalReplay(h, id)
			h.ok(h.eng.ExpireAutoMergeHold(ctx(), "github", "", id, hold.Repo, hold.Number, hold.HeadSHA, hold.Generation))
			h.ok(h.eng.MergeReadiness(ctx(), "github", "", id, hold.Repo, hold.Number, hold.HeadSHA, "", false, "unready"))
			if h.usage().Review != 2 {
				t.Fatal("repeated hold termination changed usage", h.usage())
			}
			if end == "checks cancel" {
				h.ok(h.eng.PROpened(ctx(), "github", "", id, hold.Repo, hold.Number, "new-head"))
				if h.usage().Review != 2 {
					t.Fatal("withdrawal lost reservation", h.usage())
				}
			} else {
				h.ok(h.eng.PRMerged(ctx(), "github", "", id, "pat"))
				if h.usage().Review != 1 {
					t.Fatal("merge leaked reservation", h.usage())
				}
			}
			identicalReplay(h, id)
		})
	}
}

func TestAutoMergeHoldRestoresEachPreHoldReviewReservation(t *testing.T) {
	for _, end := range []string{"expiry", "cancel"} {
		t.Run(end, func(t *testing.T) {
			h, first := approvedHoldSiblings(t, "human", approvalVerifierFunc(verifiedApproval))
			for _, id := range []string{first, "I1.2"} {
				readyHold(h, id)
			}
			identicalReplay(h, first)
			h.eng = h.reload()
			for _, id := range []string{first, "I1.2"} {
				hold := h.slice(id).AutoMergeHold
				if end == "expiry" {
					h.clock.now = hold.ExpiresAt
					h.ok(h.eng.ExpireAutoMergeHold(ctx(), "github", "", id, hold.Repo, hold.Number, hold.HeadSHA, hold.Generation))
				} else {
					h.ok(h.eng.MergeReadiness(ctx(), "github", "", id, hold.Repo, hold.Number, hold.HeadSHA, "", false, "unready"))
				}
				if got := h.slice(id).HoldsReview; got != (id == "I1.2") {
					t.Fatal("did not restore pre-hold Review", id, got)
				}
			}
			if h.usage().Review != 1 {
				t.Fatal(h.usage())
			}
			identicalReplay(h, first)
		})
	}
}

func TestAutoMergeHoldRejectsDropPlan(t *testing.T) {
	h, id := autoHoldHarness(t)
	readyHold(h, id)
	before := projected(h, id)
	_, err := h.eng.DropPlan(ctx(), "pat", "", "I1")
	wantCode(t, err, flow.CodeConflict)
	if !reflect.DeepEqual(before, projected(h, id)) {
		t.Fatal("rejected drop changed hold")
	}
	identicalReplay(h, id)
}

func TestRestoreHumanApprovalRequiresFreshEvidence(t *testing.T) {
	for _, mode := range []string{"valid", "read only", "read only listed", "permission error", "missing review", "no verifier", "head race", "policy race", "rework race"} {
		t.Run(mode, func(t *testing.T) {
			h, id := autoHoldHarness(t)
			head := h.slice(id).PR.HeadSHA
			if mode == "read only listed" {
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{Approvers: new([]string{"rev"})}))
			}
			h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, false))
			h.ok(h.eng.PRRework(ctx(), "github", "", id, head, flow.ResumeChecksFailedAfterApproval, "red", flow.ReworkOutcome{}))
			calls := 0
			h.cfg.ApprovalVerifier = approvalVerifierFunc(func(ctx context.Context, scope flow.ApprovalScope) (flow.ApprovalEvidence, error) {
				calls++
				switch mode {
				case "permission error":
					return flow.ApprovalEvidence{}, errors.New(mode)
				case "missing review":
					return flow.ApprovalEvidence{}, flow.ErrApprovalDenied
				case "head race":
					h.ok(h.eng.PROpened(ctx, "github", "", id, scope.Slice.PR.Repo, scope.Slice.PR.Number, "new-head"))
				case "policy race":
					h.ok(h.eng.SetMergeSettings(ctx, "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{})}))
				case "rework race":
					claim := h.claim("runner")
					h.ok(h.eng.ReleaseRun(ctx, "runner", "", claim.RunID))
				}
				got, err := verifiedApproval(ctx, scope)
				if mode == "read only" || mode == "read only listed" {
					got.CanWrite = false
					got.Kind, _ = scope.Merge.ApprovalKind(scope.Item, scope.Review, scope.Slice.Approvers, scope.By, "User", false)
				}
				return got, err
			})
			if mode == "no verifier" {
				h.cfg.ApprovalVerifier = nil
			}
			h.eng = h.reload()
			pr := h.slice(id).PR
			before, seq := projected(h, id), h.eng.LastSeq()
			_, err := h.eng.ReworkFixed(ctx(), "github", "restore", id, pr.Repo, pr.Number, head, "")
			if mode == "head race" || mode == "policy race" || mode == "rework race" {
				wantCode(t, err, flow.CodeConflict)
			} else if mode == "permission error" || mode == "no verifier" {
				if err == nil || h.eng.LastSeq() != seq || h.eng.Seen("restore") || !reflect.DeepEqual(before, projected(h, id)) {
					t.Fatal("unavailable evidence must retry without changing state", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			got := h.slice(id)
			if mode == "valid" {
				if got.Status != flow.SliceApproved || got.PR.ApprovedKind != "human" || calls != 1 {
					t.Fatal(got, calls)
				}
			} else if got.Status == flow.SliceApproved || got.PR.ApprovedKind == "human" || got.AutoMergeHold != nil {
				t.Fatal("stale human approval restored", got)
			} else if mode == "read only" || mode == "read only listed" || mode == "missing review" {
				if got.Status != flow.SliceInReview || !got.PR.ChecksGreen {
					t.Fatal("green rerun did not return to review", got)
				}
			}
			identicalReplay(h, id)
			if mode == "permission error" || mode == "no verifier" {
				h.cfg.ApprovalVerifier = approvalVerifierFunc(verifiedApproval)
				h.eng = h.reload()
				h.ok(h.eng.ReworkFixed(ctx(), "github", "restore", id, pr.Repo, pr.Number, head, ""))
				if got := h.slice(id); got.Status != flow.SliceApproved || got.PR.ApprovedKind != "human" {
					t.Fatal("same-ID retry did not restore freshly verified human approval", got)
				}
				identicalReplay(h, id)
			}
		})
	}
}

func TestAutoMergeAmendAppendRequiresUnapprovedSibling(t *testing.T) {
	h := amendHarness(t, false, false)
	h.cfg.ApprovalVerifier = approvalVerifierFunc(verifiedApproval)
	h.eng = h.reload()
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{2})}))
	claim := h.claim("runner")
	if claim.SliceID != "I1.1" {
		t.Fatal(claim)
	}
	h.toReview(claim.SliceID)
	h.ok(h.eng.PRApprovedWith(ctx(), "github", "", claim.SliceID, h.slice(claim.SliceID).PR.HeadSHA, "rev", "User", true))
	decideAmend(h, "", 2, "JSON")
	if h.item("I1").Amend != nil {
		t.Fatal("claimed affected slice must not be amended")
	}
	readyHold(h, claim.SliceID)
	if projected(h, claim.SliceID).AutoMergeHold != nil {
		t.Fatal("unapproved sibling allowed hold")
	}
	identicalReplay(h, claim.SliceID)

	h = amendHarness(t, false, false)
	h.cfg.ApprovalVerifier = approvalVerifierFunc(verifiedApproval)
	h.eng = h.reload()
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{2})}))
	result := h.ok(h.eng.Claim(ctx(), "runner", "", "runner", "", "I1.2"))
	claim, found := flow.ClaimFrom(result)
	if !found {
		t.Fatal(result)
	}
	h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "metronome/I1.2"))
	h.ok(h.eng.PROpened(ctx(), "github", "", "I1.2", "acme/docs", 11, "guide-head"))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", "I1.2", "guide-head", true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "", "I1.2"))
	h.ok(h.eng.PRApprovedWith(ctx(), "github", "", "I1.2", "guide-head", "rev", "User", true))
	decideAmend(h, "", 2, "JSON")
	readyHold(h, "I1.2")
	if projected(h, "I1.2").AutoMergeHold != nil || projected(h, "I1.2").MergeAsk != nil {
		t.Fatal("pending amend allowed hold")
	}
	identicalReplay(h, "I1.2")
	plan, result := claimAmend(h, "planner", "", "I1")
	h.ok(h.eng.ProposePlanForRun(amendToken(h, result), "planner", "", plan.RunID, "I1", amendPatch()))
	revision := h.item("I1").Amend.Revision
	h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "", "I1", nil, &revision))
	if len(h.item("I1").Slices) != 3 || h.slice("I1.3").Status != flow.SliceQueued {
		t.Fatal("append did not create unapproved sibling", h.item("I1"))
	}
	for _, id := range h.item("I1").Slices {
		if h.slice(id).AutoMergeHold != nil {
			t.Fatal("hold started while siblings unapproved", id)
		}
	}
	identicalReplay(h, "I1.1")
}

func TestAutoMergeHoldRestoresReservationWithReleaseSlot(t *testing.T) {
	for _, tier := range []string{"release", "release3"} {
		for _, end := range []string{"expiry", "cancel", "merge during hold"} {
			t.Run(tier+"/"+end, func(t *testing.T) {
				h, first := approvedHoldSiblings(t, tier, approvalVerifierFunc(verifiedApproval))
				assertSlots := func(release int) {
					t.Helper()
					if h.usage().Review != 0 || h.usage().Release != release {
						t.Fatal(h.usage())
					}
					for _, id := range []string{first, "I1.2"} {
						if sl := h.slice(id); sl.HoldsReview || sl.HoldsExecute {
							t.Fatal("releasing slice reclaimed capacity", sl)
						}
					}
				}
				assertSlots(1)
				for _, id := range []string{first, "I1.2"} {
					readyHold(h, id)
				}
				identicalReplay(h, first)
				h.eng = h.reload()
				switch end {
				case "expiry":
					for _, id := range []string{first, "I1.2"} {
						hold := h.slice(id).AutoMergeHold
						h.clock.now = hold.ExpiresAt
						h.ok(h.eng.ExpireAutoMergeHold(ctx(), "github", "", id, hold.Repo, hold.Number, hold.HeadSHA, hold.Generation))
					}
				case "cancel":
					h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{})}))
				}
				assertSlots(1)
				identicalReplay(h, first)
				for _, id := range []string{first, "I1.2"} {
					h.ok(h.eng.PRMerged(ctx(), "github", "", id, "pat"))
					assertSlots(1)
					identicalReplay(h, id)
				}
				h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
				assertSlots(0)
				if h.item("I1").Status != flow.ItemDone {
					t.Fatal(h.item("I1"))
				}
				identicalReplay(h, first)
			})
		}
	}
}

func TestAutoMergeHoldRestoresOnlyCurrentReviewHolderAfterReapproval(t *testing.T) {
	for _, end := range []string{"expiry", "cancel"} {
		t.Run(end, func(t *testing.T) {
			h, first := approvedHoldSiblings(t, "human", approvalVerifierFunc(verifiedApproval))
			if h.slice(first).HoldsReview || !h.slice("I1.2").HoldsReview {
				t.Fatal("unexpected initial Review holder")
			}
			for _, id := range []string{first, "I1.2"} {
				readyHold(h, id)
			}
			pr := h.slice(first).PR
			h.ok(h.eng.PROpened(ctx(), "github", "", first, pr.Repo, pr.Number, "reapproved-head"))
			h.ok(h.eng.ChecksCompleted(ctx(), "github", "", first, "reapproved-head", true))
			h.ok(h.eng.ReadyForReview(ctx(), "github", "", first))
			h.ok(h.eng.PRApprovedWith(ctx(), "github", "", first, "reapproved-head", "rev", "User", true))
			if !h.slice(first).HoldsReview || h.slice("I1.2").HoldsReview || h.usage().Review != 1 {
				t.Fatal("reapproval did not transfer Review reservation", h.usage())
			}
			identicalReplay(h, first)
			for _, id := range []string{first, "I1.2"} {
				readyHold(h, id)
			}
			identicalReplay(h, first)
			h.eng = h.reload()
			if end == "expiry" {
				for _, id := range []string{first, "I1.2"} {
					hold := h.slice(id).AutoMergeHold
					h.clock.now = hold.ExpiresAt
					h.ok(h.eng.ExpireAutoMergeHold(ctx(), "github", "", id, hold.Repo, hold.Number, hold.HeadSHA, hold.Generation))
				}
			} else {
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{})}))
			}
			for _, id := range []string{first, "I1.2"} {
				sl := projected(h, id)
				if sl.HoldsReview != (id == first) || sl.HoldsExecute || sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil {
					t.Fatal("restored stale Review reservation", sl)
				}
				identicalReplay(h, id)
			}
			if h.usage().Review != 1 {
				t.Fatal(h.usage())
			}
			for _, id := range []string{first, "I1.2"} {
				h.ok(h.eng.PRMerged(ctx(), "github", "", id, "pat"))
			}
			if h.usage().Review != 0 {
				t.Fatal("merge leaked Review", h.usage())
			}
			identicalReplay(h, first)
		})
	}
}

func TestDropSliceCancelsAutoMergeHoldsAndRechecksSurvivors(t *testing.T) {
	for _, mode := range []string{"last slice", "sibling", "foreign sibling"} {
		t.Run(mode, func(t *testing.T) {
			var h *harness
			var id string
			if mode == "last slice" {
				h, id = autoHoldHarness(t)
			} else {
				setup := "human"
				if mode == "foreign sibling" {
					setup = "multiple repos"
				}
				h, id = approvedHoldSiblings(t, setup, approvalVerifierFunc(verifiedApproval))
			}
			readyHold(h, id)
			if mode == "sibling" {
				readyHold(h, "I1.2")
			}
			if mode != "foreign sibling" && projected(h, id).AutoMergeHold == nil {
				t.Fatal("missing initial hold")
			}
			drop := id
			if mode != "last slice" {
				drop = "I1.2"
			}
			h.ok(h.eng.DropSlice(ctx(), "pat", "drop", drop, "Refile remaining work"))
			for _, sid := range h.item("I1").Slices {
				sl := projected(h, sid)
				if sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil {
					t.Fatal("drop retained a hold", sl)
				}
			}
			identicalReplay(h, id)
			h.eng = h.reload()
			readyHold(h, id)
			if mode == "last slice" {
				sl := projected(h, id)
				if sl.Status != flow.SliceDropped || sl.AutoMergeHold != nil || sl.HoldsReview || h.item("I1").Status != flow.ItemDropped {
					t.Fatal(sl)
				}
				return
			}
			sl := projected(h, id)
			if sl.AutoMergeHold == nil || len(sl.AutoMergeHold.Approvals) != 1 || sl.AutoMergeHold.Approvals[0].SliceID != id {
				t.Fatal("survivor did not re-enter hold independently", sl)
			}
			identicalReplay(h, id)
		})
	}
}

func TestAutoMergeVetoMergeClearsWithReplay(t *testing.T) {
	for _, mode := range []string{"queued", "stalled", "running", "new head"} {
		t.Run(mode, func(t *testing.T) {
			h, id := approvedHoldSiblings(t, "human", approvalVerifierFunc(verifiedApproval))
			readyHold(h, id)
			h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "", id, "Please revise"))
			pr := h.slice(id).PR
			if mode == "running" || mode == "stalled" {
				claim := h.claim("runner")
				if mode == "stalled" {
					h.ok(h.eng.ReleaseRun(ctx(), "runner", "", claim.RunID))
				}
			}
			before := h.eng.LastSeq()
			_, err := h.eng.PRMergedWith(ctx(), "github", "", id, "pat", flow.MergedPR{Repo: "acme/other", Number: pr.Number, HeadSHA: pr.HeadSHA}, flow.MergeDetails{})
			wantCode(t, err, flow.CodeConflict)
			if h.eng.LastSeq() != before || h.slice(id).AutoMergeVeto == nil {
				t.Fatal("refused merge cleared veto")
			}
			head := pr.HeadSHA
			if mode == "new head" {
				head = "merged-head"
			}
			result := h.ok(h.eng.PRMergedWith(ctx(), "github", "merged", id, "pat", flow.MergedPR{Repo: pr.Repo, Number: pr.Number, HeadSHA: head}, flow.MergeDetails{}))
			clears := 0
			for _, ev := range result.Events {
				if ev.Type == flow.EvAutoMergeVetoCleared {
					clears++
				}
			}
			if sl := projected(h, id); clears != 1 || sl.Status != flow.SliceMerged || sl.AutoMergeVeto != nil || sl.AutoMergeManualHead != "" || h.item("I1").Status != flow.ItemExecuting {
				t.Fatal("merge retained veto or ended sibling work", sl, clears)
			}
			identicalReplay(h, id)
			h.eng = h.reload()
			before = h.eng.LastSeq()
			h.ok(h.eng.PRMerged(ctx(), "github", "", id, "pat"))
			if h.eng.LastSeq() != before {
				t.Fatal("repeat merge wrote events")
			}
			merged := projected(h, id)
			for _, key := range []string{"clear-merged-1", "clear-merged-2"} {
				_, err := h.eng.ClearAutoMergeVeto(ctx(), "pat", key, id)
				wantCode(t, err, flow.CodeConflict)
				if h.eng.LastSeq() != before || h.eng.Seen(key) || !reflect.DeepEqual(merged, projected(h, id)) {
					t.Fatal("refused clear changed the merged slice or consumed its request ID")
				}
			}
			readyHold(h, "I1.2")
			if projected(h, "I1.2").AutoMergeHold == nil {
				t.Fatal("merged veto blocks sibling")
			}
			identicalReplay(h, id)
		})
	}
}

func TestAutoMergeApprovalLookupRetries(t *testing.T) {
	for _, command := range []string{"readiness", "veto approval"} {
		for _, mode := range []string{"outage", "no verifier", "denied"} {
			t.Run(command+"/"+mode, func(t *testing.T) {
				h, id := autoHoldHarness(t)
				if command == "veto approval" {
					h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "", id, "Revise"))
					pr := h.slice(id).PR
					h.ok(h.eng.ReworkFixed(ctx(), "github", "", id, pr.Repo, pr.Number, "new-head", "runner"))
				}
				h.cfg.ApprovalVerifier = approvalVerifierFunc(func(context.Context, flow.ApprovalScope) (flow.ApprovalEvidence, error) {
					if mode == "denied" {
						return flow.ApprovalEvidence{}, flow.ErrApprovalDenied
					}
					return flow.ApprovalEvidence{}, errors.New("GitHub unavailable")
				})
				if mode == "no verifier" {
					h.cfg.ApprovalVerifier = nil
				}
				h.eng = h.reload()
				call := func() (flow.Result, error) {
					pr := h.slice(id).PR
					if command == "veto approval" {
						return h.eng.PRApprovedWith(ctx(), "github", "retry", id, pr.HeadSHA, "rev", "User", true)
					}
					return h.eng.MergeReadiness(ctx(), "github", "retry", id, pr.Repo, pr.Number, pr.HeadSHA, "", true, "")
				}
				before := h.eng.LastSeq()
				_, err := call()
				if mode == "denied" && command == "readiness" {
					if err != nil || projected(h, id).MergeAsk == nil || projected(h, id).AutoMergeHold != nil {
						t.Fatal("denial should require manual merge without a hold", err)
					}
					identicalReplay(h, id)
					return
				}
				if err == nil || h.eng.LastSeq() != before || h.eng.Seen("retry") {
					t.Fatal("lookup failure consumed request", err)
				}
				if command == "veto approval" && mode == "denied" {
					wantCode(t, err, flow.CodeConflict)
					if h.slice(id).AutoMergeVeto == nil {
						t.Fatal("denial cleared veto")
					}
				}
				identicalReplay(h, id)
				h.cfg.ApprovalVerifier = approvalVerifierFunc(verifiedApproval)
				h.eng = h.reload()
				h.ok(call())
				if command == "readiness" && projected(h, id).AutoMergeHold == nil {
					t.Fatal("same-ID retry did not start hold")
				}
				if command == "veto approval" && h.slice(id).AutoMergeVeto != nil {
					t.Fatal("same-ID retry did not clear veto")
				}
				identicalReplay(h, id)
			})
		}
	}
}

func TestAutoMergeActiveHoldApprovalLookupRetries(t *testing.T) {
	for _, mode := range []string{"outage", "no verifier", "denied"} {
		t.Run(mode, func(t *testing.T) {
			denied := mode == "denied"
			h, id := autoHoldHarness(t)
			readyHold(h, id)
			before := projected(h, id)
			h.cfg.ApprovalVerifier = approvalVerifierFunc(func(context.Context, flow.ApprovalScope) (flow.ApprovalEvidence, error) {
				if denied {
					return flow.ApprovalEvidence{}, fmt.Errorf("review withdrawn: %w", flow.ErrApprovalDenied)
				}
				return flow.ApprovalEvidence{}, errors.New("GitHub unavailable")
			})
			if mode == "no verifier" {
				h.cfg.ApprovalVerifier = nil
			}
			h.eng = h.reload()
			call := func() (flow.Result, error) {
				pr := h.slice(id).PR
				return h.eng.MergeReadiness(ctx(), "github", "retry-active-hold", id, pr.Repo, pr.Number, pr.HeadSHA, "", true, "")
			}
			seq := h.eng.LastSeq()
			_, err := call()
			if denied {
				if got := projected(h, id); err != nil || got.AutoMergeHold != nil || got.AutoMergeHoldAsk != nil || got.MergeAsk == nil || got.AutoMergeHoldGen != before.AutoMergeHoldGen+1 {
					t.Fatal("denied approval did not cancel hold into manual merge", got, err)
				}
			} else {
				if err == nil || h.eng.LastSeq() != seq || h.eng.Seen("retry-active-hold") || !reflect.DeepEqual(before, projected(h, id)) {
					t.Fatal("unavailable evidence changed the active hold", err)
				}
				h.cfg.ApprovalVerifier = approvalVerifierFunc(verifiedApproval)
				h.eng = h.reload()
				result := h.ok(call())
				if len(result.Events) != 0 || !reflect.DeepEqual(before, projected(h, id)) {
					t.Fatal("recovered lookup restarted the hold or extended its deadline")
				}
			}
			identicalReplay(h, id)
		})
	}
}

func TestClearAutoMergeVetoRefusesArchivedWorkstream(t *testing.T) {
	for _, clearFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(clearFirst), func(t *testing.T) {
			h := newHarness(t, nil)
			h.workstream("old", flow.PartialLimits{})
			h.backlogIn("old", "example")
			h.approvedItemAt("I1", 1, 1)
			claim := h.claimIn("old")
			id := claim.SliceID
			h.toReview(id)
			h.ok(h.eng.PRApproved(ctx(), "github", "", id, h.slice(id).PR.HeadSHA, "rev"))
			h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "", id, "Revise"))
			if clearFirst {
				h.ok(h.eng.ClearAutoMergeVeto(ctx(), "pat", "", id))
			}
			h.ok(h.eng.DropSlice(ctx(), "pat", "", id, "Closed"))
			h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "", "old"))
			before := h.eng.LastSeq()
			_, err := h.eng.ClearAutoMergeVeto(ctx(), "pat", "", id)
			wantCode(t, err, flow.CodeConflict)
			if h.eng.LastSeq() != before {
				t.Fatal("archived clear wrote events")
			}
			identicalReplay(h, id)
		})
	}
}
