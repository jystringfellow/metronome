package flow_test

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func recordedHoldFixture(t *testing.T) (*harness, flow.RecordReviewHoldRequest) {
	t.Helper()
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("example")
	h.ok(h.eng.Submit(ctx(), "example", "", claim.RunID, "metronome/I1.1"))
	h.ok(h.eng.PROpened(ctx(), "github", "", claim.SliceID, "acme/app", 7, "head-a"))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", claim.SliceID, "head-a", true))
	h.ok(h.eng.HoldReviewCommands(ctx(), "github", "", claim.SliceID, "acme/app", 7))
	return h, flow.RecordReviewHoldRequest{
		ReviewHoldTarget: flow.ReviewHoldTarget{SliceID: claim.SliceID, Repo: "acme/app", Number: 7, Head: "head-a"},
		ActivityHead:     "head-a", Kind: "threads", Reason: flow.ReviewThreadsReason,
		Threads: []flow.HeldThread{{ID: "T2", Path: "app.go", Line: 13}, {ID: "T1", Path: "app.go", Line: 12}},
	}
}

func TestRecordedReviewHoldReplayClockAndFences(t *testing.T) {
	h, req := recordedHoldFixture(t)
	id := req.SliceID
	marshalSlice := func() []byte {
		t.Helper()
		data, err := json.Marshal(h.slice(id))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	replay := func() []byte {
		t.Helper()
		live := marshalSlice()
		h.eng = h.reload()
		if got := marshalSlice(); !bytes.Equal(live, got) {
			t.Fatalf("live: %s\nreplay: %s", live, got)
		}
		return live
	}
	legacy := replay()
	if bytes.Contains(legacy, []byte(`"review_hold"`)) || bytes.Contains(legacy, []byte(`"review_hold_gen"`)) || !h.slice(id).CommandTracking.Held {
		t.Fatalf("legacy slice: %s", legacy)
	}
	version := h.slice(id).Version
	for _, field := range []string{"head", "repo", "number", "gen", "activity"} {
		bad := req
		switch field {
		case "head":
			bad.Head = "old"
		case "repo":
			bad.Repo = "acme/other"
		case "number":
			bad.Number++
		case "gen":
			bad.Gen++
		case "activity":
			bad.ActivityHead = ""
		}
		_, err := h.eng.RecordReviewHold(ctx(), "github", "", bad)
		wantCode(t, err, flow.CodeConflict)
	}
	start := h.clock.Now()
	invalid := req
	invalid.Reason = "arbitrary thread hold reason"
	_, invalidErr := h.eng.RecordReviewHold(ctx(), "github", "", invalid)
	wantCode(t, invalidErr, flow.CodeInvalid)
	h.ok(h.eng.RecordReviewHold(ctx(), "github", req.RequestID(), req))
	reordered := req
	reordered.Threads = slices.Clone(req.Threads)
	slices.Reverse(reordered.Threads)
	if req.RequestID() != reordered.RequestID() || !h.ok(h.eng.RecordReviewHold(ctx(), "github", reordered.RequestID(), reordered)).Duplicate {
		t.Fatal("reordered retry is not idempotent")
	}
	if first := h.slice(id); first.ReviewHoldGen != 1 || first.Version != version || !first.ReviewHold.Since.Equal(start) ||
		!first.ReviewHold.ThreadsSince.Equal(start) || first.ReviewHold.Threads[0].ID != "T1" {
		t.Fatal(first, first.ReviewHold)
	}
	zero := 0
	_, err := h.eng.ReadyForReviewFenced(ctx(), "github", "", id, req.Repo, req.Number, req.Head, &zero)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.RecordReviewHold(ctx(), "github", "", req)
	wantCode(t, err, flow.CodeConflict)
	req.Gen = 1
	if out := h.ok(h.eng.RecordReviewHold(ctx(), "github", "", req)); len(out.Events) != 0 {
		t.Fatal(out)
	}
	h.clock.advance(time.Minute)
	req.Threads = []flow.HeldThread{{ID: "T3"}}
	h.ok(h.eng.RecordReviewHold(ctx(), "github", "", req))
	if updated := h.slice(id).ReviewHold; !updated.Since.Equal(start) || !updated.ThreadsSince.Equal(h.clock.Now()) {
		t.Fatal(updated)
	}
	replay()
	clear := flow.ClearReviewHoldRequest{ReviewHoldTarget: req.ReviewHoldTarget, ObservedState: "closed", Reason: "PR closed"}
	_, err = h.eng.ClearReviewHold(ctx(), "github", "", clear)
	wantCode(t, err, flow.CodeConflict)
	clear.Gen = 2
	h.ok(h.eng.ClearReviewHold(ctx(), "github", "", clear))
	if out := h.ok(h.eng.ClearReviewHold(ctx(), "github", "", clear)); len(out.Events) != 0 {
		t.Fatal(out)
	}
	replay()
	if sl := h.slice(id); sl.ReviewHold != nil || sl.ReviewHoldGen != 3 || sl.Version != version || sl.Status != flow.SlicePROpen || !sl.HoldsExecute {
		t.Fatal(sl)
	}
}

func TestRecordedReviewHoldEndsOnLifecycle(t *testing.T) {
	for _, scenario := range []struct {
		name string
		end  func(*harness, string)
	}{
		{"new head", func(h *harness, id string) { h.ok(h.eng.PROpened(ctx(), "github", "", id, "acme/app", 7, "head-b")) }},
		{"new PR", func(h *harness, id string) { h.ok(h.eng.PROpened(ctx(), "github", "", id, "acme/app", 8, "head-a")) }},
		{"failed checks", func(h *harness, id string) { h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, "head-a", false)) }},
		{"manual entry", func(h *harness, id string) {
			out := h.ok(h.eng.ReadyForReview(ctx(), "operator", "", id))
			if len(out.Events) != 1 || out.Events[0].Type != flow.EvPRReadyForReview {
				h.t.Fatal(out)
			}
		}},
		{"rework", func(h *harness, id string) {
			h.ok(h.eng.PRRework(ctx(), "github", "", id, "head-a", flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
		}},
		{"merge", func(h *harness, id string) { h.ok(h.eng.PRMerged(ctx(), "github", "", id, "merger")) }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			h, req := recordedHoldFixture(t)
			h.ok(h.eng.RecordReviewHold(ctx(), "github", "", req))
			scenario.end(h, req.SliceID)
			for round := 0; round < 2; round++ {
				if sl := h.slice(req.SliceID); sl.ReviewHold != nil || sl.ReviewHoldGen != 2 {
					t.Fatal(sl, sl.ReviewHold)
				}
				h.eng = h.reload()
			}
		})
	}
}

