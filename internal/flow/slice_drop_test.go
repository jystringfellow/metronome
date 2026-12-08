package flow_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestDropSlicePermissions(t *testing.T) {
	for _, conditional := range []bool{false, true} {
		for _, actor := range []string{"pat", "owner", "operator", "member", "outsider"} {
			name := actor
			if conditional {
				name += "/expected"
			}
			t.Run(name, func(t *testing.T) {
				h := newHarness(t, nil)
				h.backlog(1)
				h.approvedItem("I1", 1)
				h.ok(h.eng.AddOwner(ctx(), "operator", "", "default", "owner"))
				h.ok(h.eng.AddMember(ctx(), "operator", "", "default", "member"))
				claim := h.claim("runner")
				if !conditional || actor == "member" || actor == "outsider" {
					h.clock.advance(h.cfg.Lease + time.Second)
				}
				seq := h.eng.LastSeq()
				var err error
				if conditional {
					status := flow.SliceRunning
					_, err = h.eng.DropSliceExpected(ctx(), actor, "drop", "I1.1", "", flow.SliceDropPreconditions{ExpectedStatus: &status, ExpectedRun: &claim.RunID})
				} else {
					_, err = h.eng.DropSlice(ctx(), actor, "drop", "I1.1", "")
				}
				if actor == "member" || actor == "outsider" {
					wantCode(t, err, flow.CodeForbidden)
					if h.eng.LastSeq() != seq {
						t.Fatal("denial appended housekeeping")
					}
				} else if err != nil || h.slice("I1.1").Status != flow.SliceDropped {
					t.Fatal(err, h.slice("I1.1"))
				}
			})
		}
	}
}

func TestDropSlicePartialTransition(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 2)
	claim := h.claim("runner")
	seq := h.eng.LastSeq()
	h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.2", ""))
	transitions, _ := h.eng.Transitions("default", seq, 100)
	if len(transitions) != 1 || transitions[0].Transition != flow.TransitionSliceDropped || transitions[0].SliceID != "I1.2" {
		t.Fatalf("unexpected partial drop transitions: %+v", transitions)
	}
	if h.slice(claim.SliceID).Status != flow.SliceRunning || h.item("I1").Status != flow.ItemExecuting {
		t.Fatal("partial drop ended executing work")
	}
	h.eng = h.reload()
	replayed, _ := h.eng.Transitions("default", seq, 100)
	if !reflect.DeepEqual(transitions, replayed) {
		t.Fatalf("replayed transitions differ: %+v", replayed)
	}
}

func TestDropSlicePendingReplies(t *testing.T) {
	for _, drop := range []bool{false, true} {
		h := newHarness(t, nil)
		h.backlog(1)
		h.approvedItem("I1", 2)
		claim := h.claim("runner")
		h.toReview(claim.SliceID)
		sl := h.slice(claim.SliceID)
		h.ok(h.eng.ReviewRework(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "command", "pat", []flow.ReviewComment{{Kind: "thread", ID: "T1", Author: "pat", Text: "Please add tests"}}))
		rework := h.claim("runner")
		h.ok(h.eng.Submit(ctx(), "runner", "", rework.RunID, h.history(rework.RunID).Branch, []flow.ReviewReply{{Comment: "T1", Addressed: true, Note: "Added tests"}}))
		h.ok(h.eng.PROpened(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number, "newhead"))
		if drop {
			h.ok(h.eng.DropSlice(ctx(), "pat", "", sl.ID, ""))
		}
		seq := h.eng.LastSeq()
		result, err := h.eng.ReviewRepliesPosted(ctx(), "github", "", flow.ReviewRepliesRequest{SliceID: sl.ID, RunID: rework.RunID, Replied: []string{"T1"}, Posted: []string{"P1"}})
		if drop {
			wantCode(t, err, flow.CodeConflict)
			if h.eng.LastSeq() != seq {
				t.Fatal("refused reply appended events")
			}
		} else {
			h.ok(result, err)
		}
	}
}

func TestDropSliceRunAndReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claimed := h.ok(h.eng.Claim(flow.WithAuth(ctx(), "https://issuer.example", "pat-id"), "pat", "claim", "runner", "", ""))
	claim, ok := flow.ClaimFrom(claimed)
	if !ok {
		t.Fatal("no claim")
	}
	grant, err := h.eng.RunGrant(claimed.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	scoped := flow.WithRunGrant(ctx(), grant)
	seq := h.eng.LastSeq()
	status := flow.SliceRunning
	pre := flow.SliceDropPreconditions{ExpectedStatus: &status, ExpectedRun: &claim.RunID}
	_, err = h.eng.DropSlice(scoped, "pat", "forbidden", claim.SliceID, "")
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.DropSliceExpected(scoped, "pat", "forbidden", claim.SliceID, "", pre)
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.DropSlice(ctx(), claimed.RunToken, "forbidden", claim.SliceID, "")
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.DropSliceExpected(ctx(), claimed.RunToken, "forbidden", claim.SliceID, "", pre)
	wantCode(t, err, flow.CodeForbidden)
	for _, bad := range []string{"bad\nreason", "\xff", "bad\x00reason", strings.Repeat("é", 251), claimed.RunToken} {
		_, err := h.eng.DropSlice(ctx(), "pat", "invalid", claim.SliceID, bad)
		wantCode(t, err, flow.CodeInvalid)
	}
	wrong, empty := flow.SliceQueued, ""
	for _, pre := range []flow.SliceDropPreconditions{{ExpectedStatus: &wrong}, {ExpectedRun: &empty}} {
		_, err := h.eng.DropSliceExpected(ctx(), "pat", "stale", claim.SliceID, "", pre)
		wantCode(t, err, flow.CodeConflict)
	}
	if h.eng.LastSeq() != seq {
		t.Fatal("refused commands appended events")
	}
	reason := strings.Repeat("é", 250)
	result := h.ok(h.eng.DropSliceExpected(ctx(), "pat", "drop", claim.SliceID, reason, pre))
	wantEventTypes(t, result, flow.EvRunClosed, flow.EvSliceDropped, flow.EvItemDropped)
	if !strings.Contains(string(result.Events[0].Data), `"reason":"slice_dropped"`) {
		t.Fatal(result.Events[0])
	}
	h.eng = h.reload()
	sl := h.slice(claim.SliceID)
	if sl.Status != flow.SliceDropped || sl.RunID != "" || sl.DroppedBy != "pat" || sl.DroppedReason != reason || !sl.DroppedAt.Equal(h.clock.Now()) || sl.HoldsExecute || sl.HoldsReview {
		t.Fatal(sl)
	}
	if h.item("I1").Status != flow.ItemDropped {
		t.Fatal(h.item("I1"))
	}
	seq = h.eng.LastSeq()
	retry := h.ok(h.eng.DropSliceExpected(ctx(), "pat", "drop", claim.SliceID, reason, pre))
	if !retry.Duplicate || !reflect.DeepEqual(result.Events, retry.Events) {
		t.Fatal(retry)
	}
	_, err = h.eng.DropSliceExpected(ctx(), "pat", "drop", claim.SliceID, "changed", pre)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.DropSliceExpected(ctx(), "operator", "drop", claim.SliceID, reason, pre)
	wantCode(t, err, flow.CodeConflict)
	for _, changed := range []flow.SliceDropPreconditions{{ExpectedStatus: &wrong, ExpectedRun: &claim.RunID}, {ExpectedStatus: &status, ExpectedRun: &empty}, {}} {
		_, err = h.eng.DropSliceExpected(ctx(), "pat", "drop", claim.SliceID, reason, changed)
		wantCode(t, err, flow.CodeConflict)
	}
	_, err = h.eng.DropSlice(ctx(), "pat", "again", claim.SliceID, "")
	wantCode(t, err, flow.CodeConflict)
	for _, caller := range []struct {
		ctx  context.Context
		code flow.ErrorCode
	}{{ctx(), flow.CodeConflict}, {scoped, flow.CodeUnauthenticated}} {
		_, err = h.eng.Heartbeat(caller.ctx, "pat", "", claim.RunID, "working")
		wantCode(t, err, caller.code)
		_, err = h.eng.Submit(caller.ctx, "pat", "", claim.RunID, "topic")
		wantCode(t, err, caller.code)
		_, err = h.eng.FlagRun(caller.ctx, "pat", "", claim.RunID, flow.AskDecide, "question", "pat")
		wantCode(t, err, caller.code)
		_, err = h.eng.ReleaseRun(caller.ctx, "pat", "", claim.RunID)
		wantCode(t, err, caller.code)
	}
	if h.eng.LastSeq() != seq {
		t.Fatal("retry or closed run appended events")
	}
}

func TestDropSliceReviewAndCompletion(t *testing.T) {
	for _, tier := range []int{1, 2} {
		h := newHarness(t, nil)
		h.backlog(1)
		h.approvedItemAt("I1", 2, tier)
		first, second := h.claim("runner"), h.claim("runner")
		h.toReview(first.SliceID)
		h.ok(h.eng.Submit(ctx(), "runner", "", second.RunID, "second"))
		h.ok(h.eng.PROpened(ctx(), "github", "", second.SliceID, "acme/app", 11, "second"))
		h.ok(h.eng.ChecksCompleted(ctx(), "github", "", second.SliceID, "second", true))
		h.ok(h.eng.ReadyForReview(ctx(), "github", "", second.SliceID))
		if h.usage().PerApprover["rev"] != 2 {
			t.Fatal(h.usage())
		}
		pr := h.slice(first.SliceID).PR
		h.ok(h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectSlice, ID: first.SliceID}, flow.AskDecide, "question", "pat"))
		h.ok(h.eng.DropSlice(ctx(), "pat", "drop", first.SliceID, "not needed"))
		if u := h.usage(); u.PerApprover["rev"] != 1 || u.Review != 1 || u.Execute != 0 {
			t.Fatal(u)
		}
		if !reflect.DeepEqual(pr, h.slice(first.SliceID).PR) {
			t.Fatal("drop altered PR")
		}
		_, err := h.eng.PROpened(ctx(), "github", "", first.SliceID, pr.Repo, pr.Number, "changed")
		wantCode(t, err, flow.CodeConflict)
		_, err = h.eng.ChecksCompleted(ctx(), "github", "", first.SliceID, pr.HeadSHA, true)
		wantCode(t, err, flow.CodeConflict)
		_, err = h.eng.PRMerged(ctx(), "github", "", first.SliceID, "rev")
		wantCode(t, err, flow.CodeConflict)
		_, err = h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectSlice, ID: first.SliceID}, flow.AskDecide, "again", "pat")
		wantCode(t, err, flow.CodeConflict)
		_, err = h.eng.ReviewRepliesPosted(ctx(), "runner", "", flow.ReviewRepliesRequest{SliceID: first.SliceID, RunID: first.RunID})
		wantCode(t, err, flow.CodeConflict)
		_, err = h.eng.SetMergeHold(ctx(), "github", "", first.SliceID, flow.MergeHold{})
		wantCode(t, err, flow.CodeConflict)
		h.eng.View(func(s *flow.State) {
			for _, ask := range s.Flags {
				if ask.Subject.ID == first.SliceID && !ask.Closed {
					t.Fatal(ask)
				}
			}
		})
		h.ok(h.eng.PRApproved(ctx(), "github", "", second.SliceID, "second", "rev"))
		if tier == 2 && h.item("I1").Status != flow.ItemReleasing {
			t.Fatal(h.item("I1"))
		}
		if tier == 1 && h.item("I1").Status != flow.ItemExecuting {
			t.Fatal(h.item("I1"))
		}
		done := h.ok(h.eng.PRMerged(ctx(), "github", "", second.SliceID, "rev"))
		if tier == 2 {
			done = h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
		}
		last := done.Events[len(done.Events)-1]
		var payload struct {
			DroppedSlices []string `json:"dropped_slices"`
		}
		if err := json.Unmarshal(last.Data, &payload); err != nil || !reflect.DeepEqual(payload.DroppedSlices, []string{first.SliceID}) {
			t.Fatal(last, err)
		}
		h.eng = h.reload()
		h.eng.View(func(s *flow.State) {
			if item := s.ItemView("I1"); item.Status != flow.ItemDone || !reflect.DeepEqual(item.DroppedSlices, payload.DroppedSlices) {
				t.Fatal(item)
			}
		})
		transitions, _ := h.eng.Transitions("default", 0, 100)
		if end := transitions[len(transitions)-1]; end.Transition != "done" || !reflect.DeepEqual(end.DroppedSlices, payload.DroppedSlices) {
			t.Fatal(end)
		}
	}
}

