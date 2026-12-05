package flow_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func heldMergeFixture(t *testing.T) (*harness, flow.MergeHold) {
	t.Helper()
	h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Release, cfg.Limits.Review = 4, 4 })
	h.backlog(3)
	for number := 1; number <= 3; number++ {
		item := fmt.Sprintf("I%d", number)
		h.approvedItemAt(item, 1, 1)
		claim := h.claim("runner")
		head := "head-" + item
		h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "feature-"+item))
		h.ok(h.eng.PROpened(ctx(), "github", "", claim.SliceID, "acme/app", number, head))
		h.ok(h.eng.ChecksCompleted(ctx(), "github", "", claim.SliceID, head, true))
		h.ok(h.eng.ReadyForReview(ctx(), "github", "", claim.SliceID))
		h.ok(h.eng.PRApproved(ctx(), "github", "", claim.SliceID, head, "rev"))
		h.clock.advance(time.Second)
	}
	on, timeout := true, "1m"
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{LandOlderFirst: &on, HoldTimeout: &timeout}))
	return h, flow.MergeHold{Repo: "acme/app", PRNumber: 3, HeadSHA: "head-I3", WaitsOnPR: 1, WaitsOnSlice: "I1.1", Reason: "changed paths overlap"}
}

func mergeHoldView(h *harness) flow.Slice {
	var sl flow.Slice
	h.eng.View(func(s *flow.State) { sl = s.SliceView("I3.1") })
	return sl
}

func TestMergeHoldClosesAskAndReplays(t *testing.T) {
	h, hold := heldMergeFixture(t)
	h.ok(h.eng.MergeReadiness(ctx(), "github", "ready", "I3.1", hold.Repo, hold.PRNumber, hold.HeadSHA, "", true, ""))
	ask := mergeHoldView(h).MergeAsk
	if ask == nil {
		t.Fatal("merge ask was not opened")
	}
	result := h.ok(h.eng.SetMergeHold(ctx(), "github", "hold", "I3.1", hold))
	if len(result.Events) != 2 || result.Events[0].Type != flow.EvMergeHoldSet {
		t.Fatalf("hold and close should be one write: %+v", result.Events)
	}
	current := mergeHoldView(h)
	if current.MergeHold == nil || current.MergeAsk != nil || current.LastMergeAskID != ask.ID {
		t.Fatalf("hold did not close ask: %+v", current)
	}
	current.MergeHold.WaitsOnPR = 99
	if mergeHoldView(h).MergeHold.WaitsOnPR != 1 {
		t.Fatal("slice view shares the hold pointer")
	}
	h.eng = h.reload()
	current = mergeHoldView(h)
	if current.MergeHold.Status() != "merge held: waits on #1" || current.MergeAsk != nil {
		t.Fatalf("hold did not replay: %+v", current)
	}
	h.ok(h.eng.MergeReadiness(ctx(), "github", "still-held", "I3.1", hold.Repo, hold.PRNumber, hold.HeadSHA, "", true, ""))
	if mergeHoldView(h).MergeAsk != nil {
		t.Fatal("readiness bypassed the hold")
	}
	h.clock.advance(time.Second)
	prior := *current.MergeHold
	hold.WaitsOnPR, hold.WaitsOnSlice = 2, "I2.1"
	h.ok(h.eng.SetMergeHold(ctx(), "github", "shift", "I3.1", hold))
	next := mergeHoldView(h).MergeHold
	if next.WaitsOnPR != 2 || !next.HeldAt.Equal(prior.HeldAt) || !next.ExpiresAt.Equal(prior.ExpiresAt) {
		t.Fatalf("shift changed timing: before=%+v after=%+v", prior, next)
	}
	_, err := h.eng.LiftMergeHold(ctx(), "github", "stale-lift", "I3.1", hold.Repo, hold.PRNumber, hold.HeadSHA, current.Version, "no longer blocks")
	wantCode(t, err, flow.CodeConflict)
	stale := hold
	stale.HeadSHA = "old-head"
	_, err = h.eng.SetMergeHold(ctx(), "github", "old-head", "I3.1", stale)
	wantCode(t, err, flow.CodeConflict)
	stale = hold
	stale.WaitsOnPR = 99
	_, err = h.eng.SetMergeHold(ctx(), "github", "wrong-blocker", "I3.1", stale)
	wantCode(t, err, flow.CodeConflict)
}

