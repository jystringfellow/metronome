package flow_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

var released = flow.ReleaseReport{Outcome: "released", Summary: "Deployment verified", Evidence: "https://example.com/deployments/42"}
var releaseFailed = flow.ReleaseReport{Outcome: "failed", Reason: "Health check failed"}

func TestReleaseOwnerSignoffRequiresVerifiedRunForSameActor(t *testing.T) {
	for _, mode := range []string{"signed in", "no sign-in", "legacy", "unverified"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
			ownerCtx := ctx()
			if mode == "signed in" {
				ownerCtx = flow.WithAuth(ownerCtx, "https://login.example.com", "pat-id")
			}
			result := h.ok(h.eng.ClaimRelease(ownerCtx, "pat", "claim", flow.ReleaseClaimRequest{Runner: "laptop", Item: "I1"}))
			grant, err := h.eng.RunGrant(result.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			scoped := flow.WithRunGrant(ctx(), grant)
			switch mode {
			case "legacy":
				if _, err := h.store.Append(ctx(), []flow.Event{
					{ID: "legacy-report", Type: flow.EvReleaseReported, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(fmt.Sprintf(`{"run_id":%q,"item_id":"I1","flag_id":"F2","outcome":"released","summary":"Deployment verified","evidence":"https://example.com/deployments/42"}`, grant.RunID))},
					{ID: "legacy-close", Type: flow.EvRunClosed, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(fmt.Sprintf(`{"run_id":%q,"reason":"reported"}`, grant.RunID))},
					{ID: "legacy-ask", Type: flow.EvFlagRaised, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(`{"flag_id":"F2","subject":{"kind":"item","id":"I1"},"ask":"verify","owner":"pat"}`)},
				}); err != nil {
					t.Fatal(err)
				}
			case "unverified":
				h.ok(h.eng.ReportRelease(ownerCtx, "pat", "report", grant.RunID, released))
			default:
				h.ok(h.eng.ReportRelease(scoped, "pat", "report", grant.RunID, released))
			}
			h.eng = h.reload()
			flag := h.item("I1").ReleaseSignoff
			before := h.eng.LastSeq()
			denied, err := h.eng.ResolveFlag(scoped, "pat", "report", flag, flow.SignoffAnswer, "")
			wantCode(t, err, flow.CodeForbidden)
			_, err = h.eng.ResolveFlag(ctx(), "sam", "", flag, flow.SignoffAnswer, "")
			wantCode(t, err, flow.CodeConflict)
			if denied.Duplicate || h.eng.LastSeq() != before {
				t.Fatal("refused sign-off replayed or recorded events")
			}
			_, err = h.eng.ResolveFlag(ownerCtx, "pat", "signoff", flag, flow.SignoffAnswer, "")
			if mode == "unverified" {
				wantCode(t, err, flow.CodeConflict)
				h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
			} else if err != nil {
				t.Fatal(err)
			}
			if h.item("I1").Status != flow.ItemDone {
				t.Fatal("item did not finish release")
			}
		})
	}
}

func (h *harness) claimRelease(actor, item string) flow.ReleaseClaim {
	h.t.Helper()
	claim, ok := flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(ctx(), actor, "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: item})))
	if !ok {
		h.t.Fatal("claim produced no release run")
	}
	return claim
}

func (h *harness) releaseHistory() flow.ReleaseHistory {
	h.t.Helper()
	var history flow.ReleaseHistory
	h.eng.View(func(s *flow.State) { history, _ = s.ReleaseHistoryOf("I1") })
	return history
}

func TestReleaseDispatcherRevisionFencesClaims(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	ws := flow.DefaultWorkstream
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{ws: {"pat"}}))
	h.backlog(1)
	h.approvedItem("I1", 1)
	h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))

	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Stage, spec.Runner = "deploy", "worker", "release", "first"
	old := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", ws, spec)).Events[0].Seq
	runner := "second"
	current := h.ok(h.eng.SetDispatcher(ctx(), "pat", "", ws, spec.Name, flow.DispatcherPatch{Runner: &runner})).Events[0].Seq
	claim := func(revision int64, requestID, runner string) (flow.Result, error) {
		return h.eng.ClaimRelease(flow.WithLoopRevision(ctx(), ws, spec.Name, revision), "pat", requestID,
			flow.ReleaseClaimRequest{Runner: runner, Workstream: ws})
	}
	refuse := func(revision int64, requestID, runner string) {
		t.Helper()
		before := h.eng.LastSeq()
		res, err := claim(revision, requestID, runner)
		wantCode(t, err, flow.CodeConflict)
		if len(res.Events) != 0 || res.RunToken != "" || h.eng.LastSeq() != before {
			t.Fatal("stale release dispatcher returned privileged results or changed the log")
		}
	}
	refuse(old, "", spec.Runner)
	res := h.ok(claim(current, "release-claim", runner))
	if result, ok := flow.ReleaseClaimFrom(res); !ok || result.ItemID != "I1" {
		t.Fatal("current dispatcher did not claim eligible release work")
	}
	h.ok(h.eng.RemoveDispatcher(ctx(), "pat", "", ws, spec.Name))
	refuse(current, "release-claim", runner)
	refuse(current, "", runner)
}

