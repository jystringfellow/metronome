package ado

import (
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func storeMirrorState(t *testing.T, o PublishOptions, s publishState) {
	t.Helper()
	if err := savePublishState(o.StateFile, s); err != nil {
		t.Fatal(err)
	}
}

func TestMirrorBoundRetryPreservesAllUpdates(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	created := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, created)
	id := s.Slices[workFor(created).key()].ID
	m.failChildPatch = true
	pr := mirrorRecord(2, 1, "pr_open")
	pr.PR = &flow.TransitionPR{Repo: "acme/app", Number: 42}
	title := mirrorRecord(3, 1, "slice_updated")
	title.SliceTitle = "Final title"
	merged := mirrorRecord(4, 1, "merged")
	s = runMirror(t, m, o, pr, title, merged)
	pending := s.Pending[workFor(created).key()]
	if pending.Title != "Final title" || pending.State != "Done" || !slices.Contains(pending.Links, "https://github.com/acme/app/pull/42") {
		t.Fatal(pending)
	}
	m.failChildPatch = false
	s = runMirror(t, m, o)
	fields := m.items[id]["fields"].(map[string]any)
	if len(s.Pending) != 0 || fields["System.Title"] != "Final title" || fields["System.State"] != "Done" || len(m.items[id]["relations"].([]any)) != 2 {
		t.Fatal(s, fields, m.items[id])
	}
}

func TestMirrorDrainDoesNotApplyCurrentPageBackwards(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	m.hold = 429
	created := mirrorRecord(1, 1, "slice_created")
	runMirror(t, m, o, created)
	m.hold = 0
	m.rejectBackward = true
	claim := mirrorRecord(2, 1, "claimed")
	first := mirrorRecord(3, 1, "slice_updated")
	first.SliceTitle = "First title"
	last := mirrorRecord(4, 1, "slice_updated")
	last.SliceTitle = "Last title"
	merged := mirrorRecord(5, 1, "merged")
	s := runMirror(t, m, o, claim, first, last, merged)
	if m.backwards != 0 || hasMirrorIssue(s, workFor(created).key(), "invalid_state") {
		t.Fatal(m.backwards, s.MetronomeHealth)
	}
	id := s.Slices[workFor(created).key()].ID
	var titles []string
	for _, patch := range m.patches[id] {
		for _, op := range patch {
			if op.Path == "/fields/System.Title" {
				titles = append(titles, op.Value.(string))
			}
		}
	}
	if !slices.Equal(titles, []string{"First title", "Last title"}) || m.items[id]["fields"].(map[string]any)["System.State"] != "Done" {
		t.Fatal(titles, m.items[id])
	}
}

func TestMirrorDepartureUsesAdoptionWatermarkEverywhere(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	r := mirrorRecord(30, 1, "slice_created")
	r.AdoptedSeq = 10
	r.SliceCreatedSeq = 30
	s := runMirror(t, m, o, r)
	s.initMirror(o)
	w := workFor(r)
	s.Pending[w.key()] = w
	s.Ambiguous[w.key()] = w
	s.Items[w.Ref] = publishedItem{AdoptedSeq: 10}
	s.issue(w, "create_failed", nil)
	storeMirrorState(t, o, s)
	o.AdoptedAway = map[string]int64{w.Ref: 20}
	before := m.calls
	s = runMirror(t, m, o)
	if m.calls != before || len(s.Slices)+len(s.Pending)+len(s.Ambiguous)+len(s.Items) != 0 || s.MetronomeHealth != nil {
		t.Fatal(s, m.calls, before)
	}
	runMirror(t, m, o)
	if m.calls != before {
		t.Fatal("idle departure kept requesting provider work")
	}
	// Equality leaves every retained category at a watermark that does not request housekeeping.
	o.AdoptedAway = nil
	r.Seq = 31
	r.PlanGen = 2
	r.AdoptedSeq = 40
	r.SliceCreatedSeq = 50
	s = runMirror(t, m, o, r)
	o.AdoptedAway = map[string]int64{r.Ref: 40}
	s = runMirror(t, m, o)
	if s.MetronomeHealth.TrackedRefs[r.Ref] != 40 || o.AdoptedAway[r.Ref] > s.MetronomeHealth.TrackedRefs[r.Ref] {
		t.Fatal(s)
	}
}

