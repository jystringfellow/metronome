package flow_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func dependentsHarness(t *testing.T, on bool, tier int, autoTiers []int, after ...[]int) *harness {
	t.Helper()
	h := newHarness(t, func(c *flow.Config) { c.ApprovalVerifier = approvalVerifierFunc(verifiedApproval) })
	h.backlog(1)
	var specs []flow.SliceSpec
	for i, deps := range after {
		specs = append(specs, flow.SliceSpec{Title: fmt.Sprintf("slice %d", i+1), Repo: "acme/app", Approvers: []string{"rev"}, After: deps})
	}
	h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", specs, ""))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", &tier))
	settings := flow.PartialMergeSettings{AutoTiers: &autoTiers}
	if on {
		settings.LandBeforeDependents = new(true)
	}
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", settings))
	return h
}

func (h *harness) approveNext(want string, number int) {
	h.t.Helper()
	claim := h.claim("runner")
	if claim.SliceID != want {
		h.t.Fatalf("claimed %s, want %s", claim.SliceID, want)
	}
	head := "head-" + want
	h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "metronome/"+want))
	h.ok(h.eng.PROpened(ctx(), "github", "", want, "acme/app", number, head))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", want, head, true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "", want))
	h.ok(h.eng.PRApprovedWith(ctx(), "github", "", want, head, "rev", "User", true))
}

func (h *harness) mergeAsked(id string) bool {
	h.t.Helper()
	readyHold(h, id)
	ask := projected(h, id).MergeAsk
	return ask != nil && !ask.Closed
}

func (h *harness) wantUnclaimable() {
	h.t.Helper()
	if r, err := h.eng.Claim(ctx(), "runner", "", "runner", "", ""); err == nil {
		if c, ok := flow.ClaimFrom(r); ok {
			h.t.Fatalf("claimed %s while it waits on an unmerged sibling", c.SliceID)
		}
	}
}

func TestDependentSiblingBlocksMergeAskByDefault(t *testing.T) {
	h := dependentsHarness(t, false, 1, []int{}, nil, []int{1})
	h.approveNext("I1.1", 11)
	h.wantUnclaimable()
	if h.mergeAsked("I1.1") {
		t.Fatal("merge ask raised with the setting off")
	}
	if got := projected(h, "I1.1"); got.AutoMergeHold != nil {
		t.Fatal("auto-merge hold started with the setting off", got)
	}
	identicalReplay(h, "I1.1")
	if h.mergeAsked("I1.1") {
		t.Fatal("merge ask raised after replay")
	}
}

func TestLandBeforeDependentsRaisesAsksInOrder(t *testing.T) {
	h := dependentsHarness(t, true, 1, []int{}, nil, []int{1})
	h.approveNext("I1.1", 11)
	if !h.mergeAsked("I1.1") {
		t.Fatal("no merge ask for the first slice")
	}
	h.wantUnclaimable()
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	h.approveNext("I1.2", 12)
	if !h.mergeAsked("I1.2") {
		t.Fatal("no merge ask for the dependent slice")
	}
	identicalReplay(h, "I1.2")
}

func TestLandBeforeDependentsFollowsAChain(t *testing.T) {
	h := dependentsHarness(t, true, 1, []int{}, nil, []int{1}, []int{2})
	for i, id := range []string{"I1.1", "I1.2", "I1.3"} {
		h.approveNext(id, 11+i)
		if !h.mergeAsked(id) {
			t.Fatalf("no merge ask for %s", id)
		}
		h.wantUnclaimable()
		h.ok(h.eng.PRMerged(ctx(), "github", "", id, "pat"))
	}
	h.wantDone("I1")
}

func TestLandBeforeDependentsStillWaitsForIndependentSiblings(t *testing.T) {
	h := dependentsHarness(t, true, 1, []int{}, nil, nil, []int{1})
	h.approveNext("I1.1", 11)
	if h.mergeAsked("I1.1") {
		t.Fatal("independent unapproved sibling did not block the merge ask")
	}
	h.approveNext("I1.2", 12)
	if !h.mergeAsked("I1.1") {
		t.Fatal("approved independent sibling still blocks")
	}
	if h.mergeAsked("I1.2") {
		t.Fatal("a sibling that does not wait on I1.2 stopped blocking it")
	}
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	h.approveNext("I1.3", 13)
	if !h.mergeAsked("I1.2") {
		t.Fatal("no merge ask once every remaining sibling is approved")
	}
}

