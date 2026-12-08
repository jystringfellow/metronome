package flow_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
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
	h.ok(h.eng.SetWorkstreamRepos(ctx(), "operator", "", "default", []string{"old/app"}))
	setupSeq := h.eng.LastSeq()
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
	if got, _ := h.eng.Transitions("default", setupSeq, 100); len(got) != 0 {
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
	h.ok(h.eng.SetWorkstreamRepos(ctx(), "operator", "repos", "default", []string{"taken/app", "other/app", "Acme/NewApp"}))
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
			h.ok(h.eng.SetWorkstreamRepos(ctx(), "operator", "", "default", []string{"fork/app"}))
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

func TestRenameAutoMergeLifecycle(t *testing.T) {
	for _, mode := range []string{"hold expiry", "veto", "approval recovery"} {
		for _, repo := range []string{"acme/app", "acme/newapp", "ACME/NEWAPP"} {
			t.Run(mode+"/"+repo, func(t *testing.T) {
				h, id := autoHoldHarness(t)
				if mode == "approval recovery" {
					head := h.slice(id).PR.HeadSHA
					h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, false))
					h.ok(h.eng.PRRework(ctx(), "github", "", id, head, flow.ResumeChecksFailedAfterApproval, "red", flow.ReworkOutcome{}))
				} else {
					readyHold(h, id)
					if mode == "veto" {
						h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "", id, "Please revise acme/app"))
					}
				}
				before := projected(h, id)
				h.ok(h.eng.RenameRepo(ctx(), "operator", "", "acme/app", "Acme/NewApp"))
				if before.AutoMergeHold != nil {
					before.AutoMergeHold.Repo = "Acme/NewApp"
				}
				if before.AutoMergeVeto != nil {
					before.AutoMergeVeto.Repo = "Acme/NewApp"
				}
				after := projected(h, id)
				if !reflect.DeepEqual(after.AutoMergeHold, before.AutoMergeHold) || !reflect.DeepEqual(after.AutoMergeVeto, before.AutoMergeVeto) || after.AutoMergeHoldGen != before.AutoMergeHoldGen || after.PR.ApprovedSHA != before.PR.ApprovedSHA {
					t.Fatal("rename reset auto-merge state", after)
				}
				identicalReplay(h, id)
				h.eng = h.reload()
				head := after.PR.HeadSHA
				switch mode {
				case "hold expiry":
					result := h.ok(h.eng.MergeReadiness(ctx(), "github", "", id, repo, after.PR.Number, head, "", true, ""))
					if len(result.Events) != 0 || !reflect.DeepEqual(projected(h, id).AutoMergeHold, before.AutoMergeHold) {
						t.Fatal("alias poll changed the hold")
					}
					h.clock.advance(10 * time.Minute)
					h.ok(h.eng.ExpireAutoMergeHold(ctx(), "github", "", id, repo, after.PR.Number, head, after.AutoMergeHold.Generation))
				case "veto":
					head = "new-head"
					h.ok(h.eng.ReworkFixed(ctx(), "github", "", id, repo, after.PR.Number, head, "runner"))
					if !reflect.DeepEqual(projected(h, id).AutoMergeVeto, before.AutoMergeVeto) {
						t.Fatal("renamed rework cleared the veto")
					}
					h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, head, "rev", "User", true))
				case "approval recovery":
					h.ok(h.eng.ReworkFixed(ctx(), "github", "", id, repo, after.PR.Number, head, ""))
					if got := h.slice(id); got.Status != flow.SliceApproved || got.PR.ApprovedKind != "human" {
						t.Fatal("alias recovery lost human approval", got)
					}
				}
				h.ok(h.eng.MergeReadiness(ctx(), "github", "", id, repo, after.PR.Number, head, "", true, ""))
				got := projected(h, id)
				if mode == "approval recovery" {
					if got.AutoMergeHold == nil || got.AutoMergeHold.Repo != "Acme/NewApp" || got.MergeAsk != nil {
						t.Fatal("recovered approval did not enter a canonical hold", got)
					}
				} else if got.AutoMergeHold != nil || got.AutoMergeVeto != nil || got.AutoMergeManualHead != head || got.MergeAsk == nil {
					t.Fatal("renamed expiry or human override did not stay manual", got)
				}
				identicalReplay(h, id)
			})
		}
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
	if _, err := policy.ResolveSource("default", source.Name, source.Command, map[string]string{"repo": "acme/newapp", "project": "acme/3"}); err != nil {
		t.Fatal("connector allowlist rejected the same repository identity", err)
	}
	if _, err := policy.ResolveSource("default", source.Name, source.Command, map[string]string{"repo": "acme/newapp-extra", "project": "acme/3"}); err == nil {
		t.Fatal("connector allowlist accepted a different repository")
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
			h.ok(h.eng.SetWorkstreamRepos(ctx(), "operator", "", "default", []string{"old/app"}))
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
			h.ok(h.eng.SetWorkstreamRepos(ctx(), "operator", "", "default", []string{"old/app"}))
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

func TestRenameCanonicalPROpenedPreservesEvidence(t *testing.T) {
	h := newHarness(t, nil)
	a := adoption()
	a.Number = 1
	h.ok(h.eng.AdoptPR(ctx(), "github", "", a))
	h.clock.advance(time.Second)
	a.Number, a.Branch = 2, "second"
	h.ok(h.eng.AdoptPR(ctx(), "github", "", a))
	on := true
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{LandOlderFirst: &on}))
	h.ok(h.eng.SetMergeHold(ctx(), "github", "", "I2.1", flow.MergeHold{Repo: a.Repo, PRNumber: 2, HeadSHA: a.HeadSHA, WaitsOnPR: 1, WaitsOnSlice: "I1.1", Reason: "overlap"}))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", "I2.1", a.HeadSHA, true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "", "I2.1"))
	h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", "I2.1", a.Repo, 2))
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I2.1", 0, "Exports records")))
	h.ok(h.eng.RenameRepo(ctx(), "operator", "", a.Repo, "Acme/NewApp"))
	before := h.slice("I2.1")
	if before.MergeHold == nil || before.CommandTracking == nil || len(before.PendingCriteriaSync) == 0 {
		t.Fatal("missing evidence in fixture")
	}
	for _, repo := range []string{"acme/app", "ACME/NEWAPP"} {
		result := h.ok(h.eng.PROpened(ctx(), "github", "", "I2.1", repo, 2, a.HeadSHA))
		after := h.slice("I2.1")
		if len(result.Events) == 0 || after.PR.Repo != "Acme/NewApp" || !reflect.DeepEqual(after.MergeHold, before.MergeHold) || !reflect.DeepEqual(after.CommandTracking, before.CommandTracking) || !reflect.DeepEqual(after.PendingCriteriaSync, before.PendingCriteriaSync) {
			t.Fatal("alias replaced PR evidence", after)
		}
	}
}

