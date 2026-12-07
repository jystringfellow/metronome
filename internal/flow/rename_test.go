package flow_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

func TestRenameRepoAuthorizationValidationAndReplay(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Operators = []string{"operator", "second"} })
	for _, actor := range []string{"pat", ""} {
		_, err := h.eng.RenameRepo(ctx(), actor, "", "old/app", "Acme/NewApp")
		wantCode(t, err, flow.CodeForbidden)
	}
	_, err := h.eng.RenameRepo(flow.WithRunGrant(ctx(), flow.RunGrant{}), "operator", "", "old/app", "Acme/NewApp")
	wantCode(t, err, flow.CodeForbidden)
	for _, bad := range []string{"", "owner", "a/b/c", " a/b", "a/b ", "a/.", "a/..", "a_b/c", "a/b#1"} {
		_, err = h.eng.RenameRepo(ctx(), "operator", "", bad, "Acme/NewApp")
		wantCode(t, err, flow.CodeInvalid)
		_, err = h.eng.RenameRepo(ctx(), "operator", "", "old/app", bad)
		wantCode(t, err, flow.CodeInvalid)
	}
	_, err = h.eng.RenameRepo(ctx(), "operator", "", "old/app", "OLD/APP")
	wantCode(t, err, flow.CodeInvalid)
	if h.eng.LastSeq() != 0 {
		t.Fatal("refusal wrote events")
	}
	original := h.ok(h.eng.RenameRepo(ctx(), "operator", "rename", "old/app", "Acme/NewApp"))
	if len(original.Events) != 1 || original.Events[0].Type != flow.EvRepoRenamed {
		t.Fatal(original)
	}
	var payload map[string]string
	if err := json.Unmarshal(original.Events[0].Data, &payload); err != nil || !reflect.DeepEqual(payload, map[string]string{"from": "old/app", "to": "Acme/NewApp"}) {
		t.Fatal(payload, err)
	}
	if !flow.KnownEventType(flow.EvRepoRenamed) {
		t.Fatal("event unknown")
	}
	if got, _ := h.eng.Transitions("default", 0, 100); len(got) != 0 {
		t.Fatal(got)
	}
	if !h.ok(h.eng.RenameRepo(ctx(), "operator", "rename", "old/app", "Acme/NewApp")).Duplicate {
		t.Fatal("retry not duplicate")
	}
	for _, args := range [][3]string{{"operator", "old/app", "acme/other"}, {"operator", "other/app", "Acme/NewApp"}, {"second", "old/app", "Acme/NewApp"}} {
		_, err = h.eng.RenameRepo(ctx(), args[0], "rename", args[1], args[2])
		wantCode(t, err, flow.CodeConflict)
	}
	_, err = h.eng.RenameRepo(ctx(), "operator", "", "old/app", "other/app")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.TickRequest(ctx(), "rename")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.SetWorkstreamRepos(ctx(), "operator", "rename", "default", nil)
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.TickRequest(ctx(), "tick"))
	_, err = h.eng.RenameRepo(ctx(), "operator", "tick", "other/app", "next/app")
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.SetWorkstreamRepos(ctx(), "operator", "repos", "default", []string{"taken/app"}))
	_, err = h.eng.RenameRepo(ctx(), "operator", "repos", "other/app", "next/app")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.RenameRepo(ctx(), "operator", "", "other/app", "TAKEN/APP")
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.RenameRepo(ctx(), "operator", "chain", "acme/newapp", "Final/App"))
	h.eng = h.reload()
	if !h.ok(h.eng.RenameRepo(ctx(), "operator", "rename", "old/app", "Acme/NewApp")).Duplicate {
		t.Fatal("retry after chain/restart failed")
	}
	h.eng.View(func(s *flow.State) {
		for _, repo := range []string{"old/app", "OLD/APP", "acme/newapp", "final/APP"} {
			if got := s.CanonicalRepo(repo); got != "Final/App" {
				t.Fatalf("%s -> %s", repo, got)
			}
		}
	})
}