func TestDropSlicePreservesDependencyAndLiftsHold(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.planWith("I1", dependencySpecs(nil, []int{1}))
	h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.1", ""))
	if got := h.slice("I1.2").WaitsOn; !reflect.DeepEqual(got, []string{"I1.1"}) {
		t.Fatal(got)
	}
	_, err := h.eng.Claim(ctx(), "runner", "", "runner", "", "I1.2")
	wantCode(t, err, flow.CodeConflict)
	if !strings.Contains(err.Error(), "prerequisite was dropped; a person must decide") {
		t.Fatal(err)
	}
	_, err = h.eng.Claim(ctx(), "runner", "", "runner", "", "")
	wantCode(t, err, flow.CodeNoWork)
	h, hold := heldMergeFixture(t)
	h.ok(h.eng.SetMergeHold(ctx(), "github", "", "I3.1", hold))
	h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.1", ""))
	if mergeHoldView(h).MergeHold != nil {
		t.Fatal("dependent merge hold not lifted")
	}
	h, hold = heldMergeFixture(t)
	h.ok(h.eng.SetMergeHold(ctx(), "github", "", "I3.1", hold))
	h.ok(h.eng.DropSlice(ctx(), "pat", "", "I3.1", ""))
	if mergeHoldView(h).MergeHold != nil {
		t.Fatal("own merge hold not lifted")
	}
	seq := h.eng.LastSeq()
	_, err = h.eng.SetMergeHold(ctx(), "github", "", "I3.1", hold)
	wantCode(t, err, flow.CodeConflict)
	if h.eng.LastSeq() != seq {
		t.Fatal("refused hold appended events")
	}
}

func TestDropSliceReworkUncarriesCommands(t *testing.T) {
	h, sl, command := reviewCommandHarness(t)
	h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number))
	h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, command))
	h.ok(h.eng.ReviewRework(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "command", command.Author, []flow.ReviewComment{command.Entry()}))
	run := h.claim("runner")
	before := h.slice(sl.ID)
	if len(before.ReviewCommands) != 1 || before.ReviewCommands[0].CarriedBy != run.RunID {
		t.Fatal(before.ReviewCommands)
	}
	history := h.history(run.RunID)
	h.ok(h.eng.DropSlice(ctx(), "pat", "", sl.ID, ""))
	h.eng = h.reload()
	after := h.slice(sl.ID)
	if after.Rework || after.ReworkCycle || after.Resume != "" || after.ReworkReason != "" || len(after.ReviewCommands) != 1 || after.ReviewCommands[0].CarriedBy != "" || after.ReviewCommands[0].ForRework || !reflect.DeepEqual(history, h.history(run.RunID)) {
		t.Fatal(after, h.history(run.RunID))
	}
}

func TestDropSliceOtherLifecycleStates(t *testing.T) {
	for _, status := range []flow.SliceStatus{flow.SliceQueued, flow.SliceStalled, flow.SliceFlagged, flow.SliceSubmitted, flow.SlicePROpen} {
		t.Run(string(status), func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			if status != flow.SliceQueued {
				run := h.claim("runner")
				switch status {
				case flow.SliceStalled:
					h.ok(h.eng.ReleaseRun(ctx(), "runner", "", run.RunID))
				case flow.SliceFlagged:
					h.ok(h.eng.FlagRun(ctx(), "runner", "", run.RunID, flow.AskAnswer, "question", "pat"))
				case flow.SliceSubmitted, flow.SlicePROpen:
					h.ok(h.eng.Submit(ctx(), "runner", "", run.RunID, "topic"))
					if status == flow.SlicePROpen {
						h.ok(h.eng.PROpened(ctx(), "github", "", run.SliceID, "acme/app", 1, "head"))
					}
				}
			}
			if h.slice("I1.1").Status != status {
				t.Fatal(h.slice("I1.1"))
			}
			result := h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.1", ""))
			if status == flow.SliceSubmitted {
				if !reflect.DeepEqual(result.Notes, []string{flow.SubmittedWithoutPRWarning("I1.1", "topic")}) {
					t.Fatal(result)
				}
			} else if status != flow.SlicePROpen && len(result.Notes) != 0 {
				t.Fatal("non-submitted slice returned a branch warning", result)
			}
			sl := h.slice("I1.1")
			if sl.Status != flow.SliceDropped || sl.HoldsExecute || sl.HoldsReview || sl.Front || !sl.StalledAt.IsZero() || sl.Resume != "" || sl.DroppedReason != "" {
				t.Fatal(sl)
			}
		})
	}
}

