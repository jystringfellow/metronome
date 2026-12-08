package ado

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

// afterRecord is a mirror record whose slice depends on the given post-cutover sibling slices.
func afterRecord(seq int64, slice int, transition string, after ...int) flow.Transition {
	r := mirrorRecord(seq, slice, transition)
	r.SliceAfter = []string{}
	r.SliceAfterSeq = map[string]int64{}
	for _, predecessor := range after {
		id := fmt.Sprintf("I3.%d", predecessor)
		r.SliceAfter = append(r.SliceAfter, id)
		r.SliceAfterSeq[id] = int64(predecessor)
	}
	return r
}

func sliceKey(slice int) string { return workFor(mirrorRecord(1, slice, "slice_created")).key() }

// addHumanLink adds a Dependency-Reverse relation from child to target as a person would in ADO.
func (m *mirrorServer) addHumanLink(o PublishOptions, child, target int) {
	item := m.items[child]
	item["relations"] = append(item["relations"].([]any), map[string]any{"rel": dependencyReverse, "url": workItemURL(o, target)})
	item["rev"] = item["rev"].(int) + 1
}

func TestMirrorPredecessorLinks(t *testing.T) {
	m := newMirrorServer(t)
	m.rejectCycle = true
	o := mirrorOptions(t)
	s := runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created", 1))
	if got := m.predecessorsOf(102); !slices.Equal(got, []int{101}) || !slices.Equal(s.Slices[sliceKey(2)].Predecessors, []int{101}) || len(s.Pending) != 0 {
		t.Fatal(got, s)
	}
	data, _ := json.Marshal(m.items[102]["relations"])
	if !strings.Contains(string(data), workItemURL(o, 101)) || !strings.Contains(string(data), dependencyReverse) {
		t.Fatal(string(data))
	}
	if len(s.Slices[sliceKey(1)].Predecessors) != 0 || len(m.predecessorsOf(101)) != 0 {
		t.Fatal(s.Slices, m.predecessorsOf(101))
	}
	t.Run("unrelated records leave links alone", func(t *testing.T) {
		ops := len(m.relationOps)
		s := runMirror(t, m, o, mirrorRecord(2, 2, "claimed"))
		if len(m.relationOps) != ops || !slices.Equal(s.Slices[sliceKey(2)].Predecessors, []int{101}) {
			t.Fatal(m.relationOps, s.Slices)
		}
	})
	t.Run("an update without predecessors removes the owned link", func(t *testing.T) {
		reads := m.expandReads
		s := runMirror(t, m, o, afterRecord(3, 2, "slice_updated"))
		if len(m.predecessorsOf(102)) != 0 || len(s.Slices[sliceKey(2)].Predecessors) != 0 || m.expandReads <= reads {
			t.Fatal(m.predecessorsOf(102), s.Slices, m.expandReads)
		}
	})
}

