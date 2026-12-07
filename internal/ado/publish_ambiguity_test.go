package ado

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMirrorUncertainRetirementExhaustsReconciliation(t *testing.T) {
	for _, mode := range []string{"invisible", "lookup failure", "marker conflict"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			failLookup := false
			o.now = func() time.Time { return clock }
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if failLookup && slices.Contains(args, "wiql") {
					return nil, errors.New("lookup unavailable")
				}
				return m.run(ctx, args...)
			}}
			round := 0
			publish := func(records ...flow.Transition) publishState {
				t.Helper()
				round++
				o.RoundID = fmt.Sprint(round)
				clock = clock.Add(24 * time.Hour)
				if _, notes, err := publishRound(t, az, o, mirrorInput(records...)); err != nil {
					t.Fatal(err, notes)
				}
				return mirrorState(t, o)
			}
			m.uncertain, m.hidden = true, true
			r := mirrorRecord(1, 1, "slice_created")
			s := publish(r)
			if len(s.Ambiguous) != 1 || m.posts != 1 {
				t.Fatal(s, m.posts)
			}
			m.uncertain = false
			if mode == "lookup failure" {
				failLookup = true
			}
			if mode == "marker conflict" {
				m.hidden = false
				m.items[101]["fields"].(map[string]any)["System.WorkItemType"] = "Other"
			}
			// Age the active fence for days, but supersede before its fifth failed lookup.
			// Supersession grants a fresh bounded lookup allowance.
			for i := 0; i < 2; i++ {
				s = publish()
				w := s.Ambiguous[workFor(r).key()]
				if !w.Attempted || !w.LookupOnly || !s.MetronomeHealth.HasPending || m.posts != 1 {
					t.Fatal(i, s, m.posts)
				}
			}
			replay := r
			replay.Seq = 2
			s = publish(replay)
			if len(s.Ambiguous) != 1 || m.posts != 1 {
				t.Fatal(s, m.posts)
			}
			failLookup, m.hidden = false, true
			m.items[101]["fields"].(map[string]any)["System.WorkItemType"] = "Task"
			s = publish(mirrorRecord(3, 1, "slice_superseded"))
			if !s.Pending[workFor(r).key()].Retire {
				t.Fatal(s)
			}
			next := mirrorRecord(4, 1, "slice_created")
			next.PlanGen, next.SliceCreatedSeq = 2, 4
			s = publish(next)
			id := s.Slices[workFor(next).key()].ID
			if id != 102 || m.posts != 2 {
				t.Fatal(s, m.posts)
			}
			if mode == "marker conflict" {
				m.hidden = false
				m.items[101]["fields"].(map[string]any)["System.WorkItemType"] = "Other"
			}
			if mode == "lookup failure" {
				failLookup = true
			}
			// Supersede counted failure 1, gen-2's round counted failure 2.
			for i := 0; i < 3; i++ {
				s = publish()
				w, queued := s.Pending[workFor(r).key()]
				if i < 2 && (!queued || !w.Retire || !w.LookupOnly || !w.Attempted) {
					t.Fatal("retirement exhausted early", i, s)
				}
				if s.Slices[workFor(next).key()].ID != id || m.posts != 2 {
					t.Fatal("later generation disturbed", s, m.posts)
				}
			}
			if len(s.Pending)+len(s.Ambiguous) != 0 || s.MetronomeHealth.HasPending || !hasMirrorIssue(s, workFor(r).key(), "retry_exhausted") || hasMirrorIssue(s, workFor(r).key(), "create_ambiguous") {
				t.Fatal("retirement did not exhaust", s)
			}
			calls := m.calls
			failLookup, m.hidden = false, false
			m.items[101]["fields"].(map[string]any)["System.WorkItemType"] = "Task"
			s = publish()
			if m.calls != calls || m.posts != 2 || !strings.Contains(m.items[101]["fields"].(map[string]any)["System.Tags"].(string), "metronome:slice:") {
				t.Fatal("terminal work restarted", s, m.posts)
			}
		})
	}
}