func TestRenameCanonicalIntakeBacklogAndAdoption(t *testing.T) {
	for _, sync := range []bool{false, true} {
		t.Run(fmt.Sprint(sync), func(t *testing.T) {
			h := newHarness(t, nil)
			items := []flow.BacklogItem{{Ref: "old/app#1", Title: "Export", Owner: "pat", PRs: []string{"old/app#7"}, PRsComplete: true, Takeover: &flow.Takeover{Assignee: "pat", State: "Active"}}}
			h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", items))
			h.ok(h.eng.RenameRepo(ctx(), "operator", "", "old/app", "Acme/NewApp"))
			for _, repo := range []string{"old/app", "acme/newapp", "ACME/NewAPP"} {
				incoming := []flow.BacklogItem{{Ref: repo + "#1", Title: "Export", Owner: "pat", PRs: []string{repo + "#7"}, PRsComplete: true, Takeover: &flow.Takeover{Assignee: "pat", State: "Active"}}}
				if sync {
					h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "default", incoming))
				} else {
					h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", incoming))
				}
				if incoming[0].Ref != repo+"#1" || incoming[0].PRs[0] != repo+"#7" {
					t.Fatal("mutated input")
				}
				if it := h.item("I1"); it.Ref != "Acme/NewApp#1" || !reflect.DeepEqual(it.PRs, []string{"acme/newapp#7"}) {
					t.Fatal(it)
				}
				h.eng.View(func(s *flow.State) {
					if len(s.Items) != 1 {
						t.Fatal("duplicate item")
					}
				})
			}
			h.ok(h.eng.ObservePRs(ctx(), "github", "", flow.PRObservationRequest{ItemID: "I1", Check: h.item("I1").PRCheck, Observations: []flow.PRObservation{{Ref: "old/app#7", State: "OPEN", UpdatedAt: h.clock.Now()}}}))
			a := adoption()
			a.Repo, a.HeadRepo, a.ItemID, a.Number = "old/app", "ACME/NEWAPP", "I1", 7
			a.PRCheck = h.item("I1").PRCheck
			result := h.ok(h.eng.AdoptPR(ctx(), "github", "", a))
			assertCanonicalAdoption(t, result, "Acme/NewApp", false)
			a.ItemID, a.Number, a.Branch, a.PRCheck = "", 8, "other", 0
			result = h.ok(h.eng.AdoptPR(ctx(), "github", "", a))
			assertCanonicalAdoption(t, result, "Acme/NewApp", true)
			if h.slice("I1.1").PR.Repo != "Acme/NewApp" || h.item("I2").Ref != "Acme/NewApp#8" {
				t.Fatal("adoption lost canonical spelling")
			}
		})
	}
}

func assertCanonicalAdoption(t *testing.T, result flow.Result, repo string, standalone bool) {
	t.Helper()
	for _, ev := range result.Events {
		if ev.Type == flow.EvPRAdopted {
			var p map[string]any
			if err := json.Unmarshal(ev.Data, &p); err != nil {
				t.Fatal(err)
			}
			if p["repo"] != repo || p["head_repo"] != repo || standalone && p["ref"] != repo+"#8" {
				t.Fatal(p)
			}
			return
		}
	}
	t.Fatal("missing adoption event")
}

func TestRenameCanonicalPlanningAndForkClaim(t *testing.T) {
	for _, run := range []bool{false, true} {
		t.Run(fmt.Sprint(run), func(t *testing.T) {
			h := newHarness(t, func(c *flow.Config) { c.Forks = map[string]string{"acme/newapp": "fork/app"} })
			h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", []flow.BacklogItem{{Ref: "old/app#1", Title: "Export", Owner: "pat"}}))
			h.ok(h.eng.RenameRepo(ctx(), "operator", "", "old/app", "Acme/NewApp"))
			h.ok(h.eng.RenameRepo(ctx(), "operator", "", "fork/app", "Fork/NewApp"))
			repos := []string{"old/app", "ACME/NEWAPP"}
			h.ok(h.eng.SetWorkstreamRepos(ctx(), "operator", "", "default", repos))
			specs := []flow.SliceSpec{{Repo: "old/app", Title: "Export", AfterItems: []string{}}}
			if run {
				res := h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "planner", "default", "I1"))
				claim, ok := flow.PlanClaimFrom(res)
				if !ok {
					t.Fatal(res)
				}
				h.ok(h.eng.ProposeRunPlan(ctx(), "planner", "", claim.RunID, "I1", specs, nil))
			} else {
				h.ok(h.eng.StartPlan(ctx(), "pat", "", "default", "I1"))
				h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", specs, "rev"))
			}
			if specs[0].Repo != "old/app" || repos[0] != "old/app" {
				t.Fatal("mutated caller input")
			}
			if h.item("I1").Proposal[0].Repo != "Acme/NewApp" {
				t.Fatal("proposal not canonical")
			}
			approver := "rev"
			if run {
				approver = "pat"
			}
			h.ok(h.eng.ApprovePlan(ctx(), approver, "", "I1", nil))
			claim := h.claim("runner")
			if h.slice(claim.SliceID).PushRepo != "Fork/NewApp" {
				t.Fatal("fork claim not canonical")
			}
		})
	}
}