func TestRecordedReviewHoldEndsOnSliceParked(t *testing.T) {
	state := flow.NewState()
	sl := &flow.Slice{ID: "I1.1", Status: flow.SlicePROpen, HoldsExecute: true, Version: 3,
		PR: &flow.PR{Repo: "acme/app", Number: 7, HeadSHA: "head-a"}, ReviewHoldGen: 4,
		ReviewHold: &flow.ReviewHold{Repo: "acme/app", Number: 7, Head: "head-a"}}
	state.Slices[sl.ID] = sl
	if err := state.Apply(flow.Event{Type: flow.EvSliceParked, Data: json.RawMessage(`{"slice_id":"I1.1"}`)}); err != nil {
		t.Fatal(err)
	}
	if sl.ReviewHold != nil || sl.ReviewHoldGen != 5 || sl.Status != flow.SliceQueued || sl.HoldsExecute || sl.Version != 4 {
		t.Fatal(sl)
	}
}

func TestReadyForReviewAtBindsPRAndHead(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("example")
	id := claim.SliceID
	h.ok(h.eng.Submit(ctx(), "example", "", claim.RunID, "metronome/I1.1"))
	h.ok(h.eng.PROpened(ctx(), "github", "", id, "acme/app", 7, "head-a"))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, "head-a", true))
	if sl := h.slice(id); !sl.PR.ReadySince.IsZero() {
		t.Fatal(sl.PR)
	}
	for _, mismatch := range []struct {
		repo   string
		number int
		head   string
	}{{"acme/other", 7, "head-a"}, {"acme/app", 8, "head-a"}, {"acme/app", 7, "head-b"}} {
		result, err := h.eng.ReadyForReviewAt(ctx(), "github", "", id, mismatch.repo, mismatch.number, mismatch.head)
		if flow.CodeOf(err) != flow.CodeConflict || len(result.Events) != 0 {
			t.Fatal(result, err)
		}
	}
	h.ok(h.eng.ReadyForReview(ctx(), "operator", "", id))
	if sl := h.slice(id); sl.Status != flow.SliceInReview || sl.CommandTracking != nil {
		t.Fatal(sl)
	}
}