func TestMirrorUncertainFencesSaturateWithoutLosingCreates(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.MaxChildrenPerItem = 200
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hidden := true
	o.now = func() time.Time { return clock }
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if hidden && slices.Contains(args, "wiql") {
			return []byte(`{"queryResultType":"workItem","workItems":[]}`), nil
		}
		return m.run(ctx, args...)
	}}
	m.uncertain = true
	var records []flow.Transition
	for i := 1; i <= mirrorOperationCap+1; i++ {
		records = append(records, mirrorRecord(int64(i), i, "slice_created"))
	}
	input := mirrorInput(records...)
	if _, _, err := publishRound(t, az, o, input); err == nil || !strings.Contains(err.Error(), "queue_full") {
		t.Fatal(err)
	}
	s := mirrorState(t, o)
	if m.posts != mirrorOperationCap || len(s.Ambiguous) != mirrorOperationCap {
		t.Fatal(m.posts, len(s.Ambiguous))
	}
	for i := 0; i < 8; i++ {
		clock = clock.Add(time.Minute) // Count alone must not exhaust uncertain fences.
		if _, _, err := publishRound(t, az, o, ""); err != nil {
			t.Fatal(err)
		}
		s = mirrorState(t, o)
		if m.posts != mirrorOperationCap || len(s.Ambiguous) != mirrorOperationCap || !s.MetronomeHealth.HasPending {
			t.Fatal(i, m.posts, len(s.Ambiguous))
		}
	}
	hidden, m.uncertain = false, false
	if _, notes, err := publishRound(t, az, o, input); err != nil {
		t.Fatal(err, notes)
	}
	s = mirrorState(t, o)
	if m.posts != len(records) || len(s.Slices) != len(records) || len(s.Pending)+len(s.Ambiguous) != 0 {
		t.Fatal(m.posts, len(s.Slices), len(s.Pending), len(s.Ambiguous))
	}
}

func TestMirrorUncertainFinalizationIsBounded(t *testing.T) {
	for _, transition := range []string{"done", "dropped"} {
		for _, mode := range []string{"invisible", "superseded", "marker conflict", "superseded marker conflict"} {
			t.Run(transition+"/"+mode, func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				az := m.az()
				o.now = func() time.Time { return clock }
				publish := func(records ...flow.Transition) publishState {
					t.Helper()
					if _, notes, err := publishRound(t, az, o, mirrorInput(records...)); err != nil {
						t.Fatal(err, notes)
					}
					return mirrorState(t, o)
				}
				m.uncertain, m.hidden = true, true
				r := mirrorRecord(1, 1, "slice_created")
				publish(r)
				m.uncertain = false
				if strings.HasPrefix(mode, "superseded") {
					publish(mirrorRecord(2, 1, "slice_superseded"))
				}
				clock = clock.Add(time.Hour)
				s := publish(flow.Transition{Seq: 3, ItemID: r.ItemID, Ref: r.Ref, Transition: transition})
				w := s.Ambiguous[workFor(r).key()]
				if w.SliceID == "" {
					w = s.Pending[workFor(r).key()]
				}
				if !w.Finalize || !w.LookupOnly || !w.Attempted || !s.MetronomeHealth.HasPending {
					t.Fatal("completion did not retain bounded finalization", s)
				}
				conflict := strings.Contains(mode, "marker conflict")
				if conflict {
					m.hidden = false
					m.items[101]["fields"].(map[string]any)["System.WorkItemType"] = "Other"
				}
				// Each invocation reloads saved state. Invisible children retain work
				// until both limits pass; marker conflicts terminate without more polling.
				for i := 1; i <= 8; i++ {
					clock = clock.Add(6 * time.Hour)
					s = publish()
					queued := len(s.Pending) + len(s.Ambiguous)
					if !conflict && i < 4 {
						if queued != 1 || !s.MetronomeHealth.HasPending {
							t.Fatal("finalization exhausted before both limits", i, s)
						}
						continue
					}
					code := "retry_exhausted"
					if conflict {
						code = "marker_elsewhere"
					}
					if queued != 0 || len(s.Slices) != 0 || s.MetronomeHealth == nil || s.MetronomeHealth.HasPending || !hasMirrorIssue(s, workFor(r).key(), code) || hasMirrorIssue(s, workFor(r).key(), "create_ambiguous") || m.posts != 1 {
						t.Fatal(i, s, m.posts)
					}
					calls := m.calls
					s = publish()
					if m.calls != calls {
						t.Fatal("terminal finalization kept polling", calls, m.calls)
					}
				}
			})
		}
	}
}