func TestMirrorSpeculativeIssueOverflow(t *testing.T) {
	for _, outcome := range []string{"success", "definite", "uncertain"} {
		t.Run(outcome, func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			s := mirrorState(t, o)
			s.initMirror(o)
			for i := 1; i <= mirrorIssueCap; i++ {
				s.issue(workFor(mirrorRecord(int64(i), i+10, "pr_open")), "child_missing", nil)
			}
			s.MetronomeHealth.IssuesOverflow = 7
			storeMirrorState(t, o, s)
			if outcome == "definite" {
				m.hold = 400
			}
			if outcome == "uncertain" {
				m.uncertain = true
			}
			s = runMirror(t, m, o, mirrorRecord(1, 1, "slice_created"))
			want := 7
			if outcome != "success" {
				want++
			}
			if s.MetronomeHealth.IssuesOverflow != want {
				t.Fatal(outcome, s.MetronomeHealth.IssuesOverflow, want)
			}
		})
	}
}

func TestMirrorSaturationDiagnosticsAreClean(t *testing.T) {
	for _, code := range []string{"queue_full", "state_budget"} {
		t.Run(code, func(t *testing.T) {
			o := mirrorOptions(t)
			s := mirrorState(t, o)
			s.initMirror(o)
			if code == "state_budget" {
				s.Items["AB#13"] = publishedItem{Linked: []string{strings.Repeat("x", mirrorStateBudget-1024)}}
			}
			p := slicePublisher{o: o, state: s, durable: clonePublishState(s), notes: io.Discard}
			if err := p.saturated(code); err == nil {
				t.Fatal("expected saturation")
			}
			s = mirrorState(t, o)
			h := s.MetronomeHealth
			if h.IssuesOverflow != 0 || len(h.Issues) != 1 || h.Issues[0].Key != "" || h.Issues[0].Summary != code {
				t.Fatal(h)
			}
		})
	}
}

func TestMirrorRetirementInvalidStateRemainsVisible(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	r := mirrorRecord(1, 1, "slice_created")
	runMirror(t, m, o, r)
	o.TypeMapping["Task"]["dropped"] = "Invalid"
	m.invalid = true
	s := runMirror(t, m, o, mirrorRecord(2, 1, "slice_superseded"))
	if len(s.Slices)+len(s.Pending) != 0 || !hasMirrorIssue(s, workFor(r).key(), "invalid_state") {
		t.Fatal(s)
	}
	s = runMirror(t, m, o)
	if !hasMirrorIssue(s, workFor(r).key(), "invalid_state") {
		t.Fatal(s)
	}
}

func TestMirrorBoundIdentityAndRetirementReadFailures(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	r := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, r)
	id := s.Slices[workFor(r).key()].ID
	m.items[id]["fields"].(map[string]any)["System.TeamProject"] = "other"
	title := mirrorRecord(2, 1, "slice_updated")
	title.SliceTitle = "Changed"
	s = runMirror(t, m, o, title)
	if len(m.patches[id]) != 0 || !hasMirrorIssue(s, workFor(r).key(), "marker_elsewhere") {
		t.Fatal(s, m.patches[id])
	}
	m.items[id]["fields"].(map[string]any)["System.TeamProject"] = "acme"
	s = runMirror(t, m, o)
	if hasMirrorIssue(s, workFor(r).key(), "marker_elsewhere") || m.items[id]["fields"].(map[string]any)["System.Title"] != "Changed" {
		t.Fatal(s)
	}
	m.failChildFetch = true
	s = runMirror(t, m, o, mirrorRecord(3, 1, "slice_superseded"))
	if !hasMirrorIssue(s, workFor(r).key(), "retire_failed") || len(s.Pending) != 1 {
		t.Fatal(s)
	}
	m.failChildFetch = false
	s = runMirror(t, m, o)
	if len(s.Pending)+len(s.Slices) != 0 {
		t.Fatal(s)
	}
}

func TestMirrorNeverAttemptedLookupRetirementFinishesWhenAbsent(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	s := mirrorState(t, o)
	s.initMirror(o)
	w := workFor(mirrorRecord(1, 1, "pr_open"))
	w.LookupOnly = true
	s.Pending[w.key()] = w
	storeMirrorState(t, o, s)
	s = runMirror(t, m, o, mirrorRecord(2, 1, "slice_superseded"))
	if len(s.Pending)+len(s.Ambiguous) != 0 || s.MetronomeHealth != nil || m.posts != 0 {
		t.Fatal(s, m.posts)
	}
}

