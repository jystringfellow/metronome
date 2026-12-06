package flow_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/validation"
)

func TestAutoMergePolicyValidation(t *testing.T) {
	tiers, logins, delay := []int{3, 0, 1, 1}, []string{" Team[bot] ", "TEAM", "pat"}, "600s"
	got, err := (flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &logins, AutoMergeDelay: &delay}).Merge(flow.DefaultMergeSettings())
	if err != nil || !slices.Equal(got.AutoTiers, []int{0, 1, 3}) || !slices.Equal(got.Approvers, []string{"pat", "team"}) || got.AutoMergeDelay != "10m0s" {
		t.Fatal(got, err)
	}
	for _, raw := range []string{"", "bad", "0s", "-1s", "500ms", "1500ms", "168h1s"} {
		_, err := (flow.PartialMergeSettings{AutoMergeDelay: &raw}).Merge(flow.DefaultMergeSettings())
		wantCode(t, err, flow.CodeInvalid)
	}
	for _, raw := range []string{"1s", "168h", "1.5m"} {
		if _, err := (flow.PartialMergeSettings{AutoMergeDelay: &raw}).Merge(flow.DefaultMergeSettings()); err != nil {
			t.Fatal(raw, err)
		}
	}
	for _, tier := range []int{-1, 4, 99} {
		values := []int{tier}
		_, err := (flow.PartialMergeSettings{AutoTiers: &values}).Merge(flow.DefaultMergeSettings())
		wantCode(t, err, flow.CodeInvalid)
	}
	for _, login := range []string{"", "bad/login", "@team", "a b"} {
		values := []string{login}
		_, err := (flow.PartialMergeSettings{Approvers: &values}).Merge(flow.DefaultMergeSettings())
		wantCode(t, err, flow.CodeInvalid)
	}
	invalidTiers, invalidLogins, invalidDelay := []int{-1, 4}, []string{"@bad"}, "0s"
	defaults := flow.WorkstreamDefaults{Merge: flow.PartialMergeSettings{AutoTiers: &invalidTiers, Approvers: &invalidLogins, AutoMergeDelay: &invalidDelay}}
	issues := &validation.Issues{All: true}
	defaults.CanonicalWith(issues)
	var paths []string
	for _, issue := range issues.List {
		paths = append(paths, issue.Path)
	}
	if !slices.Equal(paths, []string{"merge.auto_tiers.0", "merge.auto_tiers.1", "merge.approvers.0", "merge.auto_merge_delay"}) {
		t.Fatal(paths)
	}
}

func TestAutoMergePolicyInheritanceAndPermissions(t *testing.T) {
	tiers, logins := []int{1}, []string{"team"}
	h := newHarness(t, func(c *flow.Config) {
		c.WorkstreamDefaults.Merge = flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &logins}
	})
	h.ok(h.eng.CreateWorkstream(ctx(), "pat", "", "example", flow.PartialLimits{}))
	h.ok(h.eng.AddMember(ctx(), "pat", "", "example", "member"))
	emptyTiers, emptyLogins := []int{}, []string{}
	for _, partial := range []flow.PartialMergeSettings{{AutoTiers: &emptyTiers}, {Approvers: &emptyLogins}, {AutoMergeDelay: new("1s")}} {
		for _, actor := range []string{"other", "member"} {
			_, err := h.eng.SetMergeSettings(ctx(), actor, "", "example", partial)
			wantCode(t, err, flow.CodeForbidden)
		}
		_, err := h.eng.SetMergeSettings(flow.WithRunGrant(ctx(), flow.RunGrant{RunID: "R1"}), "pat", "", "example", partial)
		wantCode(t, err, flow.CodeForbidden)
	}
	before := workstreamView(h.eng, "example")
	partial := flow.PartialMergeSettings{AutoTiers: &emptyTiers, Approvers: &emptyLogins}
	wantEventTypes(t, h.ok(h.eng.SetMergeSettings(ctx(), "pat", "", "example", partial)), flow.EvWorkstreamMergeSet)
	wantEventTypes(t, h.ok(h.eng.SetMergeSettings(ctx(), "pat", "", "example", partial)))
	h.eng = h.reload()
	view := workstreamView(h.eng, "example")
	if len(view.Merge.AutoTiers) != 0 || len(view.Merge.Approvers) != 0 || view.Sources["merge.auto_tiers"] != "workstream" || view.Sources["merge.auto_merge_delay"] != "built_in" {
		t.Fatal(view)
	}
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "example", []string{"merge.auto_tiers"}))
	view = workstreamView(h.eng, "example")
	if !slices.Equal(view.Merge.AutoTiers, []int{1}) || len(view.Merge.Approvers) != 0 {
		t.Fatal(view)
	}
	view.Merge.AutoTiers[0] = 3
	before.Merge.Approvers[0] = "changed"
	if fresh := workstreamView(h.eng, "default"); !slices.Equal(fresh.Merge.AutoTiers, []int{1}) || !slices.Equal(fresh.Merge.Approvers, []string{"team"}) {
		t.Fatal(fresh)
	}
	// Historical events do not pin fields introduced after they were written.
	appendHistoricalSettings(t, h, flow.EvWorkstreamMergeSet, map[string]any{"workstream": "default", "settings": map[string]any{"on_conflict": "ignore"}})
	if view := workstreamView(h.reload(), "default"); view.Sources["merge.auto_tiers"] != "defaults" || view.Sources["merge.auto_merge_delay"] != "built_in" {
		t.Fatal(view)
	}
}