func TestMirrorReconciledRetirementStartsFreshRetryWindow(t *testing.T) {
	for _, supersedeFirst := range []bool{false, true} {
		t.Run(fmt.Sprint("supersede before aging=", supersedeFirst), func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			rejectRetirement := false
			retirementAttempts := 0
			o.now = func() time.Time { return clock }
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "PATCH") && slices.Contains(args, "id=101") {
					retirementAttempts++
					if rejectRetirement {
						return nil, newAZExit(1, 500)
					}
				}
				return m.run(ctx, args...)
			}}
			round := 0
			publish := func(records ...flow.Transition) publishState {
				t.Helper()
				round++
				o.RoundID = fmt.Sprint(round)
				if _, notes, err := publishRound(t, az, o, mirrorInput(records...)); err != nil {
					t.Fatal(err, notes)
				}
				return mirrorState(t, o)
			}
			m.uncertain, m.hidden = true, true
			r := mirrorRecord(1, 1, "slice_created")
			publish(r)
			m.uncertain = false
			ageLookup := func(rounds int) publishState {
				t.Helper()
				var s publishState
				for i := 0; i < rounds; i++ {
					clock = clock.Add(24 * time.Hour)
					s = publish()
				}
				return s
			}
			if !supersedeFirst {
				ageLookup(3)
			}
			publish(mirrorRecord(2, 1, "slice_superseded"))
			s := ageLookup(2)
			oldKey := workFor(r).key()
			w := s.Pending[oldKey]
			if !w.Retire || !w.LookupOnly || !w.Attempted || w.ID != 0 || w.Failures != 3 || clock.Sub(time.Unix(w.FirstFailed, 0)) < mirrorRetryMinAge {
				t.Fatal("fixture did not age lookup-only retirement", w)
			}
			next := mirrorRecord(3, 1, "slice_created")
			next.PlanGen, next.SliceCreatedSeq = 2, 3
			s = publish(next)
			nextKey := workFor(next).key()
			if s.Slices[nextKey].ID != 102 || m.posts != 2 {
				t.Fatal(s, m.posts)
			}
			nextPatches := len(m.patches[102])
			m.hidden, rejectRetirement = false, true
			s = publish()
			w = s.Pending[oldKey]
			if w.ID != 101 || !w.Retire || w.Failures != 1 || w.FirstFailed != clock.Unix() || !s.MetronomeHealth.HasPending || !hasMirrorIssue(s, oldKey, "retire_failed") || hasMirrorIssue(s, oldKey, "retry_exhausted") || retirementAttempts != 1 {
				t.Fatal("reconciled retirement inherited lookup failures", w, s, retirementAttempts)
			}
			// Reload the durable binding and retry without another creation or lookup history.
			rejectRetirement = false
			clock = clock.Add(time.Hour)
			s = publish()
			if len(s.Pending)+len(s.Ambiguous) != 0 || len(s.Slices) != 1 || s.Slices[nextKey].ID != 102 || retirementAttempts != 2 || m.posts != 2 || len(m.patches[102]) != nextPatches {
				t.Fatal(s, retirementAttempts, m.posts)
			}
			fields := m.items[101]["fields"].(map[string]any)
			if fields["System.State"] != "Done" || fields["System.Tags"] != "metronome:slice-retired:laptop-a:I3.1:g1" || m.items[102]["fields"].(map[string]any)["System.Tags"] != "metronome:slice:laptop-a:I3.1:g2" {
				t.Fatal(fields, m.items[102])
			}
		})
	}
}

func TestMirrorRetirementLookupNeedsAgeAndRounds(t *testing.T) {
	for _, mode := range []string{"count only", "age only", "backward clock"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			o.now = func() time.Time { return clock }
			m.uncertain, m.hidden = true, true
			r := mirrorRecord(1, 1, "slice_created")
			runMirror(t, m, o, r)
			m.uncertain = false
			o.RoundID = "retire"
			s := runMirror(t, m, o, mirrorRecord(2, 1, "slice_superseded"))
			key := workFor(r).key()
			first := s.Pending[key].FirstFailed
			rounds := 5
			if mode == "age only" {
				rounds = 1
				clock = clock.Add(48 * time.Hour)
			} else if mode == "backward clock" {
				clock = clock.Add(-48 * time.Hour)
			}
			for round := 1; round <= rounds; round++ {
				o.RoundID = fmt.Sprint(round)
				s = runMirror(t, m, o)
				before := s.Pending[key]
				// Completed replay and fresh supersession in the same round retain the allowance.
				s = runMirror(t, m, o, mirrorRecord(2, 1, "slice_superseded"))
				if s.Pending[key].Failures != before.Failures || s.Pending[key].FirstFailed != first {
					t.Fatal(s, before)
				}
				fresh := mirrorRecord(int64(round+2), 1, "slice_superseded")
				if s.completed(fresh) {
					t.Fatal("fresh supersession already acknowledged", s)
				}
				calls := m.calls
				s = runMirror(t, m, o, fresh)
				if !s.completed(fresh) || m.calls <= calls || s.Pending[key].Failures != before.Failures || s.Pending[key].FirstFailed != first {
					t.Fatal("fresh supersession reset the retirement allowance", s, before)
				}
			}
			if len(s.Pending) != 1 || !s.MetronomeHealth.HasPending || hasMirrorIssue(s, key, "retry_exhausted") || m.posts != 1 {
				t.Fatal("retirement exhausted without both thresholds", s, m.posts)
			}
			clock = time.Unix(first, 0).Add(24 * time.Hour)
			for round := 1; round <= 5; round++ {
				o.RoundID = fmt.Sprint("expire-", round)
				s = runMirror(t, m, o)
			}
			if len(s.Pending)+len(s.Ambiguous) != 0 || !hasMirrorIssue(s, key, "retry_exhausted") || m.posts != 1 {
				t.Fatal(s, m.posts)
			}
		})
	}
}