func TestMirrorCompletionPrunesAllTracking(t *testing.T) {
	for _, transition := range []string{"done", "dropped"} {
		t.Run(transition, func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			o.MaxChildrenPerItem = 1
			o.RoundID = "same"
			r := mirrorRecord(1, 1, "slice_created")
			s := runMirror(t, m, o, r)
			s.initMirror(o)
			s.Items[r.Ref] = publishedItem{AdoptedSeq: 1}
			w := workFor(mirrorRecord(1, 2, "slice_created"))
			s.Pending[w.key()] = w
			w = workFor(mirrorRecord(1, 3, "slice_created"))
			w.LookupOnly = true
			w.Attempted = true
			s.Ambiguous[w.key()] = w
			s.issue(w, "create_ambiguous", nil)
			storeMirrorState(t, o, s)
			s = runMirror(t, m, o, flow.Transition{Seq: 2, ItemID: "I3", Ref: r.Ref, Transition: transition})
			if len(s.Items)+len(s.Slices)+len(s.Pending)+len(s.Ambiguous) != 0 || s.MetronomeHealth != nil {
				t.Fatal(s)
			}
		})
	}
}

func TestMirrorInvocationCapResetsWithoutRound(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.MaxChildrenPerItem = 1
	s := runMirror(t, m, o, mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created"), mirrorRecord(3, 3, "slice_created"))
	if m.posts != 1 || len(s.Pending) != 2 {
		t.Fatal(m.posts, s)
	}
	s = runMirror(t, m, o)
	if m.posts != 2 || len(s.Pending) != 1 {
		t.Fatal(m.posts, s)
	}
	s = runMirror(t, m, o)
	if m.posts != 3 || len(s.Pending) != 0 {
		t.Fatal(m.posts, s)
	}
}

func TestMirrorSpacedTypeTakeoverAndUnrelatedTags(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	m.childType = "Product Backlog Item"
	o.SliceType = m.childType
	o.TypeMapping = map[string]map[string]string{m.childType: {"claimed": "Doing", "dropped": "Done"}}
	parent := m.items[12]["fields"].(map[string]any)
	parent["System.AssignedTo"] = map[string]string{"uniqueName": "owner@example.com"}
	parent["System.State"] = "Active"
	o.TakeAssigned = []string{"owner@example.com"}
	r := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, r)
	claim := mirrorRecord(2, 1, "claimed")
	claim.Takeover = &flow.Takeover{Assignee: "owner@example.com", State: "Active"}
	s = runMirror(t, m, o, claim)
	if !s.Items[r.Ref].Taken {
		t.Fatal("takeover was not retained", s.Items[r.Ref])
	}
	for _, patch := range m.patches[12] {
		for _, op := range patch {
			if op.Path == "/fields/System.State" || op.Path == "/fields/System.AssignedTo" {
				t.Fatal("takeover overwrote human fields", patch)
			}
		}
	}
	id := s.Slices[workFor(r).key()].ID
	child := m.items[id]["fields"].(map[string]any)
	child["System.Tags"] = child["System.Tags"].(string) + "; team:example"
	runMirror(t, m, o, mirrorRecord(3, 1, "slice_superseded"))
	if !strings.Contains(child["System.Tags"].(string), "team:example") || !strings.Contains(child["System.Tags"].(string), "metronome:slice-retired:") {
		t.Fatal(child)
	}
}

func TestMirrorSpaceFreeingCompletionAndLifecycleReservation(t *testing.T) {
	for _, transition := range []string{"done", "dropped", "slice_updated"} {
		t.Run(transition, func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			r := mirrorRecord(1, 1, "slice_created")
			s := runMirror(t, m, o, r)
			s.Items["AB#12"] = publishedItem{Linked: []string{"padding"}}
			// Fill with accounted parent bookkeeping, leaving less than a synthetic parent would need.
			s.Seq = 2
			s.Completed = []string{"I3//a"}
			s.health()
			data, _ := json.Marshal(s)
			entry := s.Items["AB#12"]
			entry.Linked[0] = strings.Repeat("x", mirrorStateBudget-len(data)+len("padding")-40)
			s.Items["AB#12"] = entry
			storeMirrorState(t, o, s)
			event := flow.Transition{Seq: 2, ItemID: "I3", Ref: "AB#12", Transition: transition}
			if transition == "slice_updated" {
				o.SliceSince = 1
				event = mirrorRecord(2, 1, transition)
				event.SliceTitle = ""
			}
			s = runMirror(t, m, o, event)
			if transition != "slice_updated" && len(s.Items)+len(s.Slices) != 0 {
				t.Fatal(s)
			}
		})
	}
}