func TestMirrorPredecessorDeferred(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.MaxChildrenPerItem = 1
	// Slice 2 binds first; its predecessor slice 1 is created later in the batch and then held by the cap.
	s := runMirror(t, m, o, afterRecord(1, 2, "slice_created", 1), afterRecord(1, 1, "slice_created"))
	successor, predecessor := s.Pending[sliceKey(2)], s.Pending[sliceKey(1)]
	if m.posts != 1 || s.Slices[sliceKey(2)].ID != 101 || !successor.SyncLinks || !slices.Equal(successor.After, []string{"I3.1"}) || successor.ID != 101 || successor.Title != "" || predecessor.ID != 0 {
		t.Fatal(m.posts, s)
	}
	if len(m.predecessorsOf(101)) != 0 || !s.MetronomeHealth.HasPending {
		t.Fatal(m.predecessorsOf(101), s.MetronomeHealth)
	}
	s = runMirror(t, m, o)
	if m.posts != 2 || !slices.Equal(m.predecessorsOf(101), []int{102}) || !slices.Equal(s.Slices[sliceKey(2)].Predecessors, []int{102}) || len(s.Pending) != 0 {
		t.Fatal(m.posts, m.predecessorsOf(101), s)
	}

	t.Run("deferred link work counts toward the operation cap", func(t *testing.T) {
		m := newMirrorServer(t)
		o := mirrorOptions(t)
		runMirror(t, m, o, afterRecord(1, 1, "slice_created"))
		o.MaxChildrenPerItem, o.RoundID = 1, "round-a"
		state := mirrorState(t, o)
		state.Pending = map[string]sliceWork{}
		state.Round = &sliceRound{ID: o.RoundID, Drained: true}
		for i := 0; i < mirrorOperationCap-1; i++ {
			w := sliceWork{Ref: "AB#13", ItemID: "I4", SliceID: fmt.Sprintf("I4.%d", i+1), Gen: 1, Created: 1, Title: "Queued"}
			state.Pending[w.key()] = w
		}
		if err := savePublishState(o.StateFile, state); err != nil {
			t.Fatal(err)
		}
		// Slice 3 binds and leaves link-only work for slice 2, which the cap then holds past the operation cap.
		_, notes, err := publishRound(t, m.az(), o, mirrorInput(afterRecord(2, 3, "slice_created", 2), afterRecord(2, 2, "slice_created")))
		if err == nil || !strings.Contains(err.Error(), "cursor must stay unchanged") {
			t.Fatal(err, notes)
		}
		saved := mirrorState(t, o)
		if saved.Failure != "queue_full" || len(saved.Pending)+len(saved.Ambiguous) != mirrorOperationCap || !saved.Pending[sliceKey(3)].SyncLinks || saved.Pending[sliceKey(3)].ID != 102 {
			t.Fatal(saved.Failure, len(saved.Pending), saved.Pending[sliceKey(3)])
		}
	})
}

func TestMirrorPredecessorPreCutover(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.SliceSince = 1
	r := afterRecord(1, 3, "slice_created", 1, 2)
	r.SliceAfterSeq["I3.2"] = 0
	s := runMirror(t, m, o, r)
	w := s.Slices[sliceKey(3)]
	if w.ID == 0 || len(w.Predecessors) != 0 || len(s.Pending) != 0 || len(m.predecessorsOf(w.ID)) != 0 || len(m.relationOps) != 0 {
		t.Fatal(s, m.relationOps)
	}
	if got := o.predecessors(afterRecord(1, 3, "slice_created", 1, 2, 2, 3)); !slices.Equal(got, []string{"I3.2"}) {
		t.Fatal(got)
	}
}

func TestMirrorPredecessorAmends(t *testing.T) {
	t.Run("a reversed edge between bound slices removes before it adds", func(t *testing.T) {
		m := newMirrorServer(t)
		m.rejectCycle = true
		o := mirrorOptions(t)
		runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created", 1))
		m.addHumanLink(o, 102, 13)
		m.relationOps = nil
		reads := m.expandReads
		_, notes, err := publishRound(t, m.az(), o, mirrorInput(afterRecord(2, 1, "slice_updated", 2), afterRecord(2, 2, "slice_updated")))
		if err != nil {
			t.Fatal(err, notes)
		}
		s := mirrorState(t, o)
		if !slices.Equal(m.relationOps, []string{"remove 102->101 at 1", "add 101->102"}) || m.expandReads <= reads {
			t.Fatal(m.relationOps, m.expandReads)
		}
		if !slices.Equal(m.predecessorsOf(102), []int{13}) || !slices.Equal(m.predecessorsOf(101), []int{102}) || len(s.Slices[sliceKey(2)].Predecessors) != 0 || !slices.Equal(s.Slices[sliceKey(1)].Predecessors, []int{102}) {
			t.Fatal(m.predecessorsOf(101), m.predecessorsOf(102), s.Slices)
		}
		if hasMirrorIssue(s, sliceKey(1), "link_failed") || len(s.Pending) != 0 {
			t.Fatal(s.MetronomeHealth, s.Pending)
		}
	})
	t.Run("removals run in descending relation order", func(t *testing.T) {
		m := newMirrorServer(t)
		o := mirrorOptions(t)
		runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created"), afterRecord(1, 3, "slice_created", 1, 2))
		m.relationOps = nil
		runMirror(t, m, o, afterRecord(2, 3, "slice_updated"))
		patches := m.patches[103]
		last := patches[len(patches)-1]
		if len(last) != 3 || last[1].Path != "/relations/2" || last[2].Path != "/relations/1" || len(m.predecessorsOf(103)) != 0 {
			t.Fatal(last, m.predecessorsOf(103))
		}
	})
	t.Run("a reversed edge between queued slices removes during the drain first", func(t *testing.T) {
		m := newMirrorServer(t)
		m.rejectCycle = true
		o := mirrorOptions(t)
		runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created", 1))
		m.failChildPatch = true
		s := runMirror(t, m, o, afterRecord(2, 1, "slice_updated", 2), afterRecord(2, 2, "slice_updated"))
		if len(s.Pending) != 2 || !s.Pending[sliceKey(1)].SyncLinks || !s.Pending[sliceKey(2)].SyncLinks || !slices.Equal(m.predecessorsOf(102), []int{101}) || len(m.predecessorsOf(101)) != 0 {
			t.Fatal(s.Pending, m.items)
		}
		m.failChildPatch = false
		m.relationOps = nil
		s = runMirror(t, m, o)
		if !slices.Equal(m.relationOps, []string{"remove 102->101 at 1", "add 101->102"}) || len(s.Pending) != 0 || hasMirrorIssue(s, sliceKey(1), "link_failed") {
			t.Fatal(m.relationOps, s)
		}
	})
	t.Run("a link a person added is never recorded or removed", func(t *testing.T) {
		m := newMirrorServer(t)
		o := mirrorOptions(t)
		runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created"))
		m.addHumanLink(o, 102, 101)
		s := runMirror(t, m, o, afterRecord(2, 2, "slice_updated", 1))
		if len(m.relationOps) != 0 || len(s.Slices[sliceKey(2)].Predecessors) != 0 || !slices.Equal(m.predecessorsOf(102), []int{101}) {
			t.Fatal(m.relationOps, s.Slices)
		}
		runMirror(t, m, o, afterRecord(3, 2, "slice_updated"))
		if len(m.relationOps) != 0 || !slices.Equal(m.predecessorsOf(102), []int{101}) {
			t.Fatal(m.relationOps, m.predecessorsOf(102))
		}
	})
}