func TestDropSliceParentReleaseRefill(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Release = 1 })
	h.backlog(3)
	for _, item := range []string{"I1", "I2", "I3"} {
		h.approvedItemAt(item, 1, 2)
		h.claimAndApprove()
	}
	if h.item("I1").Status != flow.ItemReleasing || h.item("I2").Status != flow.ItemAwaitingRelease || h.item("I3").Status != flow.ItemAwaitingRelease {
		t.Fatal("expected held and waiting release slots")
	}
	result := h.ok(h.eng.DropSlice(ctx(), "pat", "", "I3.1", ""))
	wantEventTypes(t, result, flow.EvSliceDropped, flow.EvItemDropped)
	if h.usage().Release != 1 || h.item("I2").Status != flow.ItemAwaitingRelease {
		t.Fatal("dropping an item without a release slot refilled capacity")
	}
	h.ok(h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskDecide, "question", "pat"))
	result = h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.1", ""))
	wantEventTypes(t, result, flow.EvSliceDropped, flow.EvFlagResolved, flow.EvItemDropped, flow.EvReleaseSlotTaken)
	if h.usage().Release != 1 || h.item("I2").Status != flow.ItemReleasing || h.item("I1").HoldsRelease {
		t.Fatal("dropping an item holding a release slot did not refill capacity")
	}
	transitions, _ := h.eng.Transitions("default", 0, 100)
	var sliceDrop, itemDrop bool
	for _, tr := range transitions {
		if tr.ItemID != "I1" {
			continue
		}
		if tr.SliceID == "I1.1" && tr.Transition == flow.TransitionSliceDropped {
			sliceDrop = true
		}
		if tr.SliceID == "" && tr.Transition == "dropped" {
			itemDrop = true
		}
	}
	if !sliceDrop || !itemDrop {
		t.Fatal("missing distinct drop transitions")
	}
}

func TestDropSliceAwaitsReleaseWithoutReviewReservation(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Release = 1 })
	h.backlog(2)
	h.approvedItemAt("I1", 1, 2)
	h.claimAndApprove()
	h.approvedItemAt("I2", 2, 2)
	approved := h.claimAndApprove()
	remaining := h.claim("runner")
	h.toReview(remaining.SliceID)
	h.ok(h.eng.DropSlice(ctx(), "pat", "", remaining.SliceID, ""))
	if h.item("I2").Status != flow.ItemAwaitingRelease || h.slice(approved).HoldsReview || h.slice(remaining.SliceID).HoldsReview || h.usage().Release != 1 {
		t.Fatal("drop changed review reservations or release capacity")
	}
}

func TestDropSliceClosesParentRuns(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItemAt("I1", 1, 2)
	h.claimAndApprove()
	plan, release := "R2", "R3"
	claimData := func(run string) json.RawMessage {
		data, err := json.Marshal(map[string]any{"run_id": run, "item_id": "I1", "runner_id": "runner", "lease_until": h.clock.Now().Add(h.cfg.Lease)})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	_, err := h.store.Append(ctx(), []flow.Event{
		{ID: "fixture-plan-started", Type: flow.EvPlanStarted, At: h.clock.Now(), Data: json.RawMessage(`{"item_id":"I1"}`)},
		{ID: "fixture-release-slot-taken", Type: flow.EvReleaseSlotTaken, At: h.clock.Now(), Data: json.RawMessage(`{"item_id":"I1"}`)},
		{ID: "fixture-plan-claimed", Type: flow.EvPlanClaimed, At: h.clock.Now(), Data: claimData(plan)},
		{ID: "fixture-release-claimed", Type: flow.EvReleaseClaimed, At: h.clock.Now(), Data: claimData(release)},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.eng = h.reload()
	result := h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.1", ""))
	wantEventTypes(t, result, flow.EvSliceDropped, flow.EvRunClosed, flow.EvRunClosed, flow.EvItemDropped)
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		it := s.Items["I1"]
		if it.PlanRunID != "" || it.ReleaseRunID != "" || it.HoldsPlan || it.HoldsRelease || !s.Runs[plan].Closed || !s.Runs[release].Closed {
			t.Fatal(it)
		}
	})
}

func TestDropSliceLastBlocker(t *testing.T) {
	for _, tier := range []int{1, 2} {
		for _, merged := range []bool{false, true} {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItemAt("I1", 2, tier)
			id := h.claimAndApprove()
			if merged {
				h.ok(h.eng.PRMerged(ctx(), "github", "", id, "rev"))
			}
			if h.item("I1").Status != flow.ItemExecuting {
				t.Fatal(h.item("I1"))
			}
			h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.2", ""))
			switch {
			case tier == 1 && merged:
				if h.item("I1").Status != flow.ItemDone {
					t.Fatal(h.item("I1"))
				}
			case tier == 1:
				if h.item("I1").Status != flow.ItemExecuting {
					t.Fatal(h.item("I1"))
				}
				h.ok(h.eng.PRMerged(ctx(), "github", "", id, "rev"))
			case tier == 2:
				if h.item("I1").Status != flow.ItemReleasing {
					t.Fatal(h.item("I1"))
				}
				if !merged {
					_, err := h.eng.ReleaseDone(ctx(), "pat", "", "I1")
					wantCode(t, err, flow.CodeConflict)
					h.ok(h.eng.PRMerged(ctx(), "github", "", id, "rev"))
				}
				claim, ok := flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "runner", Item: "I1"})))
				if !ok {
					t.Fatal("no release claim")
				}
				h.ok(h.eng.ReportRelease(ctx(), "runner", "", claim.RunID, released))
				h.ok(h.eng.ResolveFlag(ctx(), "pat", "", h.item("I1").ReleaseSignoff, flow.SignoffAnswer))
			}
			if h.item("I1").Status != flow.ItemDone {
				t.Fatal(h.item("I1"))
			}
		}
	}
}

