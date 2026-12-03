package flow_test

import (
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

var holdSubject = flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}

func heldFlag(h *harness, id string) flow.Flag {
	h.t.Helper()
	var flag flow.Flag
	h.eng.View(func(state *flow.State) {
		if state.Flags[id] == nil {
			h.t.Fatalf("missing flag %s", id)
		}
		flag = *state.Flags[id]
	})
	return flag
}

func wantHeldClaims(h *harness, id string) {
	h.t.Helper()
	for sliceID, code := range map[string]flow.ErrorCode{"": flow.CodeNoWork, holdSubject.ID: flow.CodeConflict} {
		_, err := h.eng.Claim(ctx(), "r2", "", "r2", "", sliceID)
		wantCode(h.t, err, code)
		if !strings.Contains(err.Error(), holdSubject.ID+" held: "+id+" waiting on pat") {
			h.t.Fatal(err)
		}
	}
}

func TestSliceHoldTimeout(t *testing.T) {
	for _, scenario := range []string{"claim at timeout", "tick at timeout", "decide does not time out"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			ask := flow.AskAnswer
			if scenario == "decide does not time out" {
				ask = flow.AskDecide
			}
			id := proposalFlag(h, holdSubject, ask, "pat")
			wantHeldClaims(h, id)
			switch scenario {
			case "claim at timeout":
				h.clock.now = heldFlag(h, id).TimeoutAt
				if claim := h.claim("r2"); claim.SliceID != holdSubject.ID {
					t.Fatal(claim)
				}
			case "tick at timeout":
				h.clock.advance(h.cfg.AskTimeout)
				result := h.ok(h.eng.Tick(ctx()))
				found := false
				for _, event := range result.Events {
					switch event.Type {
					case flow.EvFlagTimedOut:
						found = found || proposalData(t, event)["flag_id"] == id
					case flow.EvSliceParked:
						t.Fatal("timeout parked a queued slice")
					}
				}
				if !found {
					t.Fatalf("missing timeout for %s: %+v", id, result.Events)
				}
			case "decide does not time out":
				h.clock.advance(h.cfg.AskTimeout + h.cfg.StallTimeout)
				h.ok(h.eng.Tick(ctx()))
				wantHeldClaims(h, id)
				return
			}
			if flag := heldFlag(h, id); !flag.Closed || flag.Outcome != "timed_out" {
				t.Fatal(flag)
			}
		})
	}
}

func TestSliceHoldKeepsQueuedReworkReservation(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	sliceID := h.claimAndApprove()
	queueApprovalRework(h, sliceID, "approval-rework")
	wantQueuedRework := func() {
		t.Helper()
		if slice := h.slice(sliceID); slice.Status != flow.SliceQueued || !slice.Rework || !slice.HoldsReview {
			t.Fatal(slice)
		}
	}
	wantQueuedRework()
	review := h.usage().Review
	id := proposalFlag(h, holdSubject, flow.AskDecide, "pat")
	h.clock.advance(h.cfg.StallTimeout + time.Second)
	h.ok(h.eng.Tick(ctx()))
	wantQueuedRework()
	if got := h.usage().Review; got != review {
		t.Fatalf("Review usage = %d, want %d", got, review)
	}
	wantHeldClaims(h, id)
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", id, "go ahead"))
	claim := h.claim("r2")
	if claim.SliceID != sliceID || !h.history(claim.RunID).Rework {
		t.Fatal(claim)
	}
}

func TestSliceHoldSurvivesStallParking(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	h.claim("r1")
	h.clock.advance(h.cfg.Lease + time.Second)
	h.ok(h.eng.Tick(ctx()))
	if slice := h.slice(holdSubject.ID); slice.Status != flow.SliceStalled || !slice.HoldsExecute || !slice.HoldsReview {
		t.Fatal(slice)
	}
	id := proposalFlag(h, holdSubject, flow.AskAnswer, "pat")
	wantHeldClaims(h, id)
	h.clock.advance(h.cfg.StallTimeout + time.Second)
	h.ok(h.eng.Tick(ctx()))
	if slice := h.slice(holdSubject.ID); slice.Status != flow.SliceQueued || slice.HoldsExecute || slice.HoldsReview || heldFlag(h, id).Closed {
		t.Fatal(slice)
	}
	wantHeldClaims(h, id)
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", id, "go ahead"))
	if claim := h.claim("r2"); claim.SliceID != holdSubject.ID {
		t.Fatal(claim)
	}
}