func TestApprovalEvidenceEligibility(t *testing.T) {
	for _, test := range []struct {
		name, login, author, kind                       string
		write, confirmed, auto, overlap, named, refused bool
	}{
		{name: "verified human", login: "pat", author: "User", write: true, kind: "human"},
		{name: "read only", login: "pat", author: "User"},
		{name: "unknown", login: "pat", write: true},
		{name: "unlisted bot", login: "other[bot]", author: "Bot"},
		{name: "delegate", login: "team[bot]", author: "Bot", confirmed: true, auto: true, kind: "delegate"},
		{name: "overlapping delegate", login: "team[bot]", author: "Bot", confirmed: true, auto: true, overlap: true, kind: "delegate"},
		{name: "unconfirmed delegate", login: "team[bot]", author: "Bot", auto: true, refused: true},
		{name: "non auto delegate", login: "team[bot]", author: "Bot", confirmed: true, refused: true},
		{name: "listed human", login: "team", author: "User", write: true, kind: "human"},
		{name: "listed read only", login: "team", author: "User", refused: true},
		{name: "named filter", login: "team[bot]", author: "Bot", confirmed: true, auto: true, named: true, refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItemAt("I1", 1, 1)
			id := h.claim("laptop").SliceID
			h.toReview(id)
			h.eng.View(func(s *flow.State) { s.Slices[id].Approvers = nil })
			tiers, logins := []int{}, []string{"team"}
			if test.auto {
				tiers = []int{1}
			}
			h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &logins}))
			if test.overlap {
				h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{TrustedBots: &logins, RequiredAIReviewers: &logins}))
			}
			// Replay confirmation state independently of the Slack predicate.
			h.eng.View(func(s *flow.State) {
				s.Items["I1"].PlanConfirmedTier = test.confirmed
				if test.named {
					s.Slices[id].Approvers = []string{"pat"}
				}
			})
			head := h.slice(id).PR.HeadSHA
			result, err := h.eng.PRApprovedWith(ctx(), "github", "", id, head, test.login, test.author, test.write)
			if test.refused {
				wantCode(t, err, flow.CodeConflict)
				if len(result.Events) != 0 {
					t.Fatal(result)
				}
				return
			}
			h.ok(result, err)
			if got := h.slice(id).PR.ApprovedKind; got != test.kind {
				t.Fatalf("kind %q, want %q", got, test.kind)
			}
			h.reload().View(func(s *flow.State) {
				if s.Slices[id].PR.ApprovedKind != test.kind {
					t.Fatal(s.Slices[id].PR)
				}
			})
		})
	}
}

func TestPlanGateConfirmsAutoMergeTierAndSendBackResets(t *testing.T) {
	h := planGateHarness(t, flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}, new(1))
	tiers, logins := []int{1}, []string{"team"}
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &logins}))
	proposeWithToken(h, claimGatePlan(h))
	check := func() {
		h.eng.View(func(s *flow.State) {
			it := s.Items["I1"]
			kind, allowed := s.Workstreams["default"].MergeSettings().ApprovalKind(*it, s.Workstreams["default"].ReviewSettings(), nil, "team[bot]", "Bot", false)
			if !it.PlanConfirmedTier || it.PlanApprovedBy != "" || !allowed || kind != "delegate" {
				t.Fatal(it, kind, allowed)
			}
		})
	}
	check()
	h.eng = h.reload()
	check()
	h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "revise"))
	if h.item("I1").PlanConfirmedTier {
		t.Fatal("send-back retained confirmation")
	}
	h.reload().View(func(s *flow.State) {
		if s.Items["I1"].PlanConfirmedTier {
			t.Fatal("replay retained confirmation")
		}
	})
}