func TestDropSliceAfterItemAndAmendHold(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1, 2)
	items[1].After = []string{"ACME-1"}
	h.intake(items...)
	h.approvedItem("I1", 1)
	h.approvedItem("I2", 1)
	_, err := h.eng.Claim(ctx(), "runner", "", "runner", "", "I2.1")
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.1", ""))
	h.ok(h.eng.Claim(ctx(), "runner", "", "runner", "", "I2.1"))
	h = amendHarness(t, false, true)
	_, err = h.eng.DropSlice(ctx(), "pat", "", "I1.1", "")
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.2", ""))
	if !h.slice("I1.1").AmendHold {
		t.Fatal("unaffected drop cleared amend hold")
	}
}

func TestDropSliceAdoptedPR(t *testing.T) {
	h := newHarness(t, nil)
	req := adoption()
	h.ok(h.eng.AdoptPR(ctx(), "github", "", req))
	h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.1", ""))
	result := h.ok(h.eng.AdoptPR(ctx(), "github", "", req))
	if len(result.Events) != 0 {
		t.Fatal("dropped PR was re-adopted", result)
	}
	req.Number++
	h.ok(h.eng.AdoptPR(ctx(), "github", "", req))
	if h.slice("I2.1").Branch != req.Branch {
		t.Fatal("branch cannot be reused")
	}
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", "I2.1", req.HeadSHA, true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "", "I2.1"))
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I2.1", "pat"))
	_, err := h.eng.DropSlice(ctx(), "pat", "", "I2.1", "")
	wantCode(t, err, flow.CodeConflict)
}

func TestDropSliceRetainedPRResultAndMergeObservation(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("runner")
	h.toReview(claim.SliceID)
	sl := h.slice(claim.SliceID)
	result := h.ok(h.eng.DropSlice(ctx(), "pat", "drop-with-pr", sl.ID, "Refile"))
	if len(result.Notes) != 1 || !strings.Contains(result.Notes[0], sl.PR.Repo+"#") || !strings.Contains(result.Notes[0], "recorded as open") || !strings.Contains(result.Notes[0], "can still be merged") {
		t.Fatal(result)
	}
	h.eng = h.reload()
	retry := h.ok(h.eng.DropSlice(ctx(), "pat", "drop-with-pr", sl.ID, "Refile"))
	if !retry.Duplicate || !reflect.DeepEqual(result.Notes, retry.Notes) {
		t.Fatal(retry)
	}
	req := flow.DroppedPRObservation{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number}
	seq := h.eng.LastSeq()
	for _, actor := range []string{"pat", "outsider", ""} {
		_, err := h.eng.DroppedPRMerged(ctx(), actor, flow.DroppedPRMergedID(req), req)
		wantCode(t, err, flow.CodeForbidden)
	}
	wrong := req
	wrong.Number++
	_, err := h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(wrong), wrong)
	wantCode(t, err, flow.CodeConflict)
	if h.eng.LastSeq() != seq {
		t.Fatal("refused observation wrote events")
	}
	observed := h.ok(h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(req), req))
	wantEventTypes(t, observed, flow.EvFlagRaised)
	var flag flow.Flag
	h.eng.View(func(s *flow.State) {
		for _, f := range s.Flags {
			if !f.Closed {
				flag = *f
			}
		}
	})
	if flag.Subject != (flow.Subject{Kind: flow.SubjectItem, ID: "I1"}) || !strings.Contains(flag.Question, sl.ID) || !strings.Contains(flag.Question, sl.PR.Repo+"#") || flag.Owner != "pat" {
		t.Fatal(flag)
	}
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", flag.ID, "Reconciled"))
	h.eng = h.reload()
	seq = h.eng.LastSeq()
	retry = h.ok(h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(req), req))
	if !retry.Duplicate || h.eng.LastSeq() != seq || h.slice(sl.ID).Status != flow.SliceDropped || h.item("I1").Status != flow.ItemDropped {
		t.Fatal(retry, h.item("I1"))
	}
}