func TestMirrorPredecessorRejected(t *testing.T) {
	m := newMirrorServer(t)
	m.rejectCycle = true
	o := mirrorOptions(t)
	runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created"))
	// A person links 101 after 102 by hand, so linking 102 after 101 would make a cycle.
	m.addHumanLink(o, 101, 102)
	retitled := afterRecord(2, 1, "slice_updated")
	retitled.SliceTitle = "Renamed"
	s := runMirror(t, m, o, afterRecord(2, 2, "slice_updated", 1), retitled)
	if !hasMirrorIssue(s, sliceKey(2), "link_failed") || len(s.Pending) != 0 || len(s.Slices[sliceKey(2)].Predecessors) != 0 || s.Seq != 2 || s.Failure != "" {
		t.Fatal(s)
	}
	if m.items[101]["fields"].(map[string]any)["System.Title"] != "Renamed" || len(m.predecessorsOf(102)) != 0 {
		t.Fatal(m.items[101])
	}
	t.Run("a later successful link sync clears it", func(t *testing.T) {
		m.items[101]["relations"] = slices.DeleteFunc(slices.Clone(m.items[101]["relations"].([]any)), func(raw any) bool {
			return raw.(map[string]any)["rel"] == dependencyReverse
		})
		s := runMirror(t, m, o, afterRecord(3, 2, "slice_updated", 1))
		if hasMirrorIssue(s, sliceKey(2), "link_failed") || !slices.Equal(m.predecessorsOf(102), []int{101}) || !slices.Equal(s.Slices[sliceKey(2)].Predecessors, []int{101}) {
			t.Fatal(s, m.predecessorsOf(102))
		}
	})
	t.Run("merged clears it", func(t *testing.T) {
		m := newMirrorServer(t)
		m.rejectCycle = true
		o := mirrorOptions(t)
		runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created"))
		m.addHumanLink(o, 101, 102)
		s := runMirror(t, m, o, afterRecord(2, 2, "slice_updated", 1))
		if !hasMirrorIssue(s, sliceKey(2), "link_failed") {
			t.Fatal(s.MetronomeHealth)
		}
		s = runMirror(t, m, o, mirrorRecord(3, 2, "merged"))
		if hasMirrorIssue(s, sliceKey(2), "link_failed") {
			t.Fatal(s.MetronomeHealth)
		}
	})
}

