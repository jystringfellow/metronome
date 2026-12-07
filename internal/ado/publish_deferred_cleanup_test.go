package ado

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMirrorTerminalCleanupPrunesHeldAggregateDiagnostics(t *testing.T) {
	for _, mode := range []string{"ambiguous", "bound", "retirement"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.TypeMapping["Task"]["done"] = "Done"
			r := mirrorRecord(1, 1, "slice_created")
			if mode != "bound" {
				m.uncertain, m.hidden = true, true
			}
			s := runMirror(t, m, o, r)
			if mode == "retirement" {
				s = runMirror(t, m, o, mirrorRecord(2, 1, "slice_superseded"))
			}
			s.initMirror(o)
			for i := 2; i <= 301; i++ {
				issue := workFor(r)
				issue.SliceID = fmt.Sprintf("I3.%d", i)
				s.issue(issue, "create_failed", nil)
			}
			other := workFor(r)
			other.Ref = "AB#13"
			other.ItemID = "I4"
			for i := 1; i <= 8; i++ {
				other.SliceID = fmt.Sprintf("I4.%d", i)
				s.issue(other, "create_failed", nil)
			}
			storeMirrorState(t, o, s)
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "wiql") || (slices.Contains(args, "workitems") && slices.Contains(args, "GET")) {
					return nil, azReason("Unauthorized")
				}
				return m.run(ctx, args...)
			}}
			done := flow.Transition{Seq: 3, ItemID: r.ItemID, Ref: r.Ref, Transition: "done"}
			_, _, err := publishRound(t, az, o, mirrorInput(done))
			if mode == "bound" {
				if err == nil {
					t.Fatal("held known child completion acknowledged")
				}
				s = mirrorState(t, o)
				if s.completed(done) || len(s.Pending) != 1 || !s.MetronomeHealth.HasPending {
					t.Fatal("held completion lost", s)
				}
				// A repeated hold cannot acknowledge completion or lose its work.
				if _, _, err := publishRound(t, az, o, mirrorInput(done)); err == nil {
					t.Fatal("repeated hold acknowledged")
				}
				s = runMirror(t, m, o, done)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				s = mirrorState(t, o)
			}
			assertMirrorItemPruned(t, s, r.Ref)
			calls := m.calls
			// Neither repeated holds nor later marker visibility revive terminal work.
			for i := 0; i < 2; i++ {
				if _, _, err := publishRound(t, az, o, ""); err != nil {
					t.Fatal(err)
				}
			}
			m.hidden, m.uncertain = false, false
			s = runMirror(t, m, o)
			if m.calls != calls || len(s.Slices)+len(s.Pending)+len(s.Ambiguous) != 0 || m.posts != 1 {
				t.Fatal(s, m.posts, calls, m.calls)
			}
			h := s.MetronomeHealth
			if h == nil || h.IssuesOverflow != 8 || len(h.TrackedRefs) != 1 {
				t.Fatal("completed item's aggregate diagnostics leaked after deferred finalization", h)
			}
			if _, ok := h.TrackedRefs[other.Ref]; !ok {
				t.Fatal(h)
			}
			for _, issue := range h.Omitted {
				if issue.Ref != other.Ref {
					t.Fatal(issue)
				}
			}
			for _, issue := range h.Issues {
				if issue.Ref != other.Ref {
					t.Fatal(issue)
				}
			}
			calls = m.calls
			s = runMirror(t, m, o)
			if m.calls != calls || s.MetronomeHealth.IssuesOverflow != 8 {
				t.Fatal("idle cleanup is not stable", s, m.calls, calls)
			}
			fields := m.items[101]["fields"].(map[string]any)
			wantState := "New"
			if mode == "bound" {
				wantState = "Done"
			}
			if fields["System.State"] != wantState {
				t.Fatal(fields)
			}
		})
	}
}

func TestMirrorTerminalCleanupPrunesDeferredRetirementScopes(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.RoundID = "completion"
	r := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, r)
	s.initMirror(o)
	w := s.Slices[workFor(r).key()]
	w.Retire = true
	s.Pending[w.key()] = w
	o.TypeMapping["Task"]["dropped"] = "Invalid"
	m.invalid = true
	// Fill individual issue identities with another item, forcing every old and
	// new rejection on this item into the same aggregate scope.
	for _, ref := range []string{"AB#13", r.Ref} {
		for i := 1; i <= 300; i++ {
			issue := workFor(r)
			issue.Ref = ref
			issue.SliceID = fmt.Sprintf("I3.%d", i)
			s.issue(issue, "invalid_state", nil)
		}
	}
	s.Round.Drained = true
	storeMirrorState(t, o, s)
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "workitems") && slices.Contains(args, "GET") {
			return nil, azReason("Unauthorized")
		}
		return m.run(ctx, args...)
	}}
	done := flow.Transition{Seq: 2, ItemID: r.ItemID, Ref: r.Ref, Transition: "done"}
	if _, _, err := publishRound(t, az, o, mirrorInput(done)); err == nil {
		t.Fatal("held retirement completion acknowledged")
	}
	s = mirrorState(t, o)
	if s.completed(done) || len(s.Pending) != 1 || !s.MetronomeHealth.HasPending {
		t.Fatal("held retirement lost", s)
	}
	o.RoundID = "recovered"
	s = runMirror(t, m, o, done)
	assertMirrorItemPruned(t, s, r.Ref)
	if s.MetronomeHealth == nil || s.MetronomeHealth.IssuesOverflow != 300-mirrorIssueCap {
		t.Fatal("unrelated item's diagnostics changed", s.MetronomeHealth)
	}
	calls := m.calls
	o.RoundID = "recovered"
	s = runMirror(t, m, o)
	assertMirrorItemPruned(t, s, r.Ref)
	if m.calls != calls {
		t.Fatal("terminal retirement retried", calls, m.calls)
	}
}