func replyAskFixture(t *testing.T) (*harness, flow.RecordReviewHoldRequest, flow.Flag) {
	t.Helper()
	h, req := recordedHoldFixture(t)
	h.ok(h.eng.RecordReviewHold(ctx(), "github", req.RequestID(), req))
	h.clock.advance(30 * time.Minute)
	req.Gen++
	ask := flow.HoldAskRequest{ReviewHoldTarget: req.ReviewHoldTarget}
	wantEventTypes(t, h.ok(h.eng.HoldAskNeeded(ctx(), "github", ask.RequestID(), ask)), flow.EvFlagRaised)
	var flag flow.Flag
	h.eng.View(func(state *flow.State) {
		asks := state.SliceView(req.SliceID).ReplyAsks
		if len(asks) != 1 {
			t.Fatal(asks)
		}
		flag = asks[0]
	})
	return h, req, flag
}

func assertReplyClosed(t *testing.T, out flow.Result, id, reason string) {
	t.Helper()
	var count int
	for _, event := range out.Events {
		if event.Type != flow.EvFlagResolved {
			continue
		}
		var data struct {
			ID         string `json:"flag_id"`
			Answer     string `json:"answer"`
			Resolution string `json:"resolution"`
		}
		if err := json.Unmarshal(event.Data, &data); err != nil || data.ID != id || data.Answer != reason || data.Resolution != "closed_without_answer" {
			t.Fatal(event, data, err)
		}
		count++
	}
	if count != 1 {
		t.Fatal(out)
	}
}