func TestMirrorQueueFullHeadroomCanDrainNearByteBudget(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.RoundID = "recovery"
	o.MaxChildrenPerItem = 1000
	r := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, r)
	s.initMirror(o)
	for i := 1; i <= mirrorOperationCap; i++ {
		w := workFor(mirrorRecord(int64(i), i, "slice_created"))
		w.Title = strings.Repeat("界", 255)
		if i == 1 {
			w.ID = s.Slices[w.key()].ID
			w.State = "Doing"
		}
		s.Pending[w.key()] = w
	}
	s.Items["AB#13"] = publishedItem{Linked: []string{"padding"}}
	s.health()
	data, _ := json.Marshal(s)
	entry := s.Items["AB#13"]
	entry.Linked[0] = strings.Repeat("x", mirrorStateBudget-len(data)+len("padding")-2)
	s.Items["AB#13"] = entry
	p := slicePublisher{o: o, state: s, durable: clonePublishState(s), notes: io.Discard}
	if err := p.saturated("queue_full"); err == nil {
		t.Fatal("expected saturation")
	}
	data, _ = os.ReadFile(o.StateFile)
	saved := mirrorState(t, o)
	if saved.MetronomeHealth.IssuesOverflow != 0 {
		t.Fatal("saturation diagnostic was counted as an omitted slice issue", saved.MetronomeHealth)
	}
	if len(data) <= mirrorStateBudget || len(data) > flow.MaxPublisherState {
		t.Fatal("fixture must exercise diagnostic headroom", len(data))
	}
	s = runMirror(t, m, o)
	if len(s.Pending) != 0 || len(s.Slices) != 100 || s.Failure != "" || m.posts != 100 {
		t.Fatal(len(s.Pending), len(s.Slices), s.Failure, m.posts)
	}
}

func TestAZBroaderStatusClassificationOnlyOnCreate(t *testing.T) {
	data := []byte("HTTP 403 and HTTP 400")
	if classifyAZStatus(data) != 403 || classifyAZInvocationStatus(data, []string{"--resource", "workitems", "--http-method", "PATCH"}) != 403 {
		t.Fatal("parent classification changed")
	}
	if classifyAZInvocationStatus(data, []string{"--resource", "workitems", "--http-method", "POST"}) != 0 {
		t.Fatal("conflicting create diagnostics must be uncertain")
	}
	if classifyAZStatus([]byte("HTTP 400")) != 0 || classifyAZInvocationStatus([]byte("HTTP 400"), []string{"--resource", "workitems", "--http-method", "POST"}) != 400 {
		t.Fatal("create rejection classification")
	}
}

func TestMirrorSupersededHistoryHasNoMissingChild(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		t.Run(map[bool]string{false: "same batch", true: "cross round cancellation"}[deferred], func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			created := mirrorRecord(1, 1, "slice_created")
			if deferred {
				o.RoundID = "first"
				o.MaxChildrenPerItem = 1
				// Spend the first round's allowance on another slice.
				runMirror(t, m, o, mirrorRecord(1, 2, "slice_created"), created)
				o.RoundID = "second"
			}
			var records []flow.Transition
			for i, transition := range []string{"slice_created", "claimed", "pr_open", "slice_updated", "slice_superseded"} {
				r := mirrorRecord(int64(i+2), 1, transition)
				r.Superseded = !deferred
				if !deferred || transition != "slice_created" {
					records = append(records, r)
				}
			}
			before := m.posts
			_, notes, err := publishRound(t, m.az(), o, mirrorInput(records...))
			if err != nil || strings.Contains(notes, "child_missing") {
				t.Fatal(err, notes)
			}
			s := mirrorState(t, o)
			if m.posts != before || hasMirrorIssue(s, workFor(created).key(), "child_missing") || len(s.Pending) != 0 {
				t.Fatal(m.posts, before, s)
			}
			if len(m.patches[12]) == 0 {
				t.Fatal("superseded history lost parent ownership effects")
			}
		})
	}
}