func TestWithdrawMergeAskLeavesReplacementOpen(t *testing.T) {
	h, hold := heldMergeFixture(t)
	const sliceID = "I3.1"
	h.ok(h.eng.MergeReadiness(ctx(), "github", "ready", sliceID, hold.Repo, hold.PRNumber, hold.HeadSHA, "", true, ""))
	first := mergeHoldView(h).MergeAsk
	if first == nil {
		t.Fatal("merge ask was not opened")
	}
	h.ok(h.eng.WithdrawMergeAsk(ctx(), "github", "unready", sliceID, hold.Repo, hold.PRNumber, hold.HeadSHA, first.ID, "blocker observation unavailable"))
	if sl := mergeHoldView(h); sl.MergeAsk != nil || sl.LastMergeAskID != first.ID {
		t.Fatalf("matching withdrawal did not close the ask and retain its ID: %+v", sl)
	}

	const nextHead = "next-head"
	h.ok(h.eng.PROpened(ctx(), "github", "next-head", sliceID, hold.Repo, hold.PRNumber, nextHead))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "next-checks", sliceID, nextHead, true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "next-review", sliceID))
	h.ok(h.eng.PRApproved(ctx(), "github", "next-approval", sliceID, nextHead, "rev"))
	h.ok(h.eng.MergeReadiness(ctx(), "github", "next-ready", sliceID, hold.Repo, hold.PRNumber, nextHead, "", true, ""))
	replacement := mergeHoldView(h).MergeAsk
	if replacement == nil || replacement.ID == first.ID {
		t.Fatalf("replacement merge ask was not opened: %+v", replacement)
	}
	for _, test := range []struct{ name, askID, head string }{
		{name: "stale ask", askID: first.ID, head: nextHead},
		{name: "stale head", askID: replacement.ID, head: hold.HeadSHA},
	} {
		t.Run(test.name, func(t *testing.T) {
			h.ok(h.eng.WithdrawMergeAsk(ctx(), "github", test.name, sliceID, hold.Repo, hold.PRNumber, test.head, test.askID, "blocker observation unavailable"))
			if sl := mergeHoldView(h); sl.MergeAsk == nil || sl.MergeAsk.ID != replacement.ID || sl.LastMergeAskID != replacement.ID {
				t.Fatalf("stale withdrawal changed the replacement ask: %+v", sl)
			}
		})
	}
}

func TestMergeHoldLifetimeTransitions(t *testing.T) {
	for _, transition := range []string{"tick", "implicit tick", "release", "blocker merges", "held merges", "setting off", "inherit off", "new head"} {
		t.Run(transition, func(t *testing.T) {
			h, hold := heldMergeFixture(t)
			h.ok(h.eng.SetMergeHold(ctx(), "github", "hold", "I3.1", hold))
			bypass := ""
			switch transition {
			case "tick", "implicit tick":
				h.clock.advance(time.Minute - time.Nanosecond)
				h.ok(h.eng.Tick(ctx()))
				if mergeHoldView(h).MergeHold == nil {
					t.Fatal("hold expired early")
				}
				h.clock.advance(time.Nanosecond)
				if transition == "tick" {
					h.ok(h.eng.Tick(ctx()))
				} else {
					h.ok(h.eng.MergeReadiness(ctx(), "github", "unready", "I3.1", hold.Repo, hold.PRNumber, hold.HeadSHA, "", false, ""))
				}
				bypass = hold.HeadSHA
			case "release":
				_, err := h.eng.ReleaseMergeHold(ctx(), "pat", "", "I3.1")
				wantCode(t, err, flow.CodeForbidden)
				_, err = h.eng.ReleaseMergeHold(flow.WithRunGrant(ctx(), flow.RunGrant{}), "operator", "", "I3.1")
				wantCode(t, err, flow.CodeForbidden)
				h.ok(h.eng.ReleaseMergeHold(ctx(), "operator", "release", "I3.1"))
				h.ok(h.eng.ReleaseMergeHold(ctx(), "operator", "release", "I3.1"))
				bypass = hold.HeadSHA
			case "blocker merges":
				h.ok(h.eng.PRMergedWith(ctx(), "github", "", hold.WaitsOnSlice, "rev", flow.MergedPR{Repo: hold.Repo, Number: 1, HeadSHA: "head-I1"}, flow.MergeDetails{}))
			case "held merges":
				h.ok(h.eng.PRMergedWith(ctx(), "github", "", "I3.1", "rev", flow.MergedPR{Repo: hold.Repo, Number: hold.PRNumber, HeadSHA: hold.HeadSHA}, flow.MergeDetails{}))
			case "setting off":
				off := false
				h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{LandOlderFirst: &off}))
			case "inherit off":
				h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"merge.land_older_first"}))
			case "new head":
				h.ok(h.eng.PROpened(ctx(), "github", "", "I3.1", hold.Repo, hold.PRNumber, "next-head"))
			}
			h.eng = h.reload()
			if sl := mergeHoldView(h); sl.MergeHold != nil || sl.MergeHoldBypassHead != bypass || sl.MergeAsk != nil {
				t.Fatalf("after transition: %+v", sl)
			}
			if bypass != "" {
				result := h.ok(h.eng.SetMergeHold(ctx(), "github", "retry-head", "I3.1", hold))
				if !slices.Contains(result.Notes, flow.MergeHoldBypassed) || mergeHoldView(h).MergeHold != nil {
					t.Fatalf("bypass not respected: %+v", result)
				}
				h.ok(h.eng.PROpened(ctx(), "github", "", "I3.1", hold.Repo, hold.PRNumber, "next-head"))
				hold.HeadSHA = "next-head"
				h.ok(h.eng.SetMergeHold(ctx(), "github", "new-head", "I3.1", hold))
				if sl := mergeHoldView(h); sl.MergeHold == nil || sl.MergeHoldBypassHead != "" {
					t.Fatalf("new head did not allow hold: %+v", sl)
				}
			}
		})
	}
}