func TestReplyAskClosesInHoldEndingCommand(t *testing.T) {
	type command func(*harness, flow.RecordReviewHoldRequest) flow.Result
	for _, scenario := range []struct {
		name, reason string
		end          command
	}{
		{"new head", "PR head changed", func(h *harness, req flow.RecordReviewHoldRequest) flow.Result {
			return h.ok(h.eng.PROpened(ctx(), "github", "end", req.SliceID, req.Repo, req.Number, "head-b"))
		}},
		{"replacement", "PR replaced", func(h *harness, req flow.RecordReviewHoldRequest) flow.Result {
			return h.ok(h.eng.PROpened(ctx(), "github", "end", req.SliceID, req.Repo, req.Number+1, req.Head))
		}},
		{"checks reset", "PR checks reset", func(h *harness, req flow.RecordReviewHoldRequest) flow.Result {
			return h.ok(h.eng.PROpened(ctx(), "github", "end", req.SliceID, req.Repo, req.Number, req.Head))
		}},
		{"failed checks", "PR checks failed", func(h *harness, req flow.RecordReviewHoldRequest) flow.Result {
			return h.ok(h.eng.ChecksCompleted(ctx(), "github", "end", req.SliceID, req.Head, false))
		}},
		{"merged", "PR merged", func(h *harness, req flow.RecordReviewHoldRequest) flow.Result {
			return h.ok(h.eng.PRMerged(ctx(), "github", "end", req.SliceID, "merger"))
		}},
		{"rework", flow.ResumeConflictsWithBase, func(h *harness, req flow.RecordReviewHoldRequest) flow.Result {
			return h.ok(h.eng.PRRework(ctx(), "github", "end", req.SliceID, req.Head, flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
		}},
		{"manual review", "slice moved into review", func(h *harness, req flow.RecordReviewHoldRequest) flow.Result {
			return h.ok(h.eng.ReadyForReview(ctx(), "operator", "end", req.SliceID))
		}},
		{"automatic review", "no unanswered trusted review thread", func(h *harness, req flow.RecordReviewHoldRequest) flow.Result {
			return h.ok(h.eng.ReadyForReviewFenced(ctx(), "github", "end", req.SliceID, req.Repo, req.Number, req.Head, &req.Gen))
		}},
		{"empty pending", "no unanswered trusted review thread", func(h *harness, req flow.RecordReviewHoldRequest) flow.Result {
			req.Kind, req.Reason, req.Threads = flow.ReviewHoldPending, flow.ReviewPendingReason, nil
			return h.ok(h.eng.RecordReviewHold(ctx(), "github", "end", req))
		}},
		{"disable", "hold asks turned off", func(h *harness, _ flow.RecordReviewHoldRequest) flow.Result {
			return h.ok(h.eng.SetReviewSettings(ctx(), "operator", "end", "default", flow.PartialReviewSettings{HoldAskAfterSeconds: new(0)}))
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			h, req, flag := replyAskFixture(t)
			assertReplyClosed(t, scenario.end(h, req), flag.ID, scenario.reason)
			h.eng.View(func(state *flow.State) {
				if sl := state.SliceView(req.SliceID); len(sl.ReplyAsks) != 0 || sl.LastReplyAskID != flag.ID {
					t.Fatal(sl)
				}
			})
		})
	}
	for state, reason := range map[string]string{"draft": "PR is a draft", "closed": "PR closed", "merged": "PR merged", "missing": "PR not found"} {
		t.Run(state, func(t *testing.T) {
			h, req, flag := replyAskFixture(t)
			out := h.ok(h.eng.ClearReviewHold(ctx(), "github", "end", flow.ClearReviewHoldRequest{ReviewHoldTarget: req.ReviewHoldTarget, ObservedState: state, Reason: reason}))
			wantEventTypes(t, out, flow.EvReviewHoldCleared, flow.EvFlagResolved)
			assertReplyClosed(t, out, flag.ID, reason)
		})
	}
}

func TestReplyAskOwnerTimeoutAndChangedDefaults(t *testing.T) {
	for _, inherit := range []bool{false, true} {
		h, req, flag := replyAskFixture(t)
		h.ok(h.eng.SetOwner(ctx(), "pat", "change-owner", "I1", "sam"))
		checkInbox := func() {
			h.eng.View(func(state *flow.State) {
				if old, next := state.Inbox("pat"), state.Inbox("sam"); len(old) != 0 || len(next) != 1 || next[0].ID != flag.ID || !next[0].TimeoutAt.IsZero() {
					t.Fatal(old, next)
				}
			})
		}
		checkInbox()
		h.clock.advance(2 * h.cfg.AskTimeout)
		wantEventTypes(t, h.ok(h.eng.Tick(ctx())))
		checkInbox()
		_, err := h.eng.ResolveFlag(ctx(), "sam", "answer", flag.ID, "done")
		if flow.CodeOf(err) != flow.CodeConflict || !strings.Contains(err.Error(), flow.ReplyAskRefusal("/metronome fix")) {
			t.Fatal(err)
		}
		_, err = h.eng.RaiseFlag(ctx(), "sam", "raise", flag.Subject, flow.AskReply, "Reply", "sam")
		wantCode(t, err, flow.CodeInvalid)
		if inherit {
			h.ok(h.eng.SetReviewSettings(ctx(), "operator", "pin", "default", flow.PartialReviewSettings{HoldAskAfterSeconds: new(1800)}))
		}
		h.cfg.WorkstreamDefaults.Review.HoldAskAfterSeconds = new(0)
		h.eng = h.reload()
		checkInbox()
		var out flow.Result
		if inherit {
			out = h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "inherit", "default", []string{"review.hold_ask_after"}))
			wantEventTypes(t, out, flow.EvWorkstreamSettingsInherited, flow.EvFlagResolved)
		} else {
			out = h.ok(h.eng.Tick(ctx()))
			wantEventTypes(t, out, flow.EvFlagResolved)
		}
		assertReplyClosed(t, out, flag.ID, "hold asks turned off")
		h.eng.View(func(state *flow.State) {
			if sl := state.SliceView(req.SliceID); sl.ReviewHold == nil || len(sl.ReplyAsks) != 0 {
				t.Fatal(sl)
			}
		})
	}
}