func TestMirrorRetiredExecutionAndAbsentSupersede(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	r := mirrorRecord(1, 1, "slice_created")
	runMirror(t, m, o, r)
	s := runMirror(t, m, o, mirrorRecord(2, 1, "slice_superseded"))
	before := len(m.patches[101])
	s = runMirror(t, m, o, mirrorRecord(3, 1, "pr_open"))
	if hasMirrorIssue(s, workFor(r).key(), "child_missing") || len(m.patches[101]) != before {
		t.Fatal(s)
	}
	s.initMirror(o)
	s.issue(workFor(r), "child_missing", nil)
	s.issue(workFor(r), "invalid_state", nil)
	storeMirrorState(t, o, s)
	s = runMirror(t, m, o, mirrorRecord(4, 1, "slice_superseded"))
	if hasMirrorIssue(s, workFor(r).key(), "child_missing") || !hasMirrorIssue(s, workFor(r).key(), "invalid_state") {
		t.Fatal(s.MetronomeHealth)
	}
}

func TestMirrorAmbiguousSupersedeDrainsNearByteBudget(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	r := mirrorRecord(1, 1, "slice_created")
	m.uncertain = true
	s := runMirror(t, m, o, r)
	m.uncertain = false
	w := s.Ambiguous[workFor(r).key()]
	w.Title = strings.Repeat("x", 255)
	s.Ambiguous[w.key()] = w
	s.Items["AB#13"] = publishedItem{Linked: []string{"padding"}}
	s.health()
	data, _ := json.Marshal(s)
	entry := s.Items["AB#13"]
	entry.Linked[0] = strings.Repeat("x", mirrorStateBudget-len(data)+len("padding")-2)
	s.Items["AB#13"] = entry
	storeMirrorState(t, o, s)
	s = runMirror(t, m, o, mirrorRecord(2, 1, "claimed"), mirrorRecord(3, 1, "slice_superseded"))
	var states []string
	for _, patch := range m.patches[101] {
		for _, op := range patch {
			if op.Path == "/fields/System.State" {
				states = append(states, op.Value.(string))
			}
		}
	}
	if !slices.Equal(states, []string{"Doing", "Done"}) {
		t.Fatal("retirement ran before preceding execution record", states)
	}
	if m.posts != 1 || s.Failure != "" || len(s.Slices)+len(s.Pending)+len(s.Ambiguous) != 0 {
		t.Fatal(m.posts, s)
	}
	if tags := m.items[101]["fields"].(map[string]any)["System.Tags"].(string); !strings.Contains(tags, "metronome:slice-retired:") {
		t.Fatal(tags)
	}
}

func TestMirrorParentIntermediateCommitReservedBeforePatch(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	s := publishState{Items: map[string]publishedItem{}, Seq: 1}
	s.initMirror(o)
	for i := 0; i < 20; i++ {
		s.Completed = append(s.Completed, strings.Repeat("x", 100)+strings.Repeat("y", i))
	}
	// A tracked unrelated child keeps the mirror envelope stable during housekeeping.
	w := workFor(mirrorRecord(1, 2, "slice_created"))
	w.ID = 102
	s.Slices[w.key()] = w
	s.Items["AB#13"] = publishedItem{Linked: []string{"padding"}}
	s.health()
	data, _ := json.Marshal(s)
	entry := s.Items["AB#13"]
	entry.Linked[0] = strings.Repeat("x", mirrorStateBudget-len(data)+len("padding")-2)
	s.Items["AB#13"] = entry
	storeMirrorState(t, o, s)
	_, _, err := publishRound(t, m.az(), o, mirrorInput(mirrorRecord(2, 1, "claimed")))
	saved := mirrorState(t, o)
	if err == nil || !strings.Contains(err.Error(), "state_budget") || len(m.patches[12]) != 0 {
		t.Fatal(err, m.patches[12])
	}
	if saved.Seq != s.Seq || !slices.Equal(saved.Completed, s.Completed) || saved.Items["AB#12"].Assigned != "" {
		t.Fatal("previous durable progress changed", saved)
	}
}