func TestRenameCanonicalPollerPreservesApprovalAndMergeHold(t *testing.T) {
	h, hold := heldMergeFixture(t)
	h.ok(h.eng.SetMergeHold(ctx(), "github", "", "I3.1", hold))
	h.ok(h.eng.RenameRepo(ctx(), "operator", "", "acme/app", "Acme/NewApp"))
	before := mergeHoldView(h)
	for _, repo := range []string{"acme/app", "acme/newapp", "ACME/NEWAPP"} {
		_, err := h.eng.PROpened(ctx(), "github", "", "I3.1", repo, 3, hold.HeadSHA)
		wantCode(t, err, flow.CodeConflict)
		h.ok(h.eng.MergeReadiness(ctx(), "github", "", "I3.1", repo, 3, hold.HeadSHA, "", true, ""))
		next := hold
		next.Repo = repo
		h.ok(h.eng.SetMergeHold(ctx(), "github", "", "I3.1", next))
		after := mergeHoldView(h)
		if after.PR.ApprovedSHA != before.PR.ApprovedSHA || after.PR.ApprovedBy != before.PR.ApprovedBy || !reflect.DeepEqual(after.MergeHold, before.MergeHold) || after.Version != before.Version || after.Status != before.Status {
			t.Fatalf("alias reset approval/hold: %+v", after)
		}
	}
	h.eng = h.reload()
	if !reflect.DeepEqual(mergeHoldView(h).MergeHold, before.MergeHold) {
		t.Fatal("hold lost on replay")
	}
}

func TestRenameCanonicalIgnoredIntakeAndDependencies(t *testing.T) {
	h := newHarness(t, nil)
	items := []flow.BacklogItem{{Ref: "old/app#1", Title: "First", Owner: "pat"}, {Ref: "old/app#2", Title: "Next", Owner: "pat", After: []string{"old/app#1"}}}
	h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", items))
	h.ok(h.eng.RenameRepo(ctx(), "operator", "", "old/app", "Acme/NewApp"))
	h.ok(h.eng.IntakeSourceWithIgnored(ctx(), "pat", "", "default", "", items[:1], []string{"old/app#2"}))
	if h.item("I2").Status != flow.ItemReady {
		t.Fatal("ignored alias shelved item")
	}
	h.eng.View(func(s *flow.State) {
		deps := s.ItemDependenciesOf("I2")
		if len(deps) != 1 || deps[0].ItemID != "I1" || deps[0].Ref != "Acme/NewApp#1" {
			t.Fatal(deps)
		}
	})
}

