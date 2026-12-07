package ado

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMirrorUncertainRetirementExhaustsReconciliation(t *testing.T) {
	for _, mode := range []string{"invisible", "lookup failure", "marker conflict"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			failLookup := false
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if failLookup && slices.Contains(args, "wiql") {
					return nil, errors.New("lookup unavailable")
				}
				return m.run(ctx, args...)
			}}
			publish := func(round string, records ...flow.Transition) publishState {
				t.Helper()
				o.RoundID = round
				if _, notes, err := publishRound(t, az, o, mirrorInput(records...)); err != nil {
					t.Fatal(err, notes)
				}
				return mirrorState(t, o)
			}
			m.uncertain, m.hidden = true, true
			r := mirrorRecord(1, 1, "slice_created")
			s := publish("create", r)
			if len(s.Ambiguous) != 1 || m.posts != 1 {
				t.Fatal(s, m.posts)
			}
			m.uncertain = false
			for round := 1; round <= mirrorRetryLimit; round++ {
				if mode == "lookup failure" {
					failLookup = true
				}
				if mode == "marker conflict" {
					m.hidden = false
					m.items[101]["fields"].(map[string]any)["System.WorkItemType"] = "Other"
				}
				// Repeated supersession cannot replenish the fence.
				event := mirrorRecord(int64(round+1), 1, "slice_superseded")
				s = publish(fmt.Sprint(round), event)
				if round < mirrorRetryLimit {
					w := s.Pending[workFor(r).key()]
					if !w.Retire || !w.LookupOnly || !w.Attempted || w.Failures != round {
						t.Fatal(round, s)
					}
				} else if len(s.Pending)+len(s.Ambiguous) != 0 || !hasMirrorIssue(s, workFor(r).key(), "retry_exhausted") || s.MetronomeHealth.HasPending {
					t.Fatal(s)
				}
			}
			calls := m.calls
			failLookup, m.hidden = false, false
			s = publish("idle")
			if m.calls != calls || m.posts != 1 || !hasMirrorIssue(s, workFor(r).key(), "retry_exhausted") {
				t.Fatal(s, m.posts)
			}
		})
	}
}

func TestMirrorUncertainFencesSaturateWithoutLosingCreates(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.MaxChildrenPerItem = 200
	hidden := true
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
	for i := 0; i < mirrorRetryLimit-1; i++ {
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
				az := m.az()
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
				// Each invocation reloads saved state. Finalization preserves lookup history.
				for i := 1; i <= 8; i++ {
					s = publish()
					queued := len(s.Pending) + len(s.Ambiguous)
					remaining := 4
					if strings.HasPrefix(mode, "superseded") {
						remaining = 3
					}
					if !conflict && i < remaining {
						if queued != 1 || !s.MetronomeHealth.HasPending {
							t.Fatal("finalization exhausted before the lookup limit", i, s)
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
		t.Run(fmt.Sprint("supersede before lookups=", supersedeFirst), func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			rejectRetirement := false
			retirementAttempts := 0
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
			lookupRounds := func(rounds int) publishState {
				t.Helper()
				var s publishState
				for i := 0; i < rounds; i++ {
					s = publish()
				}
				return s
			}
			if !supersedeFirst {
				lookupRounds(1)
			}
			publish(mirrorRecord(2, 1, "slice_superseded"))
			s := lookupRounds(1)
			oldKey := workFor(r).key()
			w := s.Pending[oldKey]
			if !w.Retire || !w.LookupOnly || !w.Attempted || w.ID != 0 || w.Failures != map[bool]int{true: 2, false: 3}[supersedeFirst] {
				t.Fatal("fixture did not retain lookup-only retirement", w)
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
			if w.ID != 101 || !w.Retire || w.Failures != 1 || !s.MetronomeHealth.HasPending || !hasMirrorIssue(s, oldKey, "retire_failed") || hasMirrorIssue(s, oldKey, "retry_exhausted") || retirementAttempts != 1 {
				t.Fatal("reconciled retirement inherited lookup failures", w, s, retirementAttempts)
			}
			// Reload the durable binding and retry without another creation or lookup history.
			rejectRetirement = false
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

func TestMirrorRetirementLookupPreservesRoundAllowance(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	lookups := 0
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "wiql") {
			lookups++
		}
		return m.run(ctx, args...)
	}}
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
	key := workFor(r).key()
	seq := int64(1)
	for round := 1; round <= mirrorRetryLimit; round++ {
		o.RoundID = fmt.Sprint(round)
		before := lookups
		for page := 0; page < 3; page++ {
			seq++
			event := mirrorRecord(seq, 1, "slice_superseded")
			s := publish(event)
			if !s.completed(event) || lookups != before+1 {
				t.Fatal("repeated lookup in round", round, page, lookups, before, s)
			}
			if round < mirrorRetryLimit && s.Pending[key].Failures != round {
				t.Fatal(round, s)
			}
			if round == mirrorRetryLimit && (len(s.Pending)+len(s.Ambiguous) != 0 || !hasMirrorIssue(s, key, "retry_exhausted")) {
				t.Fatal(s)
			}
		}
	}
	if m.posts != 1 {
		t.Fatal(m.posts)
	}
}