func TestReplyAskPendingAndNewEpisode(t *testing.T) {
	h, req, flag := replyAskFixture(t)
	pending := req
	pending.Kind, pending.Reason = flow.ReviewHoldPending, flow.ReviewPendingReason
	wantEventTypes(t, h.ok(h.eng.RecordReviewHold(ctx(), "github", pending.RequestID(), pending)), flow.EvReviewHoldRecorded)
	pending.Gen++
	pending.Threads = nil
	out := h.ok(h.eng.RecordReviewHold(ctx(), "github", pending.RequestID(), pending))
	wantEventTypes(t, out, flow.EvReviewHoldRecorded, flow.EvFlagResolved)
	assertReplyClosed(t, out, flag.ID, "no unanswered trusted review thread")
	if hold := h.slice(req.SliceID).ReviewHold; hold == nil || hold.Kind != flow.ReviewHoldPending || !hold.ThreadsSince.IsZero() {
		t.Fatal(hold)
	}
	req.Gen = pending.Gen + 1
	h.ok(h.eng.RecordReviewHold(ctx(), "github", req.RequestID(), req))
	req.Gen++
	ask := flow.HoldAskRequest{ReviewHoldTarget: req.ReviewHoldTarget, AfterAskID: flag.ID}
	h.clock.advance(30*time.Minute - time.Second)
	wantEventTypes(t, h.ok(h.eng.HoldAskNeeded(ctx(), "github", ask.RequestID(), ask)))
	h.clock.advance(time.Second)
	wantEventTypes(t, h.ok(h.eng.HoldAskNeeded(ctx(), "github", ask.RequestID(), ask)), flow.EvFlagRaised)
}

func TestReplyAskProposalsTransitionsAndRunHistory(t *testing.T) {
	h, req, flag := replyAskFixture(t)
	start := h.eng.LastSeq() - 1
	_, err := h.eng.ProposeAction(flow.WithAuth(ctx(), "https://example.com", "sam"), "sam", "proposal", flow.ProposalRequest{
		Kind: flow.ProposalAnswer, FlagID: flag.ID, Args: json.RawMessage(`{"answer":"Done"}`),
	})
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.PRRework(ctx(), "github", "rework", req.SliceID, req.Head, flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
	claim := h.claim("example")
	if history := h.history(claim.RunID); len(history.Asks) != 0 {
		t.Fatal(history.Asks)
	}
	transitions, _ := h.eng.Transitions("default", start, 30)
	var kinds []string
	for _, transition := range transitions {
		if transition.Ask != nil && transition.Ask.ID == flag.ID {
			kinds = append(kinds, transition.Transition)
		}
	}
	if !slices.Equal(kinds, []string{"asked", "answered"}) {
		t.Fatal(kinds)
	}
}

func TestHoldReviewCommandsReplaysWithLegacyFloor(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("example")
	id := claim.SliceID
	h.ok(h.eng.Submit(ctx(), "example", "", claim.RunID, "metronome/I1.1"))
	h.ok(h.eng.PROpened(ctx(), "github", "", id, "acme/app", 7, "head-a"))
	_, err := h.eng.HoldReviewCommands(ctx(), "github", "", id, "acme/app", 7)
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, "head-a", true))
	h.eng = h.reload()
	if sl := h.slice(id); !sl.PR.ReadySince.IsZero() || !sl.PR.ChecksGreen || sl.CommandTracking != nil {
		t.Fatal(sl.PR, sl.CommandTracking)
	}
	_, err = h.eng.HoldReviewCommands(ctx(), "github", "", id, "acme/app", 8)
	wantCode(t, err, flow.CodeConflict)
	h.clock.advance(time.Minute)
	h.ok(h.eng.HoldReviewCommands(ctx(), "github", "", id, "acme/app", 7))
	_, err = h.eng.HoldReviewCommands(ctx(), "github", "", id, "acme/app", 7)
	wantCode(t, err, flow.CodeConflict)
	h.eng = h.reload()
	if sl := h.slice(id); !sl.TracksReviewCommands("acme/app", 7) || sl.TracksReviewCommands("acme/app", 8) ||
		!sl.CommandTracking.Held || !sl.CommandTracking.Since.Equal(h.clock.Now()) || sl.CommandTrackGen != 1 {
		t.Fatal(sl)
	}
}