func TestRenameCanonicalReviewHold(t *testing.T) {
	h := newHarness(t, nil)
	h.ok(h.eng.AdoptPR(ctx(), "github", "", adoption()))
	sl := h.slice("I1.1")
	req := flow.RecordReviewHoldRequest{ReviewHoldTarget: flow.ReviewHoldTarget{SliceID: sl.ID, Repo: "acme/app", Number: 12, Head: sl.PR.HeadSHA, Gen: sl.ReviewHoldGen}, Kind: flow.ReviewHoldUnknown, Reason: "review activity incomplete"}
	h.ok(h.eng.RecordReviewHold(ctx(), "github", "", req))
	h.ok(h.eng.RenameRepo(ctx(), "operator", "", "acme/app", "Acme/NewApp"))
	before := h.slice(sl.ID)
	h.clock.advance(time.Second)
	for _, repo := range []string{"acme/app", "ACME/NEWAPP"} {
		req.Repo = repo
		req.Gen = h.slice(sl.ID).ReviewHoldGen
		h.ok(h.eng.RecordReviewHold(ctx(), "github", "", req))
		h.ok(h.eng.PROpened(ctx(), "github", "", sl.ID, repo, 12, sl.PR.HeadSHA))
		if !reflect.DeepEqual(before.ReviewHold, h.slice(sl.ID).ReviewHold) {
			t.Fatal("review hold reset")
		}
	}
}

func TestRenameCanonicalAmendProposals(t *testing.T) {
	for _, token := range []bool{false, true} {
		t.Run(fmt.Sprint(token), func(t *testing.T) {
			h := amendHarness(t, false, true)
			h.ok(h.eng.RenameRepo(ctx(), "operator", "", "acme/app", "Acme/NewApp"))
			claim, result := claimAmend(h, "pat", "", "I1")
			scoped := ctx()
			if token {
				scoped = amendToken(h, result)
			}
			patch := amendPatch()
			h.ok(h.eng.ProposeRunPlan(scoped, "pat", "", claim.RunID, "I1", patch, nil))
			for _, spec := range h.item("I1").Amend.Patch {
				if spec.Repo != "Acme/NewApp" {
					t.Fatal(spec)
				}
			}
			if patch[0].Repo != "acme/app" {
				t.Fatal("mutated patch")
			}
			if !token {
				// Owner-proposed amends can be replaced through the hand proposal path.
				h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", patch, "sam"))
				if h.item("I1").Amend.Patch[0].Repo != "Acme/NewApp" {
					t.Fatal("hand amend lost canonical repo")
				}
			}
		})
	}
}

func TestRenameCanonicalLiveRepliesAndReviewCommands(t *testing.T) {
	h, sl, cmd := reviewCommandHarness(t)
	h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", sl.ID, cmd.Repo, cmd.Number))
	h.ok(h.eng.RenameRepo(ctx(), "operator", "", cmd.Repo, "Acme/NewApp"))
	h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, cmd))
	h.ok(h.eng.ReviewReworkWith(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "comments", "rev", []flow.ReviewComment{{ID: "stored", Kind: "conversation", Text: "Feedback"}}, flow.ReviewOverflow{Entries: []flow.ReviewComment{{ID: "overflow", Kind: "thread"}}, Omitted: 1}))
	run := h.claim("example")
	replies := []flow.ReviewReply{{Comment: cmd.EntryID, Addressed: true}, {Comment: "stored", Addressed: true}, {Comment: "overflow", Addressed: true}, {Comment: "live", Addressed: true}}
	h.ok(h.eng.SubmitWith(ctx(), "example", "", run.RunID, sl.Branch, replies, flow.LiveReplies{Repo: cmd.Repo, Number: cmd.Number, Entries: []flow.ReviewComment{{ID: "live", Kind: "thread"}}}))
	pending := h.slice(sl.ID).PendingReplies
	if len(pending) != 1 || pending[0].Repo != "Acme/NewApp" {
		t.Fatal(pending)
	}
	if cmd.Repo != "acme/app" {
		t.Fatal("mutated command")
	}
}

func TestRenameCanonicalCriteriaAcknowledgement(t *testing.T) {
	h := newHarness(t, nil)
	h.ok(h.eng.AdoptPR(ctx(), "github", "", adoption()))
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "Exports records")))
	h.ok(h.eng.RenameRepo(ctx(), "operator", "", "acme/app", "Acme/NewApp"))
	req := flow.CriteriaPRSyncedRequest{SliceID: "I1.1", Repo: "acme/app", Number: 12, Revision: 1, BodySynced: true, CommentID: "comment"}
	h.ok(h.eng.CriteriaPRSynced(ctx(), "github", "sync", req))
	req.Repo = "ACME/NEWAPP"
	if !h.ok(h.eng.CriteriaPRSynced(ctx(), "github", "sync", req)).Duplicate {
		t.Fatal("canonical replay failed")
	}
	if len(h.slice("I1.1").PendingCriteriaSync) != 0 {
		t.Fatal("sync not acknowledged")
	}
}