func TestMirrorPredecessorTransientFailures(t *testing.T) {
	for _, status := range []int{412, 409, 503, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			m.linkStatus = []int{status}
			s := runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created", 1))
			w := s.Pending[sliceKey(2)]
			if !w.SyncLinks || w.ID != 102 || hasMirrorIssue(s, sliceKey(2), "link_failed") || !hasMirrorIssue(s, sliceKey(2), "child_update_failed") || len(m.predecessorsOf(102)) != 0 {
				t.Fatal(s)
			}
			s = runMirror(t, m, o)
			if len(s.Pending) != 0 || !slices.Equal(m.predecessorsOf(102), []int{101}) || !slices.Equal(s.Slices[sliceKey(2)].Predecessors, []int{101}) || hasMirrorIssue(s, sliceKey(2), "child_update_failed") {
				t.Fatal(s, m.predecessorsOf(102))
			}
		})
	}
	t.Run("429 holds the round", func(t *testing.T) {
		m := newMirrorServer(t)
		o := mirrorOptions(t)
		o.RoundID = "round-a"
		m.linkStatus = []int{429}
		s := runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created", 1))
		if !s.Pending[sliceKey(2)].SyncLinks || !s.Round.RateLimited || hasMirrorIssue(s, sliceKey(2), "link_failed") || !hasMirrorIssue(s, sliceKey(2), "create_rate_limited") {
			t.Fatal(s)
		}
	})
}

func TestMirrorPredecessorCrashFence(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	m.lostLink = true
	s := runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created", 1))
	if !slices.Equal(m.predecessorsOf(102), []int{101}) || !slices.Equal(s.Slices[sliceKey(2)].Predecessors, []int{101}) || !s.Pending[sliceKey(2)].SyncLinks {
		t.Fatal(m.predecessorsOf(102), s)
	}
	adds := len(m.relationOps)
	s = runMirror(t, m, o)
	if len(m.relationOps) != adds || !slices.Equal(m.predecessorsOf(102), []int{101}) || len(s.Pending) != 0 || !slices.Equal(s.Slices[sliceKey(2)].Predecessors, []int{101}) {
		t.Fatal(m.relationOps, s)
	}
	runMirror(t, m, o, afterRecord(2, 2, "slice_updated"))
	if len(m.predecessorsOf(102)) != 0 {
		t.Fatal(m.predecessorsOf(102))
	}
}