func TestHumanApprovalKindRestoredAfterChecksRecovery(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.ApprovalVerifier = approvalVerifierFunc(verifiedApproval) })
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	if !h.item("I1").PlanConfirmedTier {
		t.Fatal("human plan approval not confirmed")
	}
	id := h.claim("laptop").SliceID
	h.toReview(id)
	head := h.slice(id).PR.HeadSHA
	h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, head, "rev", "User", true))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, false))
	h.ok(h.eng.PRRework(ctx(), "github", "", id, head, flow.ResumeChecksFailedAfterApproval, "", flow.ReworkOutcome{}))
	event := h.slice(id).ReworkEvent
	if h.slice(id).PR.ApprovedKind != "" {
		t.Fatal("withdrawn kind retained")
	}
	h.eng = h.reload()
	h.ok(h.eng.ReworkFixedWith(ctx(), "github", "", id, h.slice(id).PR.Repo, h.slice(id).PR.Number, head, "", event))
	if got := h.slice(id).PR.ApprovedKind; got != "human" {
		t.Fatal(got)
	}
}

func TestVerifiedApprovalKindClearedOnNewHead(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	id := h.claim("laptop").SliceID
	h.toReview(id)
	pr := h.slice(id).PR
	h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, pr.HeadSHA, "rev", "User", true))
	h.ok(h.eng.PROpened(ctx(), "github", "", id, pr.Repo, pr.Number, "new-head"))
	h.reload().View(func(s *flow.State) {
		pr := s.Slices[id].PR
		if pr.ApprovedKind != "" || pr.ApprovedBy != "" || pr.ApprovedSHA != "" {
			t.Fatal(pr)
		}
	})
}

func TestNilAutoTiersCanonicalizeToEmpty(t *testing.T) {
	var tiers []int
	partial := flow.PartialMergeSettings{AutoTiers: &tiers}
	got, err := partial.Merge(flow.DefaultMergeSettings())
	if err != nil || got.AutoTiers == nil || !reflect.DeepEqual(got, flow.DefaultMergeSettings()) {
		t.Fatal(got, err)
	}
	data, err := json.Marshal(got.AutoTiers)
	if err != nil || string(data) != "[]" {
		t.Fatalf("auto_tiers JSON = %s, error = %v", data, err)
	}
	defaults, err := (flow.WorkstreamDefaults{Merge: partial}).Canonical()
	if err != nil || defaults.Merge.AutoTiers == nil || *defaults.Merge.AutoTiers == nil {
		t.Fatal(defaults, err)
	}
}

func TestMergeApproverLoginSyntax(t *testing.T) {
	for _, login := range []string{"bad-", " Bad-[bot] ", "bad--login", "-bad", strings.Repeat("a", 40)} {
		t.Run(login, func(t *testing.T) {
			logins, delay := []string{login}, "2s"
			partial := flow.PartialMergeSettings{Approvers: &logins, AutoMergeDelay: &delay}
			_, err := partial.Merge(flow.DefaultMergeSettings())
			wantCode(t, err, flow.CodeInvalid)
			issues := &validation.Issues{All: true}
			(flow.WorkstreamDefaults{Merge: partial}).CanonicalWith(issues)
			if len(issues.List) != 1 || issues.List[0].Path != "merge.approvers.0" {
				t.Fatal(issues.List)
			}
			h := newHarness(t, nil)
			before := h.eng.LastSeq()
			_, err = h.eng.SetMergeSettings(ctx(), "operator", "", "default", partial)
			wantCode(t, err, flow.CodeInvalid)
			if h.eng.LastSeq() != before {
				t.Fatal("invalid approver update wrote settings")
			}
		})
	}
	for _, login := range []string{"a", "7", "a-b", "a-b-c", strings.Repeat("a", 39), " Team-Bot[bot] "} {
		logins := []string{login}
		got, err := (flow.PartialMergeSettings{Approvers: &logins}).Merge(flow.DefaultMergeSettings())
		if err != nil || !slices.Equal(got.Approvers, []string{flow.NormalizeBotLogin(login)}) {
			t.Fatal(login, got, err)
		}
	}
}