func TestRenameCanonicalTeamNotifyRecords(t *testing.T) {
	h := newHarness(t, nil)
	a := adoption()
	a.HeadSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	h.ok(h.eng.AdoptPR(ctx(), "github", "", a))
	h.ok(h.eng.RenameRepo(ctx(), "operator", "", "acme/app", "Acme/NewApp"))
	head := a.HeadSHA
	routes := []flow.PRRouteObservation{{PR: "acme/app#12", Head: head, Base: head, State: "open", Routed: &flow.PRRouted{PR: "acme/app#12", Head: head, Base: head, Teams: []string{"team"}}}}
	h.ok(h.eng.ObservePRRoutes(ctx(), "github", routes))
	if routes[0].PR != "acme/app#12" || routes[0].Routed.PR != "acme/app#12" {
		t.Fatal("mutated route input")
	}
	notices := []flow.TeamNotice{{PR: "acme/app#12", Team: "team"}}
	h.ok(h.eng.RecordTeamNotices(ctx(), "github", notices, nil))
	h.ok(h.eng.RecordStageNotices(ctx(), "github", []flow.TeamStageNotice{{TeamNotice: flow.TeamNotice{PR: "ACME/NEWAPP#12", Team: "team"}, TeamStageAck: flow.TeamStageAck{Stage: flow.TeamStageReady, Head: head}}}, nil))
	h.ok(h.eng.RecordPREnded(ctx(), "github", "acme/app#12", flow.TeamStageClosed, false, false, time.Time{}))
	h.ok(h.eng.RecordPRReopened(ctx(), "github", "ACME/NEWAPP#12"))
	h.eng.View(func(s *flow.State) {
		pr, ok := s.RegisteredPR("acme/newapp#12")
		if !ok || pr.Repo != "acme/newapp" || pr.EndState != "" || pr.NoticedAt.IsZero() {
			t.Fatal(pr, ok)
		}
	})
}