func TestReworkFixedClearsHeld(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("example")
	id := claim.SliceID
	h.ok(h.eng.Submit(ctx(), "example", "", claim.RunID, "metronome/I1.1"))
	h.ok(h.eng.PROpened(ctx(), "github", "", id, "acme/app", 7, "head-a"))
	h.ok(h.eng.ChecksCompletedWith(ctx(), "github", "", id, "head-a", true, true))
	h.ok(h.eng.HoldReviewCommands(ctx(), "github", "", id, "acme/app", 7))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, "head-a", false))
	if sl := h.slice(id); sl.Status != flow.SliceStalled || sl.CommandTracking == nil || !sl.CommandTracking.Held {
		t.Fatal(sl)
	}
	result := h.ok(h.eng.ReworkFixed(ctx(), "github", "", id, "acme/app", 7, "head-b", "sam"))
	if len(result.Events) != 3 || result.Events[2].Type != flow.EvReworkFixed {
		t.Fatal(result.Events)
	}
	assertFixed := func() {
		t.Helper()
		if sl := h.slice(id); sl.Status != flow.SliceInReview || sl.CommandTracking == nil || sl.CommandTracking.Held {
			t.Fatal(sl)
		}
	}
	assertFixed()
	h.eng = h.reload()
	assertFixed()
}

func TestReviewCommandSharedOwnership(t *testing.T) {
	h, sl, command := reviewCommandHarness(t)
	h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number))
	command.Kind, command.EntryID, command.Path = "thread", "T1", "app.go"
	command.Author = "pat"
	h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, command))
	h.ok(h.eng.ReviewRework(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "command", "pat", []flow.ReviewComment{command.Entry()}))
	first := h.claim("example")
	for _, id := range []string{"B", "C"} {
		h.clock.advance(time.Second)
		command.CommandID, command.CreatedAt, command.Author = id, h.clock.Now(), "sam"
		h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, command))
	}
	h.ok(h.eng.Submit(ctx(), "example", "", first.RunID, sl.Branch, []flow.ReviewReply{{Comment: "T1", Addressed: true}}))
	h.ok(h.eng.PROpened(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number, "head-b"))
	h.ok(h.eng.ChecksCompletedWith(ctx(), "github", "", sl.ID, "head-b", true, true))
	h.ok(h.eng.ReadyForReview(ctx(), "operator", "", sl.ID))
	h.ok(h.eng.ReviewRework(ctx(), "github", "", sl.ID, "head-b", "command", "sam", []flow.ReviewComment{command.Entry()}))
	second := h.claim("example")
	before := h.slice(sl.ID)
	if len(before.PendingReplies) != 1 || before.PendingReplies[0].Head != "head-b" || len(before.ReviewCommands) != 3 ||
		before.ReviewCommands[0].CarriedBy != first.RunID || before.ReviewCommands[1].CarriedBy != second.RunID || before.ReviewCommands[2].CarriedBy != second.RunID {
		t.Fatal(before.PendingReplies, before.ReviewCommands)
	}
	wantB, wantC := before.ReviewCommands[1], before.ReviewCommands[2]
	h.ok(h.eng.ReviewRepliesPosted(ctx(), "github", "", flow.ReviewRepliesRequest{SliceID: sl.ID, RunID: first.RunID, Replied: []string{"T1"}, Posted: []string{"P1"}}))
	after := h.slice(sl.ID)
	if len(after.PendingReplies) != 0 || len(after.ReviewCommands) != 2 || after.ReviewCommands[0] != wantB || after.ReviewCommands[1] != wantC {
		t.Fatal(after.PendingReplies, after.ReviewCommands)
	}
}