func TestDropSliceSubmittedWithoutPR(t *testing.T) {
	if warning := flow.SubmittedWithoutPRWarning("I1.1", ""); warning != "" {
		t.Fatal(warning)
	}
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("runner")
	branch := "example/submitted"
	h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, branch))
	status := flow.SliceSubmitted
	pre := flow.SliceDropPreconditions{ExpectedStatus: &status}
	result := h.ok(h.eng.DropSliceExpected(ctx(), "pat", "drop-submitted", claim.SliceID, "Refile", pre))
	if len(result.Notes) != 1 || !strings.Contains(result.Notes[0], claim.SliceID) || !strings.Contains(result.Notes[0], branch) || !strings.Contains(result.Notes[0], "any PR opened from it is not tracked") || !strings.Contains(result.Notes[0], "Inspect GitHub") {
		t.Fatal(result)
	}
	if !strings.Contains(string(result.Events[0].Data), `"submitted_branch":"example/submitted"`) {
		t.Fatal(result.Events)
	}
	h.eng = h.reload()
	seq := h.eng.LastSeq()
	retry := h.ok(h.eng.DropSliceExpected(ctx(), "pat", "drop-submitted", claim.SliceID, "Refile", pre))
	if !retry.Duplicate || !reflect.DeepEqual(result.Events, retry.Events) || !reflect.DeepEqual(result.Notes, retry.Notes) || h.eng.LastSeq() != seq {
		t.Fatal(retry)
	}
	_, err := h.eng.DropSliceExpected(ctx(), "pat", "drop-submitted", claim.SliceID, "Changed", pre)
	wantCode(t, err, flow.CodeConflict)
}

func TestDropSliceSubmittedWithoutBranch(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("runner")
	// Historical submission events may omit the branch.
	data, err := json.Marshal(map[string]string{"run_id": claim.RunID, "reason": flow.CloseSubmitted})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.store.Append(ctx(), []flow.Event{{ID: "fixture-submitted-without-branch", Type: flow.EvRunClosed, At: h.clock.Now(), Actor: "runner", Data: data}})
	if err != nil {
		t.Fatal(err)
	}
	h.eng = h.reload()
	if sl := h.slice(claim.SliceID); sl.Status != flow.SliceSubmitted || sl.Branch != "" || sl.PR != nil {
		t.Fatal(sl)
	}
	result := h.ok(h.eng.DropSlice(ctx(), "pat", "drop-without-branch", claim.SliceID, "Refile"))
	if len(result.Notes) != 0 || strings.Contains(string(result.Events[0].Data), `"submitted_branch"`) {
		t.Fatal("missing branch must not produce a branch warning", result)
	}
	h.eng = h.reload()
	seq := h.eng.LastSeq()
	retry := h.ok(h.eng.DropSlice(ctx(), "pat", "drop-without-branch", claim.SliceID, "Refile"))
	if !retry.Duplicate || len(retry.Notes) != 0 || !reflect.DeepEqual(result.Events, retry.Events) || h.eng.LastSeq() != seq {
		t.Fatal(retry)
	}
}

func observeDroppedPR(h *harness, sliceID string) string {
	h.t.Helper()
	result := h.ok(h.eng.Claim(ctx(), "runner", "", "runner", "", sliceID))
	claim, ok := flow.ClaimFrom(result)
	if !ok {
		h.t.Fatal(result)
	}
	h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "example/dropped"))
	req := flow.DroppedPRObservation{SliceID: sliceID, Repo: h.slice(sliceID).Repo, Number: 42}
	h.ok(h.eng.PROpened(ctx(), "github", "", sliceID, req.Repo, req.Number, "sha-dropped"))
	h.ok(h.eng.DropSlice(ctx(), "pat", "", sliceID, "Refile"))
	h.ok(h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(req), req))
	h.eng = h.reload()
	var id string
	h.eng.View(func(s *flow.State) {
		for _, flag := range s.Flags {
			if flag.DroppedPR != nil && *flag.DroppedPR == req {
				id = flag.ID
			}
		}
	})
	if id == "" {
		h.t.Fatal("missing dropped PR flag")
	}
	return id
}

func seedDroppedPRFlag(h *harness) string {
	h.t.Helper()
	const id = "F100"
	_, err := h.store.Append(ctx(), []flow.Event{{ID: "fixture-dropped-pr", Type: flow.EvFlagRaised, At: h.clock.Now(), Actor: "github", Data: json.RawMessage(`{"flag_id":"F100","subject":{"kind":"item","id":"I1"},"ask":"decide","question":"Reconcile merged PR","owner":"pat","dropped_pr":{"slice_id":"I1.99","repo":"acme/app","number":42}}`)}})
	if err != nil {
		h.t.Fatal(err)
	}
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		flag := s.Flags[id]
		view := s.FlagView(flag)
		want := flow.DroppedPRObservation{SliceID: "I1.99", Repo: "acme/app", Number: 42}
		if view.DroppedPR == nil || *view.DroppedPR != want {
			h.t.Fatal(view)
		}
		view.DroppedPR.Number++
		if flag.DroppedPR.Number != 42 {
			h.t.Fatal("flag view aliases state")
		}
	})
	return id
}

func assertDroppedPRFlagOpen(h *harness, id string) {
	h.t.Helper()
	h.eng.View(func(s *flow.State) {
		flag := s.Flags[id]
		if flag == nil || flag.DroppedPR == nil || flag.Closed || flag.Answer != "" || flag.AnsweredBy != "" {
			h.t.Fatal("dropped PR flag must await a person's answer", flag)
		}
	})
}

func resolveDroppedPRFlag(h *harness, id string) {
	h.t.Helper()
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", id, "Reconciled"))
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		flag := s.Flags[id]
		if !flag.Closed || flag.Answer != "Reconciled" || flag.AnsweredBy != "pat" || !flag.AnsweredAt.Equal(h.clock.Now()) {
			h.t.Fatal("person's answer did not survive replay", flag)
		}
	})
}