func TestReleaseClaimRenewalAndSignoff(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Limits.Release = 1 })
	h.backlog(2)
	h.approvedItem("I1", 1)
	h.approvedItem("I2", 1)
	first, second := h.claimAndApprove(), h.claimAndApprove()
	req := flow.ReleaseClaimRequest{Runner: "release-runner"}
	_, err := h.eng.ClaimRelease(ctx(), "runner", "", req)
	wantCode(t, err, flow.CodeNoWork)
	h.ok(h.eng.PRMerged(ctx(), "github", "", first, ""))
	h.ok(h.eng.PRMerged(ctx(), "github", "", second, ""))
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: req.Runner, Item: "I2"})
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.Assign(ctx(), "pat", "", "I1", req.Runner))
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "other"})
	wantCode(t, err, flow.CodeNoWork)
	req.Assigned = true
	claim, ok := flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(ctx(), "runner", "", req)))
	if !ok || claim.ItemID != "I1" || claim.Stage != "release" || claim.AssignedTo != req.Runner || !claim.LeaseUntil.Equal(h.clock.now.Add(h.cfg.Lease)) {
		t.Fatal(claim)
	}
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", req)
	wantCode(t, err, flow.CodeNoWork)
	h.clock.advance(h.cfg.Lease / 2)
	h.ok(h.eng.Heartbeat(ctx(), "runner", "", claim.RunID, "deploying"))
	h.eng.View(func(s *flow.State) {
		r := s.Runs[claim.RunID]
		if !r.LeaseUntil.Equal(h.clock.now.Add(h.cfg.Lease)) || r.SliceID != "" || r.LastNote != "deploying" || s.Usage().Release != 1 {
			t.Fatal(r, s.Usage())
		}
	})
	_, err = h.eng.Submit(ctx(), "runner", "", claim.RunID, "branch")
	wantCode(t, err, flow.CodeConflict)
	for _, report := range []flow.ReleaseReport{
		{Outcome: "released", Evidence: released.Evidence},
		{Outcome: "released", Summary: "verified", Evidence: "//example.com"},
		{Outcome: "failed", Reason: "line\nbreak"},
		{Outcome: "failed", Reason: strings.Repeat("x", 501)},
		{Outcome: "failed", Reason: "\xff"},
	} {
		_, err = h.eng.ReportRelease(ctx(), "runner", "", claim.RunID, report)
		wantCode(t, err, flow.CodeInvalid)
	}
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", claim.RunID, released))
	_, err = h.eng.ReportRelease(ctx(), "runner", "", claim.RunID, released)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", req)
	wantCode(t, err, flow.CodeNoWork)
	h.clock.advance(2 * h.cfg.AskTimeout)
	h.ok(h.eng.Tick(ctx()))
	h.eng = h.reload()
	it := h.item("I1")
	if it.LastRelease == nil || it.LastRelease.Evidence != released.Evidence || !it.HoldsRelease || it.ReleaseRunID != "" || it.ReleaseSignoff == "" {
		t.Fatal(it)
	}
	h.eng.View(func(s *flow.State) {
		ask := s.Flags[it.ReleaseSignoff]
		if ask.Closed || ask.Ask != flow.AskVerify || ask.Owner != "pat" ||
			!strings.Contains(ask.Question, released.Evidence) || !strings.Contains(ask.Question, `Answer "Signed off"`) {
			t.Fatal(ask)
		}
	})
	for _, actor := range []string{"runner", "someone"} {
		_, err = h.eng.ResolveFlag(ctx(), actor, "", it.ReleaseSignoff, flow.SignoffAnswer, "")
		wantCode(t, err, flow.CodeConflict)
	}
	seq := h.eng.LastSeq()
	_, err = h.eng.ResolveFlag(ctx(), "pat", "", it.ReleaseSignoff, "REJECT: prod is down", "")
	wantCode(t, err, flow.CodeInvalid)
	if h.eng.LastSeq() != seq {
		t.Fatal("refused answer wrote events")
	}
	h.eng.View(func(s *flow.State) {
		item, ask := s.Items["I1"], s.Flags[it.ReleaseSignoff]
		if item.Status != flow.ItemReleasing || !item.HoldsRelease || ask.Closed {
			t.Fatal(item, ask)
		}
	})
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", it.ReleaseSignoff, " signed off ", ""))
	h.wantDone("I1")
	if next := h.item("I2"); next.Status != flow.ItemReleasing || !next.HoldsRelease {
		t.Fatal(next)
	}
}