func TestTeamNotifyInReviewCommandAdmissionMarker(t *testing.T) {
	for _, mode := range []string{"fenced zero", "fenced hold", "stale fence", "operator", "merge catchup"} {
		t.Run(mode, func(t *testing.T) {
			h, req := recordedHoldFixture(t)
			var result flow.Result
			switch mode {
			case "fenced zero":
				result = h.ok(h.eng.ReadyForReviewFenced(ctx(), "github", "", req.SliceID, req.Repo, req.Number, req.Head, new(0)))
			case "fenced hold":
				h.ok(h.eng.RecordReviewHold(ctx(), "github", "", req))
				gen := h.slice(req.SliceID).ReviewHoldGen
				result = h.ok(h.eng.ReadyForReviewFenced(ctx(), "github", "", req.SliceID, req.Repo, req.Number, req.Head, &gen))
			case "stale fence":
				h.ok(h.eng.RecordReviewHold(ctx(), "github", "", req))
				before := h.eng.LastSeq()
				_, err := h.eng.ReadyForReviewFenced(ctx(), "github", "", req.SliceID, req.Repo, req.Number, req.Head, new(0))
				wantCode(t, err, flow.CodeConflict)
				if h.eng.LastSeq() != before {
					t.Fatal("stale admission recorded an event")
				}
				return
			case "operator":
				result = h.ok(h.eng.ReadyForReview(ctx(), "operator", "", req.SliceID))
			case "merge catchup":
				result = h.ok(h.eng.PRMerged(ctx(), "github", "", req.SliceID, "reviewer"))
			}
			found := false
			for _, event := range result.Events {
				if event.Type == flow.EvPRReadyForReview {
					found = true
					var p struct {
						AfterHold bool `json:"after_hold"`
					}
					if err := json.Unmarshal(event.Data, &p); err != nil {
						t.Fatal(err)
					}
					want := strings.HasPrefix(mode, "fenced")
					if p.AfterHold != want || (!want && bytes.Contains(event.Data, []byte("after_hold"))) {
						t.Fatalf("marker: %s", event.Data)
					}
				}
			}
			if !found {
				t.Fatal("no ready event")
			}
		})
	}
}

func TestPostCommandReviewHoldValidationAndReplay(t *testing.T) {
	h, req := recordedHoldFixture(t)
	req.Reason = flow.ReviewThreadsAfterCommandReason(req.Threads)
	if !strings.Contains(req.Reason, "app.go:12") || !strings.Contains(req.Reason, "app.go:13") || !flow.IsReviewThreadsReason(req.Reason) {
		t.Fatal(req.Reason)
	}
	reversed := req
	reversed.Threads = slices.Clone(req.Threads)
	slices.Reverse(reversed.Threads)
	if req.RequestID() != reversed.RequestID() || req.Reason != flow.ReviewThreadsAfterCommandReason(reversed.Threads) {
		t.Fatal("noncanonical hold")
	}
	for _, reason := range []string{"arbitrary", req.Reason + " forged", flow.ReviewThreadsAfterCommandReason(req.Threads[:1])} {
		bad := req
		bad.Reason = reason
		_, err := h.eng.RecordReviewHold(ctx(), "github", "", bad)
		wantCode(t, err, flow.CodeInvalid)
	}
	h.ok(h.eng.RecordReviewHold(ctx(), "github", req.RequestID(), req))
	before, _ := json.Marshal(h.slice(req.SliceID).ReviewHold)
	duplicate := h.ok(h.eng.RecordReviewHold(ctx(), "github", reversed.RequestID(), reversed))
	if !duplicate.Duplicate {
		t.Fatal(duplicate)
	}
	h.eng = h.reload()
	after, _ := json.Marshal(h.slice(req.SliceID).ReviewHold)
	if !bytes.Equal(before, after) {
		t.Fatalf("%s != %s", before, after)
	}
}

func TestReviewHoldReleaseTexts(t *testing.T) {
	for _, command := range []string{"/metronome fix", "/example rework", ""} {
		h, req := recordedHoldFixture(t)
		h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{Command: new(command), HoldAskAfterSeconds: new(1)}))
		h.ok(h.eng.RecordReviewHold(ctx(), "github", "", req))
		h.clock.advance(time.Minute)
		req.Gen = h.slice(req.SliceID).ReviewHoldGen
		h.ok(h.eng.HoldAskNeeded(ctx(), "github", "", flow.HoldAskRequest{ReviewHoldTarget: req.ReviewHoldTarget}))
		var asks []*flow.Flag
		h.eng.View(func(state *flow.State) { asks = state.Inbox("pat") })
		if len(asks) != 1 {
			t.Fatal(asks)
		}
		_, err := h.eng.ResolveFlag(ctx(), "pat", "", asks[0].ID, "done")
		for _, text := range []string{asks[0].Question, err.Error()} {
			if !strings.Contains(text, "Reply to or resolve each unanswered review thread on GitHub") || strings.Contains(text, "or post ") != (command != "") || (command != "" && !strings.Contains(text, command)) {
				t.Fatal(text)
			}
		}
	}
}