func TestDroppedPRReleaseHold(t *testing.T) {
	for _, item := range []string{"", "I1"} {
		h := newHarness(t, nil)
		h.backlog(1)
		h.approvedItemAt("I1", 2, 2)
		flag := observeDroppedPR(h, "I1.2")
		h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
		req := flow.ReleaseClaimRequest{Runner: "runner", Item: item}
		seq := h.eng.LastSeq()
		_, err := h.eng.ClaimRelease(ctx(), "pat", "", req)
		code := flow.CodeNoWork
		if item != "" {
			code = flow.CodeConflict
		}
		wantCode(t, err, code)
		if h.eng.LastSeq() != seq || h.item("I1").ReleaseRunID != "" {
			t.Fatal("refused release claim allocated a run or appended events")
		}
		assertDroppedPRFlagOpen(h, flag)
		resolveDroppedPRFlag(h, flag)
		claim, ok := flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(ctx(), "pat", "", req)))
		if !ok || claim.ItemID != "I1" {
			t.Fatal(claim)
		}
	}
}

func TestDroppedPRAmendHold(t *testing.T) {
	for _, test := range []struct {
		name string
		item string
		code flow.ErrorCode
	}{
		{name: "anonymous", code: flow.CodeNoWork},
		{name: "explicit", item: "I1", code: flow.CodeConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
			h.ok(h.eng.ProposePlanWithDecisions(ctx(), "planner", "", "I1", amendSpecs, exampleDecisions(), ""))
			revision := h.item("I1").ProposalRevision
			h.ok(h.eng.ApprovePlanDecisions(ctx(), "pat", "", "I1", nil, &revision, nil))
			flag := observeDroppedPR(h, "I1.2")
			decideAmend(h, "", 2, "JSON")
			if it := h.item("I1"); it.Amend == nil || it.Amend.Phase != "queued" {
				t.Fatal(it)
			}
			seq := h.eng.LastSeq()
			_, err := h.eng.ClaimPlan(ctx(), "planner", "", "runner", "", test.item)
			wantCode(t, err, test.code)
			if h.eng.LastSeq() != seq || h.item("I1").PlanRunID != "" || h.item("I1").HoldsPlan {
				t.Fatal("refused amend claim allocated a run, slot or appended events")
			}
			assertDroppedPRFlagOpen(h, flag)
			resolveDroppedPRFlag(h, flag)
			claim, _ := claimAmend(h, "planner", "", test.item)
			if history := handoffRun(h, claim.RunID).PlanHistory; history.Reason != "amend" {
				t.Fatal(history)
			}
		})
	}
}

func TestDroppedPRSurvivesBulkClosure(t *testing.T) {
	for _, action := range []string{"release", "park", "send-back"} {
		t.Run(action, func(t *testing.T) {
			var h *harness
			var timedRun flow.PlanClaim
			if action == "release" {
				h = newHarness(t, nil)
				h.readyRelease(2)
				result := h.ok(h.eng.ClaimRelease(ctx(), "pat", "", flow.ReleaseClaimRequest{Runner: "runner", Item: "I1"}))
				flag := seedDroppedPRFlag(h)
				seq := h.eng.LastSeq()
				_, err := h.eng.ResolveFlagAsOwner(amendToken(h, result), "pat", "", flag, "Reconciled", "pat")
				wantCode(t, err, flow.CodeForbidden)
				if h.eng.LastSeq() != seq {
					t.Fatal("run token wrote events")
				}
			} else {
				h = amendHarness(t, false, false)
				decideAmend(h, "", 2, "JSON")
				if action == "park" {
					timedRun, _ = claimAmend(h, "planner", "", "I1")
					h.ok(h.eng.FlagRun(ctx(), "planner", "", timedRun.RunID, flow.AskAnswer, "Which format?", "pat"))
				}
				seedDroppedPRFlag(h)
			}
			h.ok(h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskDecide, "Ordinary ask", "pat"))
			switch action {
			case "release":
				h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
			case "park":
				h.clock.advance(h.cfg.AskTimeout)
				h.ok(h.eng.Tick(ctx()))
				if it := h.item("I1"); it.HoldsPlan || it.Amend == nil || !it.Amend.Front {
					t.Fatal(it)
				}
				h.ok(h.eng.Tick(ctx()))
			case "send-back":
				h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "Refine plan"))
			}
			h.eng = h.reload()
			it := h.item("I1")
			switch action {
			case "release":
				if it.Status != flow.ItemDone || it.HoldsRelease || it.ReleaseRunID != "" {
					t.Fatal(it)
				}
			case "park":
				if it.Status != flow.ItemExecuting || it.HoldsPlan || it.PlanRunID != "" || it.Amend == nil || it.Amend.Phase != "queued" || !it.Amend.Front || !h.slice("I1.1").AmendHold {
					t.Fatal(it)
				}
			case "send-back":
				if it.Status != flow.ItemPlanning || it.Amend != nil || it.PlanRunID != "" || len(it.Slices) != 0 {
					t.Fatal(it)
				}
			}
			if timedRun.RunID != "" {
				h.eng.View(func(s *flow.State) {
					if !s.Runs[timedRun.RunID].Closed {
						t.Fatal("amend run remains open")
					}
				})
			}
			assertDroppedPRFlagOpen(h, "F100")
			h.eng.View(func(s *flow.State) {
				for _, flag := range s.Flags {
					if flag.DroppedPR == nil && !flag.Closed {
						t.Fatal(flag)
					}
				}
			})
			resolveDroppedPRFlag(h, "F100")
		})
	}
}