func TestMergeHoldShorterTimeoutCapsExpiry(t *testing.T) {
	h, hold := heldMergeFixture(t)
	h.ok(h.eng.SetMergeHold(ctx(), "github", "initial", "I3.1", hold))
	first := *mergeHoldView(h).MergeHold
	h.clock.advance(5 * time.Second)
	timeout := "15s"
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "shorter", "default", flow.PartialMergeSettings{HoldTimeout: &timeout}))
	hold.WaitsOnPR, hold.WaitsOnSlice = 2, "I2.1"
	h.ok(h.eng.SetMergeHold(ctx(), "github", "shift-blocker", "I3.1", hold))
	current := mergeHoldView(h).MergeHold
	if !current.HeldAt.Equal(first.HeldAt) || !current.ExpiresAt.Equal(first.HeldAt.Add(15*time.Second)) {
		t.Fatalf("hold did not preserve start and cap expiry: %+v", current)
	}
	_, err := h.eng.DropPlan(ctx(), "operator", "", "I2")
	wantCode(t, err, flow.CodeConflict)
}

func TestMergeHoldBlockerMergeHandoffReplays(t *testing.T) {
	for _, next := range []string{"another blocker", "no blocker", "deadline reached"} {
		t.Run(next, func(t *testing.T) {
			h, hold := heldMergeFixture(t)
			h.ok(h.eng.SetMergeHold(ctx(), "github", "initial", "I3.1", hold))
			first := *mergeHoldView(h).MergeHold
			h.clock.advance(30 * time.Second)
			h.ok(h.eng.PRMergedWith(ctx(), "github", "blocker-merged", hold.WaitsOnSlice, "rev",
				flow.MergedPR{Repo: hold.Repo, Number: 1, HeadSHA: "head-I1"}, flow.MergeDetails{}))
			h.eng = h.reload()
			h.ok(h.eng.MergeReadiness(ctx(), "github", "before-recheck", "I3.1", hold.Repo, hold.PRNumber, hold.HeadSHA, "", true, ""))
			sl := mergeHoldView(h)
			if sl.MergeHold != nil || !sl.MergeHoldRecheck || sl.MergeAsk != nil {
				t.Fatalf("expected replayed handoff with no active hold or ask: %+v", sl)
			}
			if next == "no blocker" {
				h.ok(h.eng.LiftMergeHold(ctx(), "github", "clear-recheck", sl.ID, hold.Repo, hold.PRNumber, hold.HeadSHA, sl.Version, "no blocker"))
				h.eng = h.reload()
			} else if next == "deadline reached" {
				h.clock.advance(30 * time.Second)
			}
			hold.WaitsOnPR, hold.WaitsOnSlice = 2, "I2.1"
			result := h.ok(h.eng.SetMergeHold(ctx(), "github", "next-blocker", "I3.1", hold))
			sl = mergeHoldView(h)
			if sl.MergeHoldRecheck || sl.MergeAsk != nil {
				t.Fatalf("expected completed handoff with no ask: %+v", sl)
			}
			if next == "deadline reached" {
				if sl.MergeHold != nil || sl.MergeHoldBypassHead != hold.HeadSHA || !slices.Contains(result.Notes, flow.MergeHoldBypassed) {
					t.Fatalf("expected bypass at the original deadline: %+v; %+v", sl, result)
				}
				return
			}
			wantStart := first.HeldAt
			if next == "no blocker" {
				wantStart = wantStart.Add(30 * time.Second)
			}
			if sl.MergeHold == nil || !sl.MergeHold.HeldAt.Equal(wantStart) || !sl.MergeHold.ExpiresAt.Equal(wantStart.Add(time.Minute)) {
				t.Fatalf("wrong lifetime after recheck: %+v", sl.MergeHold)
			}
		})
	}
}

func TestParkingClearsMergeHoldAndBypass(t *testing.T) {
	for _, released := range []bool{false, true} {
		h, hold := heldMergeFixture(t)
		timeout := "168h"
		h.ok(h.eng.SetMergeSettings(ctx(), "operator", "longer", "default", flow.PartialMergeSettings{HoldTimeout: &timeout}))
		h.ok(h.eng.SetMergeHold(ctx(), "github", "hold", "I3.1", hold))
		if released {
			h.ok(h.eng.ReleaseMergeHold(ctx(), "operator", "release", "I3.1"))
		}
		h.ok(h.eng.PRRework(ctx(), "github", "", "I3.1", hold.HeadSHA, flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
		h.ok(h.eng.Claim(ctx(), "runner", "", "runner", "", "I3.1"))
		h.clock.advance(h.cfg.Lease + h.cfg.StallTimeout)
		h.ok(h.eng.Tick(ctx()))
		if sl := mergeHoldView(h); sl.MergeHold != nil || sl.MergeHoldBypassHead != "" || !sl.Front {
			t.Fatalf("parking did not clear merge hold and bypass (released=%t): %+v", released, sl)
		}
	}
}