func TestMirrorPredecessorStateCompatibility(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	runMirror(t, m, o, afterRecord(1, 1, "slice_created"))
	data, err := os.ReadFile(o.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"predecessors"`, `"after"`, `"sync_links"`} {
		if strings.Contains(string(data), field) {
			t.Fatal(field, string(data))
		}
	}
	// A binding saved before predecessor links existed still loads and keeps publishing.
	s := runMirror(t, m, o, mirrorRecord(2, 1, "claimed"))
	if w := s.Slices[sliceKey(1)]; w.ID != 101 || w.Predecessors != nil || w.After != nil || w.SyncLinks {
		t.Fatal(w)
	}
}

func TestMirrorPredecessorRefusedRemoval(t *testing.T) {
	refused := func(t *testing.T, m *mirrorServer, s publishState) {
		t.Helper()
		if !hasMirrorIssue(s, sliceKey(2), "link_failed") || !slices.Equal(s.Slices[sliceKey(2)].Predecessors, []int{101}) || !slices.Equal(m.predecessorsOf(102), []int{101}) {
			t.Fatal(s.MetronomeHealth, s.Slices, m.predecessorsOf(102))
		}
	}
	t.Run("slice_updated", func(t *testing.T) {
		m := newMirrorServer(t)
		o := mirrorOptions(t)
		runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created", 1))
		m.linkStatus = []int{400}
		s := runMirror(t, m, o, afterRecord(2, 2, "slice_updated"))
		refused(t, m, s)
		if s.Seq != 2 || s.Failure != "" || len(s.Pending) != 0 || len(m.linkStatus) != 0 {
			t.Fatal(s, m.linkStatus)
		}
	})
	t.Run("drain", func(t *testing.T) {
		m := newMirrorServer(t)
		o := mirrorOptions(t)
		runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created", 1))
		m.failChildPatch = true
		s := runMirror(t, m, o, afterRecord(2, 2, "slice_updated"))
		if !s.Pending[sliceKey(2)].SyncLinks || s.Seq != 2 {
			t.Fatal(s)
		}
		m.failChildPatch = false
		m.linkStatus = []int{400}
		s = runMirror(t, m, o)
		refused(t, m, s)
		if s.Failure != "" || len(s.Pending) != 0 || len(m.linkStatus) != 0 {
			t.Fatal(s, m.linkStatus)
		}
	})
}

func TestMirrorPredecessorSupersededUpdateRemovesFirst(t *testing.T) {
	m := newMirrorServer(t)
	m.rejectCycle = true
	o := mirrorOptions(t)
	runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created", 1))
	m.relationOps = nil
	// The amend reverses the edge, and slice 2 is superseded later in the batch.
	reversed := afterRecord(2, 2, "slice_updated")
	reversed.Superseded = true
	superseded := mirrorRecord(3, 2, "slice_superseded")
	superseded.Superseded = true
	s := runMirror(t, m, o, afterRecord(2, 1, "slice_updated", 2), reversed, superseded)
	if len(m.relationOps) < 2 || m.relationOps[0] != "remove 102->101 at 1" || m.relationOps[1] != "add 101->102" {
		t.Fatal(m.relationOps)
	}
	if hasMirrorIssue(s, sliceKey(1), "link_failed") || !slices.Equal(m.predecessorsOf(101), []int{102}) || !slices.Equal(s.Slices[sliceKey(1)].Predecessors, []int{102}) {
		t.Fatal(s.MetronomeHealth, s.Slices, m.predecessorsOf(101))
	}
}

// A replay after queue_full drains link-only work whose predecessor's slice_created record was never admitted; the
// link must wait for that record and then land, not be dropped as gone.
func TestMirrorPredecessorReplayAfterSaturation(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.MaxChildrenPerItem, o.RoundID = 1, "round-a"
	state := publishState{SliceType: o.SliceType, Config: o.SliceType, Pending: map[string]sliceWork{}, Round: &sliceRound{ID: o.RoundID, Drained: true}}
	for i := 0; i < mirrorOperationCap-2; i++ {
		w := sliceWork{Ref: "AB#13", ItemID: "I4", SliceID: fmt.Sprintf("I4.%d", i+1), Gen: 1, Created: 1, Title: "Queued"}
		state.Pending[w.key()] = w
	}
	if err := savePublishState(o.StateFile, state); err != nil {
		t.Fatal(err)
	}
	records := mirrorInput(afterRecord(1, 1, "slice_created", 3), afterRecord(1, 2, "slice_created"), afterRecord(1, 3, "slice_created"))
	if _, notes, err := publishRound(t, m.az(), o, records); err == nil || !strings.Contains(err.Error(), "queue_full") {
		t.Fatal(err, notes)
	}
	saved := mirrorState(t, o)
	if w := saved.Pending[sliceKey(1)]; !w.SyncLinks || w.ID != 101 || !slices.Equal(w.After, []string{"I3.3"}) || saved.Failure != "queue_full" {
		t.Fatal(saved.Failure, w)
	}
	if _, ok := saved.Pending[sliceKey(3)]; ok {
		t.Fatal("slice 3 was admitted before saturation")
	}
	// Replay the same input in a new round with room for every create.
	o.MaxChildrenPerItem, o.RoundID = 200, "round-b"
	if _, notes, err := publishRound(t, m.az(), o, records); err != nil {
		t.Fatal(err, notes)
	}
	s := mirrorState(t, o)
	third := s.Slices[sliceKey(3)].ID
	if third == 0 || len(s.Pending) != 0 || s.Failure != "" {
		t.Fatal(s)
	}
	if !slices.Equal(m.predecessorsOf(101), []int{third}) || !slices.Equal(s.Slices[sliceKey(1)].Predecessors, []int{third}) {
		t.Fatal(m.predecessorsOf(101), s.Slices[sliceKey(1)])
	}
}

// A child that vanished before the drain's removal pre-pass ends its key there; the drain must not then apply a zero
// work, which would look up an empty marker and leave a bogus "//g0" entry or issue.
func TestMirrorPredecessorDrainMissingChild(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created", 1))
	m.failChildPatch = true
	if s := runMirror(t, m, o, afterRecord(2, 2, "slice_updated")); !s.Pending[sliceKey(2)].SyncLinks {
		t.Fatal(s.Pending)
	}
	m.failChildPatch = false
	delete(m.items, 102)
	var lookups int
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "wiql") {
			lookups++
		}
		return m.run(ctx, args...)
	}}
	if _, notes, err := publishRound(t, az, o, mirrorInput()); err != nil {
		t.Fatal(err, notes)
	}
	s := mirrorState(t, o)
	if lookups != 0 || !hasMirrorIssue(s, sliceKey(2), "child_missing") || len(s.Pending) != 0 || len(s.Ambiguous) != 0 {
		t.Fatal(lookups, s)
	}
	for _, issue := range s.MetronomeHealth.Issues {
		if issue.Key == "//g0" {
			t.Fatal(s.MetronomeHealth.Issues)
		}
	}
}

// A child moved to another project, retyped or reparented keeps its relations: removal ends as marker_elsewhere
// without a PATCH.
func TestMirrorPredecessorRemovalMarkerElsewhere(t *testing.T) {
	for _, tc := range []struct {
		name  string
		field string
		value any
	}{
		{"project", "System.TeamProject", "other"},
		{"type", "System.WorkItemType", "Bug"},
		{"parent", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created", 1))
			if tc.field != "" {
				m.items[102]["fields"].(map[string]any)[tc.field] = tc.value
			} else {
				for _, raw := range m.items[102]["relations"].([]any) {
					if rel := raw.(map[string]any); rel["rel"] == "System.LinkTypes.Hierarchy-Reverse" {
						rel["url"] = workItemURL(o, 13)
					}
				}
			}
			patches := len(m.patches[102])
			s := runMirror(t, m, o, afterRecord(2, 2, "slice_updated"))
			if len(m.patches[102]) != patches || !slices.Equal(m.predecessorsOf(102), []int{101}) || !hasMirrorIssue(s, sliceKey(2), "marker_elsewhere") {
				t.Fatal(m.patches[102][patches:], m.predecessorsOf(102), s.MetronomeHealth)
			}
			if _, ok := s.Slices[sliceKey(2)]; ok {
				t.Fatal(s.Slices)
			}
		})
	}
}

func TestMirrorPayloadConflictBeforePredecessorSync(t *testing.T) {
	for _, status := range []int{409, 412} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			runMirror(t, m, o, afterRecord(1, 1, "slice_created"), afterRecord(1, 2, "slice_created"), afterRecord(1, 3, "slice_created", 1))
			m.addHumanLink(o, 103, 13)
			patches := 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "id=103") && slices.Contains(args, "PATCH") {
					patches++
					data, err := os.ReadFile(args[slices.Index(args, "--in-file")+1])
					if err != nil {
						t.Fatal(err)
					}
					var ops []patchOp
					if err := json.Unmarshal(data, &ops); err != nil {
						t.Fatal(err)
					}
					if len(ops) < 2 || ops[0].Path != "/rev" || ops[0].Value != float64(m.items[103]["rev"].(int)) {
						t.Fatal("stale revision", string(data), m.items[103])
					}
					if patches == 1 {
						m.addHumanLink(o, 103, 12)
						return nil, revisionFailure(fmt.Sprint(status))
					}
					if patches == 2 && ops[1].Path != "/fields/System.Title" || patches == 3 && !linkOp(ops[1]) {
						t.Fatal(ops)
					}
				}
				return m.run(ctx, args...)
			}}
			r := afterRecord(2, 3, "slice_updated", 1, 2)
			r.SliceTitle = "Revised child"
			if _, notes, err := publishRound(t, az, o, mirrorInput(r)); err != nil {
				t.Fatal(err, notes)
			}
			s := mirrorState(t, o)
			got := m.predecessorsOf(103)
			slices.Sort(got)
			if patches != 3 || !slices.Equal(got, []int{12, 13, 101, 102}) || !slices.Equal(s.Slices[sliceKey(3)].Predecessors, []int{101, 102}) || len(s.Pending) != 0 || m.items[103]["fields"].(map[string]any)["System.Title"] != r.SliceTitle {
				t.Fatal(patches, got, s, m.items[103])
			}
		})
	}
}