func TestLandBeforeDependentsKeepsReleaseGatedItemsWaiting(t *testing.T) {
	h := dependentsHarness(t, true, 2, []int{}, nil, []int{1})
	h.approveNext("I1.1", 11)
	if h.mergeAsked("I1.1") {
		t.Fatal("release-gated item raised a merge ask before every slice was approved")
	}
}

func TestLandBeforeDependentsStartsAutoMergeHold(t *testing.T) {
	h := dependentsHarness(t, true, 1, []int{1}, nil, []int{1})
	h.approveNext("I1.1", 11)
	got := projected(h, "I1.1")
	if got.AutoMergeHold != nil {
		t.Fatal("hold started before readiness", got)
	}
	wantEventTypes(t, readyHold(h, "I1.1"), flow.EvAutoMergeHoldStarted, flow.EvFlagRaised)
	got = projected(h, "I1.1")
	if got.AutoMergeHold == nil || got.MergeAsk != nil || len(got.AutoMergeHold.Approvals) != 1 || !got.AutoMergeHold.Policy.LandBeforeDependents {
		t.Fatal(got)
	}
	identicalReplay(h, "I1.1")
}

func TestLandBeforeDependentsKeepsSingleRepositoryRule(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.ApprovalVerifier = approvalVerifierFunc(verifiedApproval) })
	h.backlog(1)
	tier := 1
	h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{
		{Title: "first", Repo: "acme/app", Approvers: []string{"rev"}},
		{Title: "second", Repo: "acme/other", Approvers: []string{"rev"}},
		{Title: "third", Repo: "acme/other", Approvers: []string{"rev"}, After: []int{1}},
	}, ""))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", &tier))
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1}), LandBeforeDependents: new(true)}))
	for i, id := range []string{"I1.1", "I1.2"} {
		claim := h.claim("runner")
		repo := []string{"acme/app", "acme/other"}[i]
		head := "head-" + id
		h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "metronome/"+id))
		h.ok(h.eng.PROpened(ctx(), "github", "", id, repo, 11+i, head))
		h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, true))
		h.ok(h.eng.ReadyForReview(ctx(), "github", "", id))
		h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, head, "rev", "User", true))
	}
	readyHold(h, "I1.1")
	if got := projected(h, "I1.1"); got.AutoMergeHold != nil || got.MergeAsk == nil {
		t.Fatal("an unmerged foreign-repository sibling must still force a manual merge ask", got)
	}
}

func TestDependentHoldReasonIsAlwaysReported(t *testing.T) {
	for _, on := range []bool{false, true} {
		h := dependentsHarness(t, on, 1, []int{}, nil, []int{1})
		h.approveNext("I1.1", 11)
		h.mergeAsked("I1.1")
		if !on {
			continue
		}
		h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{LandBeforeDependents: new(false)}))
		if h.mergeAsked("I1.1") {
			t.Fatal("ask stayed open after the setting was turned off")
		}
		var answer string
		h.eng.View(func(s *flow.State) {
			for _, f := range s.Flags {
				if f.Subject.ID == "I1.1" && f.Ask == flow.AskMerge {
					answer = f.Answer
				}
			}
		})
		if !strings.Contains(answer, "waiting on a sibling that depends on this slice (I1.2)") {
			t.Fatalf("closed ask answer = %q", answer)
		}
	}
}

func TestLandBeforeDependentsSettingAndInherit(t *testing.T) {
	h := newHarness(t, nil)
	if flow.DefaultMergeSettings().LandBeforeDependents || workstreamView(h.eng, "default").Merge.LandBeforeDependents {
		t.Fatal("setting is on by default")
	}
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{LandBeforeDependents: new(true)}))
	if result := h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{LandBeforeDependents: new(true)})); len(result.Events) != 0 {
		t.Fatal("unchanged setting emitted events")
	}
	view := workstreamView(h.eng, "default")
	if !view.Merge.LandBeforeDependents || view.Sources["merge.land_before_dependents"] != flow.SettingSourceWorkstream {
		t.Fatal(view.Merge, view.Sources)
	}
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"merge.land_before_dependents"}))
	view = workstreamView(h.eng, "default")
	if view.Merge.LandBeforeDependents || view.Sources["merge.land_before_dependents"] != flow.SettingSourceBuiltIn {
		t.Fatal(view.Merge, view.Sources)
	}
	reloaded := h.reload()
	var on bool
	reloaded.View(func(s *flow.State) { on = s.Workstreams["default"].MergeSettings().LandBeforeDependents })
	if on {
		t.Fatal("replay restored a cleared setting")
	}
}
