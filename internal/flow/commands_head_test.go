package flow_test

import (
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestSubmitRecordsTheSubmittedHeadAndClaimTime(t *testing.T) {
	head := strings.Repeat("ab", 20)
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("runner")
	claimed := h.clock.Now()
	h.clock.advance(time.Minute)

	_, err := h.eng.SubmitHead(ctx(), "runner", "", claim.RunID, "topic", "not-a-sha", nil, flow.LiveReplies{})
	wantCode(t, err, flow.CodeInvalid)
	h.ok(h.eng.SubmitHead(ctx(), "runner", "", claim.RunID, "topic", head, nil, flow.LiveReplies{}))
	h.eng = h.reload()
	sl := h.slice(claim.SliceID)
	if sl.SubmittedHead != head || !sl.ClaimedAt().Equal(claimed) {
		t.Fatalf("head %q claimed %s, want %q %s", sl.SubmittedHead, sl.ClaimedAt(), head, claimed)
	}
}

func TestSubmitWithoutAHeadLeavesNoneRecorded(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("runner")
	h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "topic"))
	h.eng = h.reload()
	if sl := h.slice(claim.SliceID); sl.SubmittedHead != "" || sl.Branch != "topic" {
		t.Fatal(sl.SubmittedHead, sl.Branch)
	}
}