func TestRenameCanonicalSourcesAndPublisher(t *testing.T) {
	policy, err := (instance.Config{Connectors: []instance.Connector{{Name: "issues", Kind: "github", Instance: "hosted", Repos: []string{"old/app", "Acme/NewApp"}, Projects: []string{"acme/3"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(c *flow.Config) { c.Loops = policy })
	for _, name := range []string{"alpha", "beta"} {
		h.ok(h.eng.AddSource(ctx(), "operator", "", "default", flow.SourceSpec{Name: name, Command: "issues", Every: "1m", Params: map[string]string{"repo": "old/app", "project": "acme/3"}}))
	}
	items := []flow.BacklogItem{{Ref: "old/app#1", Title: "First", Owner: "pat"}, {Ref: "old/app#2", Title: "Next", Owner: "pat"}}
	h.ok(h.eng.IntakeSource(ctx(), "pat", "", "default", "alpha", items))
	h.approvedItem("I1", 1)
	batch, err := h.eng.SourcePublisherBatch(ctx(), "default", "alpha", 1)
	if err != nil || len(batch.Transitions) != 1 || !batch.More {
		t.Fatal(batch, err)
	}
	opaque := json.RawMessage(`{"posted":"old/app#1"}`)
	h.ok(h.eng.AdvanceSourcePublisher(ctx(), "operator", "default", "alpha", 0, batch.Transitions[0].Seq, opaque))
	oldSource, err := h.eng.PrecheckSourceAdoption(ctx(), "operator", "", "default", "beta", []string{"old/app#2"})
	if err != nil {
		t.Fatal(err)
	}
	h.ok(h.eng.RenameRepo(ctx(), "operator", "", "old/app", "Acme/NewApp"))
	// The stored-source revision fences a worker holding the pre-rename definition.
	_, err = h.eng.AdoptSourceItems(flow.WithLoopRevision(ctx(), "default", "beta", oldSource.Revision), "operator", "", "default", "beta", []string{"old/app#2"}, items, false)
	wantCode(t, err, flow.CodeConflict)
	source, err := h.eng.PrecheckSourceAdoption(ctx(), "operator", "", "default", "beta", []string{"ACME/NEWAPP#2"})
	if err != nil {
		t.Fatal(err)
	}
	if source.Params["repo"] != "Acme/NewApp" || source.Revision <= oldSource.Revision {
		t.Fatal(source)
	}
	if _, err := policy.ResolveSource("default", source.Name, source.Command, source.Params); err != nil {
		t.Fatalf("renamed source no longer matches its connector allowlist: %v", err)
	}
	if _, err := policy.ResolveSource("default", source.Name, source.Command, map[string]string{"repo": "acme/newapp", "project": "acme/3"}); err == nil {
		t.Fatal("connector allowlist accepted different repository casing")
	}
	moved, err := h.eng.AdoptSourceItems(ctx(), "operator", "", "default", "beta", []string{"old/app#2"}, items, false)
	if err != nil || len(moved.Moves) != 1 || moved.Moves[0].Ref != "Acme/NewApp#2" {
		t.Fatal(moved, err)
	}
	after, err := h.eng.SourcePublisherBatch(ctx(), "default", "alpha", 100)
	if err != nil || after.Cursor != batch.Transitions[0].Seq || string(after.State) != string(opaque) || len(after.AdoptedAway) != 1 || after.AdoptedAway["Acme/NewApp#2"] == 0 {
		t.Fatal(after, err)
	}
	for _, tr := range after.Transitions {
		if tr.Ref != "Acme/NewApp#1" {
			t.Fatal("publisher leaked another source", tr)
		}
	}
	h.eng = h.reload()
	replay, err := h.eng.SourcePublisherBatch(ctx(), "default", "alpha", 100)
	if err != nil || !reflect.DeepEqual(after, replay) {
		t.Fatal("source publisher changed on replay", err)
	}
}

func TestRenameRequestReplayRunTokenLifetime(t *testing.T) {
	for _, state := range []string{"active", "expired", "closed"} {
		t.Run(state, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			result := h.ok(h.eng.Claim(ctx(), "runner", "", "runner", "", ""))
			claim, ok := flow.ClaimFrom(result)
			if !ok {
				t.Fatal("missing claim")
			}
			grant, err := h.eng.RunGrant(result.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			scoped := flow.WithRunGrant(ctx(), grant)
			h.ok(h.eng.RenameRepo(ctx(), "operator", "rename", "old/app", "Acme/NewApp"))
			switch state {
			case "expired":
				h.clock.advance(h.cfg.Lease)
			case "closed":
				h.ok(h.eng.Submit(scoped, "runner", "", claim.RunID, "feature"))
			}
			before := h.eng.LastSeq()
			_, err = h.eng.Heartbeat(scoped, "runner", "rename", claim.RunID, "working")
			want := flow.CodeUnauthenticated
			if state == "active" {
				want = flow.CodeConflict
			}
			wantCode(t, err, want)
			if state != "active" {
				_, err = h.eng.Heartbeat(scoped, "runner", "unused", claim.RunID, "working")
				wantCode(t, err, flow.CodeUnauthenticated)
			}
			if h.eng.LastSeq() != before {
				t.Fatal("refused request wrote events")
			}
		})
	}
}

func TestRenameDestinationIgnoresNonGitHubRefs(t *testing.T) {
	for _, ref := range []string{"acme/newapp#note", "acme/newapp#0", "acme/newapp#1#2", "ACME/NewApp#7"} {
		t.Run(ref, func(t *testing.T) {
			h := newHarness(t, nil)
			h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", []flow.BacklogItem{{Ref: ref, Title: "Export", Owner: "pat"}}))
			_, err := h.eng.RenameRepo(ctx(), "operator", "", "old/app", "Acme/NewApp")
			if ref == "ACME/NewApp#7" {
				wantCode(t, err, flow.CodeConflict)
			} else if err != nil {
				t.Fatal(err)
			}
			if h.item("I1").Ref != ref {
				t.Fatal("unrelated reference changed")
			}
		})
	}
}