func TestRenameCanonicalSourceWrites(t *testing.T) {
	policy, err := (instance.Config{Connectors: []instance.Connector{{Name: "issues", Kind: "github", Instance: "hosted", Repos: []string{"old/app", "Acme/NewApp"}, Projects: []string{"acme/3"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(c *flow.Config) { c.Loops = policy })
	params := map[string]string{"repo": "old/app", "project": "acme/3"}
	h.ok(h.eng.AddSource(ctx(), "operator", "", "default", flow.SourceSpec{Name: "initial", Command: "issues", Params: params}))
	h.ok(h.eng.RenameRepo(ctx(), "operator", "", "old/app", "Acme/NewApp"))
	for i, repo := range []string{"old/app", "ACME/NEWAPP"} {
		input := map[string]string{"repo": repo, "project": "acme/3"}
		name := fmt.Sprintf("source%d", i)
		result := h.ok(h.eng.AddSource(ctx(), "operator", "", "default", flow.SourceSpec{Name: name, Command: "issues", Params: input}))
		if len(result.Events) != 1 {
			t.Fatal(result)
		}
		var payload struct {
			Params        map[string]string
			Target        string
			PublishTarget string `json:"publish_target"`
		}
		if err := json.Unmarshal(result.Events[0].Data, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Params["repo"] != "Acme/NewApp" || payload.Params["project"] != "acme/3" || !strings.HasPrefix(payload.Target, "github acme/newapp ") {
			t.Fatal(payload)
		}
		if input["repo"] != repo || params["repo"] != "old/app" {
			t.Fatal("caller map mutated")
		}
		var old *flow.StoredSource
		h.eng.View(func(s *flow.State) { old = s.Workstreams["default"].Sources[name] })
		input["project"] = "acme/3"
		result = h.ok(h.eng.SetSource(ctx(), "operator", "", "default", name, flow.SourcePatch{Params: &input}))
		if len(result.Events) != 0 {
			t.Fatal("equivalent alias wrote an event", result)
		}
		every := "2m"
		result = h.ok(h.eng.SetSource(ctx(), "operator", "", "default", name, flow.SourcePatch{Params: &input, Every: &every}))
		if len(result.Events) != 1 || old.Every != "5m" || old.Params["repo"] != "Acme/NewApp" || input["repo"] != repo {
			t.Fatal("patch changed previous map", result, old)
		}
		h.eng.View(func(s *flow.State) {
			src := s.Workstreams["default"].Sources[name]
			if src.Params["repo"] != "Acme/NewApp" || src.Params["project"] != "acme/3" || src.Every != "2m" || !strings.HasPrefix(src.Target, "github acme/newapp ") {
				t.Fatal(src)
			}
		})
	}
}

func TestRenameSourceWritesRetainConnectorAuthorization(t *testing.T) {
	policy, err := (instance.Config{Connectors: []instance.Connector{{Name: "issues", Kind: "github", Instance: "hosted", Repos: []string{"old/app"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(c *flow.Config) { c.Loops = policy })
	spec := flow.SourceSpec{Name: "initial", Command: "issues", Params: map[string]string{"repo": "old/app"}}
	h.ok(h.eng.AddSource(ctx(), "operator", "", "default", spec))
	h.ok(h.eng.RenameRepo(ctx(), "operator", "", "old/app", "Acme/NewApp"))
	before := h.eng.LastSeq()
	spec.Name = "new"
	_, err = h.eng.AddSource(ctx(), "operator", "", "default", spec)
	wantCode(t, err, flow.CodeInvalid)
	patch := map[string]string{"repo": "old/app"}
	_, err = h.eng.SetSource(ctx(), "operator", "", "default", "initial", flow.SourcePatch{Params: &patch})
	wantCode(t, err, flow.CodeInvalid)
	if h.eng.LastSeq() != before || spec.Params["repo"] != "old/app" || patch["repo"] != "old/app" {
		t.Fatal("refused source write changed state")
	}
}

func TestRenameDroppedPRObservationAndRetry(t *testing.T) {
	for _, observedBefore := range []bool{false, true} {
		t.Run(fmt.Sprint(observedBefore), func(t *testing.T) {
			h := newHarness(t, nil)
			h.ok(h.eng.AdoptPR(ctx(), "github", "", adoption()))
			h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.1", "Refile"))
			req := flow.DroppedPRObservation{SliceID: "I1.1", Repo: "acme/app", Number: 12}
			var first flow.Result
			if observedBefore {
				first = h.ok(h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(req), req))
			}
			h.ok(h.eng.RenameRepo(ctx(), "operator", "", "acme/app", "Acme/NewApp"))
			if !observedBefore {
				first = h.ok(h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(req), req))
			}
			before := h.slice("I1.1")
			if before.DroppedPRMerged == nil || before.DroppedPRMerged.Repo != "Acme/NewApp" || before.PR.Repo != "Acme/NewApp" {
				t.Fatal(before)
			}
			if !observedBefore {
				var payload struct {
					DroppedPR *flow.DroppedPRObservation `json:"dropped_pr"`
				}
				if err := json.Unmarshal(first.Events[0].Data, &payload); err != nil || payload.DroppedPR == nil || payload.DroppedPR.Repo != "Acme/NewApp" {
					t.Fatal(payload, err)
				}
			}
			checkAliases := func() {
				t.Helper()
				seq := h.eng.LastSeq()
				h.eng.View(func(s *flow.State) {
					if len(s.Flags) != 1 {
						t.Fatal("duplicate reconciliation flags", s.Flags)
					}
					for _, flag := range s.Flags {
						if flag.DroppedPR == nil || flag.DroppedPR.Repo != "Acme/NewApp" || !reflect.DeepEqual(flag.DroppedPR, s.Slices[req.SliceID].DroppedPRMerged) {
							t.Fatal("flag and slice observations must use the canonical repository", flag.DroppedPR, s.Slices[req.SliceID].DroppedPRMerged)
						}
					}
				})
				for _, repo := range []string{"acme/app", "Acme/NewApp", "ACME/NEWAPP"} {
					alias := req
					alias.Repo = repo
					result := h.ok(h.eng.DroppedPRMerged(ctx(), "operator", flow.DroppedPRMergedID(alias), alias))
					if !result.Duplicate || h.eng.LastSeq() != seq || !reflect.DeepEqual(before.DroppedPRMerged, h.slice("I1.1").DroppedPRMerged) {
						t.Fatal("alias created another observation", result)
					}
				}
			}
			checkAliases()
			h.eng = h.reload()
			checkAliases()
			seq := h.eng.LastSeq()
			retry := h.ok(h.eng.DroppedPRMerged(ctx(), "operator", flow.DroppedPRMergedID(req), req))
			if !retry.Duplicate || !reflect.DeepEqual(retry.Events, first.Events) || h.eng.LastSeq() != seq {
				t.Fatal(retry)
			}
			var flagID string
			h.eng.View(func(s *flow.State) {
				for id := range s.Flags {
					flagID = id
				}
			})
			h.ok(h.eng.ResolveFlag(ctx(), "pat", "", flagID, "Reconciled"))
			checkAliases()
			h.eng = h.reload()
			checkAliases()
			wrong := req
			wrong.Number++
			_, err := h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(req), wrong)
			wantCode(t, err, flow.CodeConflict)
			mixed := req
			mixed.Repo = "ACME/NEWAPP"
			_, err = h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(req), mixed)
			wantCode(t, err, flow.CodeConflict)
		})
	}
	h := newHarness(t, nil)
	h.ok(h.eng.AdoptPR(ctx(), "github", "", adoption()))
	h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.1", "Refile"))
	h.ok(h.eng.RenameRepo(ctx(), "operator", "", "acme/app", "Acme/NewApp"))
	req := flow.DroppedPRObservation{SliceID: "I1.1", Repo: "ACME/NEWAPP", Number: 12}
	h.ok(h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(req), req))
	if h.slice("I1.1").DroppedPRMerged.Repo != "Acme/NewApp" {
		t.Fatal("mixed-case observation was not canonical")
	}
}

func TestRenameRefCollisionsArchiveAndReuse(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("old", flow.PartialLimits{})
	items := []flow.BacklogItem{{Ref: "acme/app#7", Title: "Export", Owner: "pat"}}
	h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "old", items))
	h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "", "old"))
	h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", items))
	h.ok(h.eng.RenameRepo(ctx(), "operator", "", "acme/app", "Acme/NewApp"))
	for _, id := range []string{"I1", "I2"} {
		if h.item(id).Ref != "Acme/NewApp#7" {
			t.Fatal(h.item(id))
		}
	}
	for _, repo := range []string{"acme/app", "acme/newapp"} {
		items[0].Ref = repo + "#7"
		h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", items))
	}
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		if len(s.Items) != 2 || s.Items["I2"].Workstream != "default" {
			t.Fatal(s.Items)
		}
	})
}