func TestRepeatedlyStalledReleaseYieldsToHigherRank(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Limits.Release = 2 })
	h.backlog(3)
	mergeNext := func(item string) {
		h.approvedItem(item, 1)
		h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
	}
	mergeNext("I1")
	mergeNext("I2")

	run := h.claimRelease("runner", "I2")
	h.ok(h.eng.ReleaseRun(ctx(), "runner", "", run.RunID))
	run = h.claimRelease("runner", "")
	if run.ItemID != "I2" {
		t.Fatalf("first stall should get a priority retry, got %s", run.ItemID)
	}
	h.clock.advance(h.cfg.Lease)
	h.ok(h.eng.Tick(ctx()))
	h.eng = h.reload()
	if item := h.item("I2"); item.ReleaseStalls != 2 || !item.HoldsRelease {
		t.Fatal(item)
	}
	run = h.claimRelease("runner", "")
	if run.ItemID != "I1" {
		t.Fatalf("repeatedly stalled release should yield to I1, got %s", run.ItemID)
	}
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, released))
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", h.item("I1").ReleaseSignoff, flow.SignoffAnswer, ""))
	run = h.claimRelease("runner", "")
	if run.ItemID != "I2" {
		t.Fatalf("stalled release should remain eligible, got %s", run.ItemID)
	}
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, releaseFailed))
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", h.item("I2").ReleaseFailure, "try again", ""))
	if stalls := h.item("I2").ReleaseStalls; stalls != 0 {
		t.Fatalf("report should reset release stalls, got %d", stalls)
	}
	mergeNext("I3")
	h.eng = h.reload()
	if run = h.claimRelease("runner", ""); run.ItemID != "I2" {
		t.Fatalf("reported release should resume with priority after replay, got %s", run.ItemID)
	}
}

