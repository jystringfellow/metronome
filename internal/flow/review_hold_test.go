package flow_test

import (
	"bytes"
	"encoding/json"
	"slices"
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