func TestDroppedPRObservationRefusesActiveArchivedAndRunToken(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("example", flow.PartialLimits{})
	h.backlogIn("example", "EX-1")
	h.approvedItem("I1", 1)
	claim := h.claimIn("example")
	h.toReview(claim.SliceID)
	sl := h.slice(claim.SliceID)
	req := flow.DroppedPRObservation{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number}
	seq := h.eng.LastSeq()
	_, err := h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(req), req)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.DroppedPRMerged(flow.WithRunGrant(ctx(), flow.RunGrant{}), "github", flow.DroppedPRMergedID(req), req)
	wantCode(t, err, flow.CodeForbidden)
	if h.eng.LastSeq() != seq {
		t.Fatal("refusal wrote events")
	}
	h.ok(h.eng.DropSlice(ctx(), "pat", "", sl.ID, ""))
	h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "", "example"))
	seq = h.eng.LastSeq()
	_, err = h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(req), req)
	wantCode(t, err, flow.CodeConflict)
	if h.eng.LastSeq() != seq {
		t.Fatal("archived observation wrote events")
	}
}

func TestDroppedPRMergeCrossActorReplay(t *testing.T) {
	for _, first := range []string{"github", "operator"} {
		t.Run(first, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			claim := h.claim("runner")
			h.toReview(claim.SliceID)
			sl := h.slice(claim.SliceID)
			h.ok(h.eng.DropSlice(ctx(), "pat", "", sl.ID, ""))
			req := flow.DroppedPRObservation{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number}
			key := flow.DroppedPRMergedID(req)
			original := h.ok(h.eng.DroppedPRMerged(ctx(), first, key, req))
			h.eng = h.reload()
			seq := h.eng.LastSeq()
			for _, actor := range []string{"github", "operator"} {
				result := h.ok(h.eng.DroppedPRMerged(ctx(), actor, key, req))
				if !result.Duplicate || !reflect.DeepEqual(result.Events, original.Events) || h.eng.LastSeq() != seq {
					t.Fatal(result)
				}
			}
			for _, actor := range []string{"pat", "outsider", ""} {
				_, err := h.eng.DroppedPRMerged(ctx(), actor, key, req)
				wantCode(t, err, flow.CodeForbidden)
			}
			wrong := req
			wrong.Number++
			_, err := h.eng.DroppedPRMerged(ctx(), "operator", key, wrong)
			wantCode(t, err, flow.CodeConflict)
			if h.eng.LastSeq() != seq {
				t.Fatal("replay wrote events")
			}
			h.eng.View(func(s *flow.State) {
				observed := s.Slices[sl.ID].DroppedPRMerged
				if observed == nil || *observed != req {
					t.Fatal(observed)
				}
				for _, flag := range s.Flags {
					if flag.DroppedPR == nil {
						continue
					}
					if *flag.DroppedPR != req || flag.DroppedPR == observed {
						t.Fatal("flag and slice observations must have independent storage", flag)
					}
					view := s.FlagView(flag)
					view.DroppedPR.Number++
					if *flag.DroppedPR != req || *observed != req {
						t.Fatal("flag view mutated stored observation", flag, observed)
					}
				}
			})
			var view flow.Slice
			h.eng.View(func(s *flow.State) { view = s.SliceView(sl.ID) })
			view.DroppedPRMerged.Number++
			if current := h.slice(sl.ID); *current.DroppedPRMerged != req {
				t.Fatal("slice view mutated stored observation", current)
			}
			h.cfg.CriteriaSyncActor = "poller"
			h.eng = h.reload()
			changed := h.ok(h.eng.DroppedPRMerged(ctx(), "poller", key, req))
			if !changed.Duplicate || h.eng.LastSeq() != seq {
				t.Fatal(changed)
			}
			_, err = h.eng.DroppedPRMerged(ctx(), "github", key, req)
			wantCode(t, err, flow.CodeForbidden)

		})
	}
}

func TestDroppedPRMergeOwnerlessRecovery(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 2)
	claim := h.claim("runner")
	h.toReview(claim.SliceID)
	sl := h.slice(claim.SliceID)
	h.ok(h.eng.DropSlice(ctx(), "pat", "", sl.ID, ""))
	h.eng.View(func(s *flow.State) { s.Items["I1"].Owner = "" })
	req := flow.DroppedPRObservation{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number}
	seq := h.eng.LastSeq()
	result, err := h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(req), req)
	wantCode(t, err, flow.CodeConflict)
	if len(result.Events) != 0 || h.eng.LastSeq() != seq || !strings.Contains(err.Error(), "item I1 has no owner") || !strings.Contains(err.Error(), sl.PR.Repo+"#") {
		t.Fatal(result, err)
	}
	h.eng.View(func(s *flow.State) {
		if s.Slices[sl.ID].DroppedPRMerged != nil {
			t.Fatal("failed observation marked merged")
		}
	})
	h.ok(h.eng.SetOwner(ctx(), "operator", "", "I1", "sam"))
	result = h.ok(h.eng.DroppedPRMerged(ctx(), "github", flow.DroppedPRMergedID(req), req))
	wantEventTypes(t, result, flow.EvFlagRaised)
	h.eng.View(func(s *flow.State) {
		for _, f := range s.Flags {
			if !f.Closed && f.Subject == (flow.Subject{Kind: flow.SubjectItem, ID: "I1"}) && f.Owner != "sam" {
				t.Fatal(f)
			}
		}
	})
}
