package flow_test

import (
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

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
