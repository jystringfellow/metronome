package flow

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func claimPriorityFixture(t *testing.T, enabled bool) *Engine {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Limits.Execute, cfg.Limits.Review = 30, 30
	engine, err := NewEngine(t.Context(), cfg, &holdTestStore{}, func() time.Time { return time.Unix(100, 0) })
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"acme", "example"} {
		if _, err := engine.CreateWorkstream(t.Context(), "pat", "", name, PartialLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	if enabled {
		if _, err := engine.SetMergeSettings(t.Context(), "pat", "", "acme", PartialMergeSettings{LandOlderFirst: new(true)}); err != nil {
			t.Fatal(err)
		}
	}
	return engine
}

func addClaimCandidate(engine *Engine, name, workstream string, age int64, rank int, slice Slice) *Slice {
	item := &Item{ID: name, Workstream: workstream, AddedAt: time.Unix(age, 0), Rank: rank, Status: ItemExecuting, Slices: []string{name + ".1"}}
	slice.ID, slice.ItemID, slice.Workstream = item.Slices[0], item.ID, workstream
	slice.Status, slice.Seq = SliceQueued, 1
	engine.state.Items[item.ID], engine.state.Slices[slice.ID] = item, &slice
	return &slice
}

func expectClaimOrder(t *testing.T, engine *Engine, want ...string) {
	t.Helper()
	for _, item := range want {
		result, err := engine.Claim(t.Context(), "pat", "", "runner", "", "")
		claim, ok := ClaimFrom(result)
		if err != nil || !ok || claim.SliceID != item+".1" {
			t.Fatalf("wanted %s.1, got %+v: %v", item, claim, err)
		}
	}
	if _, err := engine.Claim(t.Context(), "pat", "", "runner", "", ""); CodeOf(err) != CodeNoWork {
		t.Fatal(err)
	}
}

func TestConflictReworkLocalClaimPriority(t *testing.T) {
	engine := claimPriorityFixture(t, true)
	first, later := time.Unix(1, 0), time.Unix(2, 0)
	conflict := func(name string, firstSeen time.Time, number, rank int, held, front bool) {
		addClaimCandidate(engine, name, "acme", 10, rank, Slice{Rework: true, ReworkReason: ResumeConflictsWithBase,
			HoldsReview: held, Front: front, PR: &PR{FirstSeenAt: firstSeen, Number: number}})
	}
	conflict("I1", first, 4, 12, false, false)
	conflict("I2", first, 5, 6, false, false)
	conflict("I3", first, 5, 8, false, true)
	conflict("I4", first, 0, 4, true, true)
	conflict("I5", first, -1, 5, true, true)
	conflict("I6", later, 1, 1, true, true)
	conflict("I7", time.Time{}, 1, 1, false, false)
	addClaimCandidate(engine, "I8", "acme", 0, 1, Slice{Rework: true, ReworkReason: ResumeConflictsWithBase, HoldsExecute: true, Front: true})
	for index, reason := range []string{"changes_requested", "checks_failed", ResumeBehindBase, ResumeBranchUpdateFailed} {
		addClaimCandidate(engine, "other-"+reason, "acme", 0, index, Slice{Rework: true, ReworkReason: reason, HoldsExecute: true, Front: true})
	}
	addClaimCandidate(engine, "not-rework", "acme", 0, 0, Slice{ReworkReason: ResumeConflictsWithBase, HoldsReview: true, Front: true, PR: &PR{FirstSeenAt: first.Add(-time.Hour)}})
	addClaimCandidate(engine, "normal", "acme", 0, 0, Slice{})
	expectClaimOrder(t, engine, "I1", "I3", "I2", "I4", "I5", "I6", "I7", "I8", "other-changes_requested", "other-checks_failed", "other-behind_base", "other-branch_update_failed", "not-rework", "normal")
}

func TestConflictReworkMixedWorkstreamClaimPriority(t *testing.T) {
	for _, test := range []struct {
		name             string
		conflictHeld     bool
		oldHeadAddedAt   int64
		want, legacyWant []string
	}{
		{"head hiding", false, 1, []string{"B1", "A2", "A1", "B2"}, []string{"A1", "B1", "A2", "B2"}},
		{"head promotion", true, 5, []string{"A2", "B1", "A1", "B2"}, []string{"B1", "A1", "A2", "B2"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, enabled := range []bool{true, false} {
				engine := claimPriorityFixture(t, enabled)
				addClaimCandidate(engine, "A1", "acme", test.oldHeadAddedAt, 1, Slice{Rework: true, ReworkReason: "changes_requested", HoldsReview: true})
				addClaimCandidate(engine, "A2", "acme", 2, 2, Slice{Rework: true, ReworkReason: ResumeConflictsWithBase, HoldsReview: test.conflictHeld})
				addClaimCandidate(engine, "B1", "example", 3, 1, Slice{Rework: true, ReworkReason: "checks_failed", HoldsExecute: true})
				addClaimCandidate(engine, "B2", "example", 4, 2, Slice{Rework: true, ReworkReason: ResumeConflictsWithBase})
				want := test.legacyWant
				if enabled {
					want = test.want
				}
				expectClaimOrder(t, engine, want...)
			}
		})
	}
}

func TestDefaultWorkstreamClaimPriorityKeepsLegacyTies(t *testing.T) {
	engine := claimPriorityFixture(t, false)
	held := Slice{Rework: true, HoldsReview: true}
	addClaimCandidate(engine, "A1", "acme", 5, 1, held)
	addClaimCandidate(engine, "A2", "acme", 1, 2, held)
	addClaimCandidate(engine, "B1", "example", 5, 1, held)
	addClaimCandidate(engine, "B2", "example", 0, 2, held)
	addClaimCandidate(engine, "B3", "example", 0, 3, Slice{Rework: true, Front: true})
	addClaimCandidate(engine, "A3", "acme", 0, 3, Slice{HoldsExecute: true})
	var ordered []string
	for _, slice := range engine.state.claimableByPriority("runner", false) {
		ordered = append(ordered, slice.ItemID)
	}
	if want := []string{"A1", "B1", "B2", "A2", "B3", "A3"}; !slices.Equal(ordered, want) {
		t.Fatalf("ordered queue = %v, want %v", ordered, want)
	}
	expectClaimOrder(t, engine, "A1", "A2", "B1", "B2", "B3", "A3")
}

func TestConflictReworkClaimAdmission(t *testing.T) {
	for _, test := range []struct {
		name   string
		block  func(*State, *Slice)
		pinned bool
	}{
		{"status", func(_ *State, sl *Slice) { sl.Status = SlicePROpen }, false},
		{"amend", func(_ *State, sl *Slice) { sl.AmendHold = true }, false},
		{"other runner", func(s *State, sl *Slice) { s.Items[sl.ItemID].Assignment = &Assignment{Runner: "other"} }, false},
		{"assigned only", func(_ *State, _ *Slice) {}, true},
		{"slice dependency", func(_ *State, sl *Slice) { sl.WaitsOn = []string{"I2.1"} }, false},
		{"item dependency", func(s *State, sl *Slice) {
			s.byRef["EXAMPLE-2"] = "I2"
			sl.AfterItems = []string{"EXAMPLE-2"}
		}, false},
		{"hold ask", func(s *State, sl *Slice) {
			s.Flags["F1"] = &Flag{ID: "F1", Ask: AskDecide, Subject: Subject{Kind: SubjectSlice, ID: sl.ID}}
		}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine := claimPriorityFixture(t, true)
			blocked := addClaimCandidate(engine, "I1", "acme", 1, 1, Slice{Rework: true, ReworkReason: ResumeConflictsWithBase})
			other := addClaimCandidate(engine, "I2", "acme", 2, 2, Slice{})
			addClaimCandidate(engine, "I3", "example", 0, 1, Slice{Rework: true, HoldsReview: true})
			test.block(engine.state, blocked)
			claimFn := engine.Claim
			if test.pinned {
				engine.state.Items[other.ItemID].Assignment = &Assignment{Runner: "runner", By: "pat"}
				claimFn = engine.ClaimAssigned
			}
			result, err := claimFn(t.Context(), "pat", "", "runner", "acme", "")
			if claim, ok := ClaimFrom(result); err != nil || !ok || claim.SliceID != other.ID {
				t.Fatal(claim, err)
			}
		})
	}
	t.Run("review capacity", func(t *testing.T) {
		engine := claimPriorityFixture(t, true)
		if _, err := engine.SetWorkstreamLimits(t.Context(), "pat", "", "acme", PartialLimits{Review: new(1)}); err != nil {
			t.Fatal(err)
		}
		blocked := addClaimCandidate(engine, "I1", "acme", 1, 1, Slice{Rework: true, ReworkReason: ResumeConflictsWithBase})
		other := addClaimCandidate(engine, "I2", "acme", 2, 2, Slice{HoldsReview: true})
		if _, err := engine.Claim(t.Context(), "pat", "", "runner", "example", blocked.ID); CodeOf(err) != CodeConflict {
			t.Fatal(err)
		}
		if _, err := engine.Claim(t.Context(), "pat", "", "runner", "acme", blocked.ID); CodeOf(err) != CodeNoCapacity {
			t.Fatal(err)
		}
		result, err := engine.Claim(t.Context(), "pat", "", "runner", "acme", "")
		if claim, ok := ClaimFrom(result); err != nil || !ok || claim.SliceID != other.ID {
			t.Fatal(claim, err)
		}
		if _, err := engine.Claim(t.Context(), "pat", "", "runner", "acme", ""); CodeOf(err) != CodeNoCapacity || !strings.Contains(err.Error(), "Review") {
			t.Fatal(err)
		}
	})
}