func TestRenameDecodedConnectorSourceContinuity(t *testing.T) {
	for _, operation := range []string{"add", "set", "resolve"} {
		for _, repo := range []string{"acme/app", "Acme/NewApp", "acme/newapp", "ACME/NEWAPP"} {
			t.Run(operation+"/"+repo, func(t *testing.T) {
				cfg, err := instance.Decode([]byte(`{"version":1,"connectors":[{"name":"issues","kind":"github","instance":"hosted","repos":["acme/app","acme/newapp","example/final","acme/app-extra"],"projects":["acme/3"],"publish":true}]}`))
				if err != nil {
					t.Fatal(err)
				}
				policy, err := cfg.LoopPolicy(nil)
				if err != nil {
					t.Fatal(err)
				}
				h := newHarness(t, func(c *flow.Config) { c.Loops = policy })
				spec := flow.SourceSpec{Name: "initial", Command: "issues", Params: map[string]string{"repo": "acme/app", "project": "acme/3", "owner": "pat"}}
				h.ok(h.eng.AddSource(ctx(), "operator", "", "default", spec))
				rename := h.ok(h.eng.RenameRepo(ctx(), "operator", "", "acme/app", "Acme/NewApp"))
				checkStored := func(name string) {
					t.Helper()
					h.eng.View(func(s *flow.State) {
						src := s.Workstreams["default"].Sources[name]
						if src.Params["repo"] != "Acme/NewApp" || src.Revision < rename.Events[0].Seq {
							t.Fatal("lost canonical identity or revision", src)
						}
						resolved, err := policy.ResolveSource("default", name, src.Command, src.Params)
						if err != nil {
							t.Fatal("stored source stopped resolving", err)
						}
						if resolved.Target != src.Target || resolved.PublishTarget != src.PublishTarget || resolved.PublishRepo != "Acme/NewApp" {
							t.Fatal("resolved identity differs from stored source", resolved, src)
						}
					})
				}
				input := map[string]string{"repo": repo, "project": "acme/3", "owner": "sam"}
				switch operation {
				case "add":
					h.ok(h.eng.AddSource(ctx(), "operator", "", "default", flow.SourceSpec{Name: "added", Command: "issues", Params: input}))
					checkStored("added")
				case "set":
					h.ok(h.eng.SetSource(ctx(), "operator", "", "default", "initial", flow.SourcePatch{Params: &input}))
				case "resolve":
					checkStored("initial")
				}
				if input["repo"] != repo || spec.Params["repo"] != "acme/app" {
					t.Fatal("source input mutated")
				}
				h.eng = h.reload()
				checkStored("initial")
				if operation == "add" {
					checkStored("added")
				}
			})
		}
	}
}
