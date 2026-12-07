package ado

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMirrorDeferredFinalizationPrunesAggregateDiagnostics(t *testing.T) {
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
			if _, _, err := publishRound(t, az, o, mirrorInput(done)); err != nil {
				t.Fatal(err)
			}
			s = mirrorState(t, o)
			queued := s.Pending[workFor(r).key()]
			if queued.SliceID == "" {
				queued = s.Ambiguous[workFor(r).key()]
			}
			if len(s.Pending)+len(s.Ambiguous) != 1 || !queued.Finalize || !s.MetronomeHealth.HasPending {
				t.Fatal(s)
			}
			// Repeated held invocations reload serialized cleanup metadata too.
			for i := 0; i < 2; i++ {
				if _, _, err := publishRound(t, az, o, ""); err != nil {
					t.Fatal(err)
				}
			}
			m.hidden, m.uncertain = false, false
			s = runMirror(t, m, o)
			if len(s.Slices)+len(s.Pending)+len(s.Ambiguous) != 0 || m.posts != 1 {
				t.Fatal(s, m.posts)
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
			calls := m.calls
			s = runMirror(t, m, o)
			if m.calls != calls || s.MetronomeHealth.IssuesOverflow != 8 {
				t.Fatal("idle cleanup is not stable", s, m.calls, calls)
			}
			fields := m.items[101]["fields"].(map[string]any)
			if fields["System.State"] != "Done" {
				t.Fatal(fields)
			}
		})
	}
}

func TestMirrorDeferredRetirementPreservesNewAggregateIssues(t *testing.T) {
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
	if _, _, err := publishRound(t, az, o, mirrorInput(done)); err != nil {
		t.Fatal(err)
	}
	// Reject the tag-only fallback on the next round, after invalid State was noted.
	patches := 0
	az.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "workitems") && slices.Contains(args, "PATCH") {
			patches++
			if patches == 2 {
				return nil, azReason("Forbidden")
			}
		}
		return m.run(ctx, args...)
	}
	o.RoundID = "fallback held"
	if _, _, err := publishRound(t, az, o, ""); err != nil {
		t.Fatal(err)
	}
	s = mirrorState(t, o)
	if patches != 2 || len(s.Pending) != 1 {
		t.Fatal(patches, s)
	}
	o.RoundID = "recovered"
	s = runMirror(t, m, o)
	if len(s.Slices)+len(s.Pending)+len(s.Ambiguous) != 0 {
		t.Fatal(s)
	}
	rejected := 0
	for _, issue := range s.MetronomeHealth.Omitted {
		if issue.Ref == r.Ref {
			if issue.Code != "invalid_state" {
				t.Fatal("resolved hold remains", issue)
			}
			rejected += issue.Count
		}
	}
	// Both new State rejections survive; the 300 pre-completion reports are gone.
	if rejected != 2 || s.MetronomeHealth.IssuesOverflow != 300-mirrorIssueCap+2 {
		t.Fatal(rejected, s.MetronomeHealth)
	}
	calls := m.calls
	s = runMirror(t, m, o)
	if m.calls != calls || s.MetronomeHealth.IssuesOverflow != 300-mirrorIssueCap+2 {
		t.Fatal(s)
	}
}
