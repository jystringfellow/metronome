package ado

import (
	"fmt"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func assertMirrorItemPruned(t *testing.T, s publishState, ref string) {
	t.Helper()
	if _, ok := s.Items[ref]; ok {
		t.Fatal("terminal item retained parent bookkeeping", ref)
	}
	for _, entries := range []map[string]sliceWork{s.Slices, s.Pending, s.Ambiguous} {
		for _, w := range entries {
			if w.Ref == ref {
				t.Fatal("terminal item retained mirroring work", w)
			}
		}
	}
	if h := s.MetronomeHealth; h != nil {
		if _, ok := h.TrackedRefs[ref]; ok {
			t.Fatal("terminal item retained tracked ref", ref)
		}
		for _, issue := range h.Issues {
			if issue.Ref == ref && issue.Code != "completion_unresolved" {
				t.Fatal("terminal item retained issue", issue)
			}
		}
		for _, issue := range h.Omitted {
			if issue.Ref == ref && issue.Code != "completion_unresolved" {
				t.Fatal("terminal item retained omitted issue", issue)
			}
		}
	}
}

func TestMirrorTerminalItemPrunesInvisibleCreate(t *testing.T) {
	for _, transition := range []string{"done", "dropped"} {
		for _, retire := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/retire=%v", transition, retire), func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				o.TypeMapping["Task"]["done"] = "Done"
				m.uncertain, m.hidden = true, true
				created := mirrorRecord(1, 1, "slice_created")
				s := runMirror(t, m, o, created)
				if len(s.Ambiguous) != 1 || m.posts != 1 {
					t.Fatal("fixture has no uncertain create", s, m.posts)
				}
				m.uncertain = false
				runMirror(t, m, o, mirrorRecord(2, 1, "claimed"))
				if retire {
					runMirror(t, m, o, mirrorRecord(3, 1, "slice_superseded"))
				}
				other := mirrorRecord(4, 2, "slice_created")
				other.Ref, other.ItemID = "AB#13", "I4"
				s = runMirror(t, m, o, other)
				s.initMirror(o)
				otherItem := publishedItem{State: "New", Baseline: "metronome"}
				s.Items[other.Ref] = otherItem
				// Cover stored issues, individual overflow and aggregate scopes.
				for i := 0; i < mirrorIssueCap+260; i++ {
					w := workFor(created)
					w.SliceID = fmt.Sprintf("I3.%d", i+10)
					s.issue(w, "create_failed", nil)
				}
				s.issue(workFor(other), "invalid_state", nil)
				storeMirrorState(t, o, s)
				done := flow.Transition{Seq: 5, ItemID: created.ItemID, Ref: created.Ref, Transition: transition}
				s = runMirror(t, m, o, done)
				for _, entries := range []map[string]sliceWork{s.Slices, s.Pending, s.Ambiguous} {
					for _, w := range entries {
						if w.Ref == created.Ref {
							t.Fatal("terminal item retained mirroring work", w)
						}
					}
				}
				h := s.MetronomeHealth
				if h == nil || h.HasPending || len(h.TrackedRefs) != 1 || h.IssuesOverflow != 1 || len(h.Omitted) != 1 {
					t.Fatal("terminal item retained health or erased unrelated issues", h)
				}
				if _, ok := h.TrackedRefs[other.Ref]; !ok {
					t.Fatal("unrelated ref lost", h)
				}
				for _, issue := range h.Issues {
					if issue.Ref != other.Ref && issue.Code != "completion_unresolved" {
						t.Fatal("terminal issue retained", issue)
					}
				}
				for _, issue := range h.Omitted {
					if issue.Ref != other.Ref && issue.Code != "completion_unresolved" {
						t.Fatal("terminal overflow retained", issue)
					}
				}
				if _, ok := s.Items[created.Ref]; ok || len(s.Slices) != 1 || s.Slices[workFor(other).key()].ID == 0 || s.Items[other.Ref].State != otherItem.State {
					t.Fatal("parent cleanup affected another item", s)
				}
				fields := m.items[12]["fields"].(map[string]any)
				if fields["System.Tags"] != "" || fields["System.AssignedTo"] != nil || !s.completed(done) {
					t.Fatal("terminal parent release or progress lost", fields, s)
				}
				calls := m.calls
				// Visibility after terminal cleanup must not restart reconciliation.
				m.hidden = false
				runMirror(t, m, o)
				runMirror(t, m, o, created, done)
				if m.calls != calls || m.posts != 2 {
					t.Fatal("terminal item polled or POSTed again", calls, m.calls, m.posts)
				}
			})
		}
	}
}