func TestReleaseFailureRetryExpiryDropAndManualOverride(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	slice := h.claimAndApprove()
	mergedAt := h.clock.now.Add(-time.Minute)
	details := flow.MergeDetails{MergeCommit: strings.Repeat("a", 40), MergedAt: mergedAt}
	_, err := h.eng.PRMerged(ctx(), "github", "", slice, "", flow.MergeDetails{MergeCommit: "short"})
	wantCode(t, err, flow.CodeInvalid)
	h.ok(h.eng.PRMerged(ctx(), "github", "", slice, "", details))
	if pr := h.slice(slice).PR; pr.MergeCommit != details.MergeCommit || !pr.MergedAt.Equal(mergedAt) {
		t.Fatal(pr)
	}
	run := h.claimRelease("runner", "")
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, releaseFailed))
	h.clock.advance(2 * h.cfg.AskTimeout)
	h.ok(h.eng.Tick(ctx()))
	it := h.item("I1")
	h.eng.View(func(s *flow.State) {
		ask := s.Flags[it.ReleaseFailure]
		if ask == nil || ask.Closed || ask.Ask != flow.AskDecide || ask.Owner != "pat" || !strings.Contains(ask.Question, releaseFailed.Reason) || !it.HoldsRelease {
			t.Fatal(it, ask)
		}
	})
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "release-runner"})
	wantCode(t, err, flow.CodeNoWork)
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", it.ReleaseFailure, "try again", ""))
	run = h.claimRelease("runner", "")
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, releaseFailed))
	run = h.claimRelease("runner", "I1")
	h.clock.advance(h.cfg.Lease + h.cfg.StallTimeout)
	h.ok(h.eng.Tick(ctx()))
	run = h.claimRelease("runner", "")
	h.ok(h.eng.ReleaseRun(ctx(), "runner", "", run.RunID))
	run = h.claimRelease("runner", "")
	h.ok(h.eng.FlagRun(ctx(), "runner", "", run.RunID, flow.AskAnswer, "Which target?", ""))
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: "I1"})
	wantCode(t, err, flow.CodeConflict)
	var flag string
	h.eng.View(func(s *flow.State) { flag = s.Inbox("pat")[0].ID })
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", flag, "example", ""))
	run = h.claimRelease("runner", "")
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	h.wantDone("I1")
	history := h.releaseHistory()
	want := []string{"failed", "failed", "lease_expired", "dropped", "dropped", "superseded"}
	if len(history.Attempts) != len(want) {
		t.Fatal(history)
	}
	for i, attempt := range history.Attempts {
		if attempt.Outcome != want[i] || attempt.ClosedAt.Before(attempt.ClaimedAt) {
			t.Fatal(attempt)
		}
	}
	if history.Attempts[0].FailureResolution == nil || history.Attempts[0].FailureResolution.Answer != "try again" ||
		history.Attempts[1].FailureResolution == nil || !strings.HasPrefix(history.Attempts[1].FailureResolution.Answer, "superseded by release claim ") {
		t.Fatal(history)
	}
	h.eng = h.reload()
	h.wantDone("I1")
	if !reflect.DeepEqual(history, h.releaseHistory()) || h.slice(slice).PR.MergeCommit != details.MergeCommit {
		t.Fatal(h.releaseHistory())
	}
}

func TestReleaseOptInEvaluatedAtFinalApproval(t *testing.T) {
	for _, tc := range []struct {
		name       string
		enabled    bool
		mergeFirst bool
	}{
		{name: "default despite later toggle"},
		{name: "opted in despite later toggle", enabled: true},
		{name: "opted in merge before approval", enabled: true, mergeFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItemAt("I1", 1, 1)
			set := func(value string) {
				h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", "default", flow.ReleaseSettings{ClaimTiers: value}))
			}
			if tc.enabled {
				set("all")
			}
			slice := h.claim("runner").SliceID
			h.toReview(slice)
			if !tc.mergeFirst {
				h.ok(h.eng.PRApproved(ctx(), "github", "", slice, "sha-"+slice, "rev"))
				if tc.enabled {
					set("2_and_3")
				} else {
					set("all")
				}
			}
			h.ok(h.eng.PRMerged(ctx(), "github", "", slice, "rev"))
			if tc.enabled {
				if it := h.item("I1"); it.Status != flow.ItemReleasing || !it.HoldsRelease {
					t.Fatal(it)
				}
				run := h.claimRelease("runner", "")
				h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, released))
			}
			h.wantDone("I1")
		})
	}
}

func TestReleaseReportWrongStageAndManualSignoffOverride(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("runner")
	_, err := h.eng.ReportRelease(ctx(), "runner", "", claim.RunID, released)
	wantCode(t, err, flow.CodeConflict)
	h.toReview(claim.SliceID)
	h.ok(h.eng.PRMerged(ctx(), "github", "", claim.SliceID, "rev"))
	run := h.claimRelease("pat", "")
	h.ok(h.eng.ReportRelease(ctx(), "pat", "", run.RunID, released))
	flag := h.item("I1").ReleaseSignoff
	_, err = h.eng.ResolveFlag(ctx(), "pat", "", flag, flow.SignoffAnswer, "")
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	h.wantDone("I1")
	h.eng.View(func(s *flow.State) {
		if s.Flags[flag].Answer != "release finished by hand" || s.Items["I1"].ReleaseSignoff != "" || len(s.Inbox("pat")) != 0 {
			t.Fatal(s.Flags[flag], s.Items["I1"])
		}
	})
}
