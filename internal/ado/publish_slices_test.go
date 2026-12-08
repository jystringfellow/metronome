package ado

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

var queriedTagLiteral = regexp.MustCompile(`(?i)\[System.Tags\] CONTAINS '((?:''|[^'])*)'`)

type mirrorServer struct {
	t                                              *testing.T
	items                                          map[int]map[string]any
	posts, calls                                   int
	hold                                           int
	uncertain, hidden                              bool
	invalid                                        bool
	patches                                        map[int][][]patchOp
	childType                                      string
	failChildPatch, failChildFetch, rejectBackward bool
	backwards                                      int
	queryCandidates                                []int
	// linkStatus lists the statuses (0 for a failure without one) that successive predecessor link PATCHes
	// return before any change; lostLink applies the next one and then reports a lost connection.
	linkStatus  []int
	lostLink    bool
	rejectCycle bool
	relationOps []string
	expandReads int
}

func newMirrorServer(t *testing.T) *mirrorServer {
	m := &mirrorServer{t: t, childType: "Task", items: map[int]map[string]any{}, patches: map[int][][]patchOp{}}
	for _, id := range []int{12, 13} {
		m.items[id] = map[string]any{"id": id, "rev": 1, "fields": map[string]any{"System.TeamProject": "acme", "System.WorkItemType": "Feature", "System.State": "New", "System.Title": "Parent"}, "relations": []any{}}
	}
	return m
}
func (m *mirrorServer) az() AZ { return AZ{Run: m.run} }
func (m *mirrorServer) run(_ context.Context, args ...string) ([]byte, error) {
	m.calls++
	arg := func(flag string) string {
		index := slices.Index(args, flag)
		if index < 0 {
			return ""
		}
		return args[index+1]
	}
	resource, method := arg("--resource"), arg("--http-method")
	data := []byte("null")
	if file := arg("--in-file"); file != "" {
		var err error
		data, err = os.ReadFile(file)
		if err != nil {
			m.t.Fatal(err)
		}
		info, err := os.Stat(file)
		if err != nil || info.Mode().Perm() != 0600 {
			m.t.Fatal(info, err)
		}
		m.t.Cleanup(func() {
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				m.t.Error("request file remains", file)
			}
		})
	}
	encode := func(v any) ([]byte, error) { return json.Marshal(v) }
	switch resource {
	case "wiql":
		var body map[string]string
		_ = json.Unmarshal(data, &body)
		if !strings.Contains(body["query"], "[System.TeamProject] = @project") {
			m.t.Fatal(body)
		}
		ids := []map[string]int{}
		m.queryCandidates = nil
		literals := queriedTagLiteral.FindAllStringSubmatch(body["query"], -1)
		for id, item := range m.items {
			if id < 100 || (m.hidden && id == 101) {
				continue
			}
			tags, _ := item["fields"].(map[string]any)["System.Tags"].(string)
			for _, literal := range literals {
				if strings.Contains(strings.ToLower(tags), strings.ToLower(strings.ReplaceAll(literal[1], "''", "'"))) {
					ids = append(ids, map[string]int{"id": id})
					m.queryCandidates = append(m.queryCandidates, id)
					break
				}
			}
		}
		return encode(map[string]any{"queryResultType": "workItem", "workItems": ids})
	case "workitemsbatch":
		var body struct{ IDs []int }
		if err := json.Unmarshal(data, &body); err != nil {
			m.t.Fatal(err)
		}
		items := []any{}
		for _, id := range body.IDs {
			if id >= 100 && m.failChildFetch {
				return nil, errors.New("child fetch unavailable")
			}
			if m.items[id] == nil {
				m.t.Fatal("unknown ID", id)
			}
			items = append(items, m.items[id])
		}
		return encode(map[string]any{"count": len(items), "value": items})
	case "workitemtypefields":
		return []byte(`{"value":[]}`), nil
	case "workitemtypes":
		if m.rejectBackward {
			return []byte(`{"states":[{"name":"New"},{"name":"Doing"},{"name":"Done"}],"transitions":{"Done":[{"to":"Done"}]}}`), nil
		}
		return []byte(`{"states":[{"name":"New"},{"name":"Doing"},{"name":"Done"},{"name":"Closed"},{"name":"Removed"}]}`), nil
	case "workitems":
		if method == "GET" {
			for _, a := range args {
				if strings.HasPrefix(a, "id=") {
					id, _ := strconv.Atoi(strings.TrimPrefix(a, "id="))
					if m.failChildFetch {
						return nil, errors.New("child fetch unavailable")
					}
					if m.items[id] == nil {
						return nil, newAZExit(1, 404)
					}
					if slices.Contains(args, "$expand=relations") {
						m.expandReads++
					}
					return encode(m.items[id])
				}
			}
		}
		var ops []patchOp
		if err := json.Unmarshal(data, &ops); err != nil {
			m.t.Fatal(err)
		}
		id := 0
		for _, arg := range args {
			if strings.HasPrefix(arg, "id=") {
				id, _ = strconv.Atoi(strings.TrimPrefix(arg, "id="))
			}
		}
		if method == "POST" {
			m.posts++
			if !slices.Contains(args, "type=$"+m.childType) || arg("--media-type") != "application/json-patch+json" {
				m.t.Fatal(args)
			}
			if m.hold != 0 {
				return nil, newAZExit(1, m.hold)
			}
			id = 100 + m.posts
			m.items[id] = map[string]any{"id": id, "rev": 1, "fields": map[string]any{"System.TeamProject": "acme", "System.WorkItemType": m.childType, "System.State": "New"}, "relations": []any{}}
		} else {
			m.patches[id] = append(m.patches[id], ops)
			if id >= 100 && m.failChildPatch {
				return nil, errors.New("child patch unavailable")
			}
			if id >= 100 && m.rejectBackward && m.items[id]["fields"].(map[string]any)["System.State"] == "Done" {
				for _, op := range ops {
					if op.Path == "/fields/System.State" && op.Value == "Doing" {
						m.backwards++
						return nil, newAZExit(1, 400)
					}
				}
			}
			if status, ok := m.linkPatch(id, ops); ok {
				return nil, newAZExit(1, status)
			}
			if m.invalid {
				for _, op := range ops {
					if op.Path == "/fields/System.State" && op.Value == "Invalid" {
						return nil, newAZExit(1, 0)
					}
				}
			}
		}
		item := m.items[id]
		if item == nil {
			m.t.Fatal(id)
		}
		for _, op := range ops {
			if strings.HasPrefix(op.Path, "/fields/") {
				value := op.Value
				if op.Path == "/fields/System.AssignedTo" {
					if op.Value == "" {
						value = nil
					} else {
						value = map[string]string{"uniqueName": op.Value.(string)}
					}
				}
				item["fields"].(map[string]any)[strings.TrimPrefix(op.Path, "/fields/")] = value
			}
			if op.Path == "/relations/-" {
				item["relations"] = append(item["relations"].([]any), op.Value)
				if rel, _ := op.Value.(map[string]any); rel["rel"] == dependencyReverse {
					target, _ := relationTargetID(rel["url"].(string))
					m.relationOps = append(m.relationOps, fmt.Sprintf("add %d->%d", id, target))
				}
			}
			if index, ok := strings.CutPrefix(op.Path, "/relations/"); ok && op.Op == "remove" {
				n, _ := strconv.Atoi(index)
				rels := item["relations"].([]any)
				rel, _ := rels[n].(map[string]any)
				target, _ := relationTargetID(rel["url"].(string))
				m.relationOps = append(m.relationOps, fmt.Sprintf("remove %d->%d at %d", id, target, n))
				item["relations"] = slices.Delete(slices.Clone(rels), n, n+1)
			}
		}
		item["rev"] = item["rev"].(int) + 1
		if method == "POST" && m.uncertain {
			return nil, errors.New("connection lost after POST")
		}
		if method == "PATCH" && m.lostLink && slices.ContainsFunc(ops, linkOp) {
			m.lostLink = false
			return nil, errors.New("connection lost after PATCH")
		}
		return encode(item)
	}
	m.t.Fatal(args)
	return nil, nil
}
func linkOp(op patchOp) bool {
	rel, _ := op.Value.(map[string]any)
	return op.Op == "remove" && strings.HasPrefix(op.Path, "/relations/") || rel["rel"] == dependencyReverse
}

// linkPatch fails a predecessor link PATCH as configured, before any change: from linkStatus, with 400 for an
// out-of-range removal, or with 400 for a cycle when rejectCycle is set.
func (m *mirrorServer) linkPatch(id int, ops []patchOp) (int, bool) {
	if !slices.ContainsFunc(ops, linkOp) {
		return 0, false
	}
	if len(m.linkStatus) > 0 {
		status := m.linkStatus[0]
		m.linkStatus = m.linkStatus[1:]
		return status, true
	}
	for _, op := range ops {
		if index, ok := strings.CutPrefix(op.Path, "/relations/"); ok && op.Op == "remove" {
			if n, err := strconv.Atoi(index); err != nil || n < 0 || n >= len(m.items[id]["relations"].([]any)) {
				return 400, true
			}
		}
		rel, _ := op.Value.(map[string]any)
		if m.rejectCycle && rel["rel"] == dependencyReverse {
			target, _ := relationTargetID(rel["url"].(string))
			if slices.Contains(m.predecessorsOf(target), id) {
				return 400, true
			}
		}
	}
	return 0, false
}

// predecessorsOf lists the Dependency-Reverse targets of item id in relation order.
func (m *mirrorServer) predecessorsOf(id int) []int {
	var ids []int
	item := m.items[id]
	if item == nil {
		return nil
	}
	for _, raw := range item["relations"].([]any) {
		data, _ := json.Marshal(raw)
		var rel struct{ Rel, URL string }
		_ = json.Unmarshal(data, &rel)
		if rel.Rel == dependencyReverse {
			target, _ := relationTargetID(rel.URL)
			ids = append(ids, target)
		}
	}
	return ids
}

func mirrorOptions(t *testing.T) PublishOptions {
	o := publishOptions(t, `{"items":{}}`)
	o.SliceType = "Task"
	o.SliceSinceSet = true
	o.MaxChildrenPerItem = 10
	o.TypeMapping = map[string]map[string]string{"Task": {"claimed": "Doing", "merged": "Done", "dropped": "Done"}}
	return o
}
func mirrorRecord(seq int64, slice int, transition string) flow.Transition {
	return flow.Transition{Seq: seq, ItemID: "I3", Ref: "AB#12", SliceID: fmt.Sprintf("I3.%d", slice), Transition: transition, PlanGen: 1, SliceCreatedSeq: int64(slice), SliceTitle: fmt.Sprintf("Slice %d", slice)}
}
func mirrorInput(records ...flow.Transition) string {
	var b strings.Builder
	for _, r := range records {
		data, _ := json.Marshal(r)
		b.Write(data)
		b.WriteByte('\n')
	}
	return b.String()
}
func mirrorState(t *testing.T, o PublishOptions) publishState {
	t.Helper()
	s, err := loadPublishState(o.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func runMirror(t *testing.T, m *mirrorServer, o PublishOptions, records ...flow.Transition) publishState {
	t.Helper()
	_, notes, err := publishRound(t, m.az(), o, mirrorInput(records...))
	if err != nil {
		t.Fatal(err, notes)
	}
	return mirrorState(t, o)
}
func TestMirrorPreflight(t *testing.T) {
	for _, field := range []string{"state", "gen", "created", "cutover", "slice", "empty slice", "both", "neither"} {
		t.Run(field, func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			r := mirrorRecord(1, 1, "slice_created")
			switch field {
			case "state":
				o.StateFile = ""
			case "gen":
				r.PlanGen = 0
			case "created":
				r.SliceCreatedSeq = 0
			case "cutover":
				o.ServerCutover = true
				o.SliceSinceSet = false
			case "slice":
				r.SliceID = "I0.1"
			case "empty slice":
				r.SliceID = ""
			case "both":
				o.ServerCutover = true
			case "neither":
				o.SliceSinceSet = false
			}
			_, notes, err := publishRound(t, m.az(), o, mirrorInput(mirrorRecord(1, 2, "slice_created"), r))
			if err == nil || m.calls != 0 {
				t.Fatal(err, notes, m.calls)
			}
			if (field == "gen" || field == "created") && !strings.Contains(err.Error(), "--slice-lifecycle") {
				t.Fatal(err)
			}
		})
	}
}
func TestMirrorCreationRoutingAndRetirement(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.BoardURL = "https://example.com/board"
	r := mirrorRecord(1, 1, "slice_created")
	r.SliceTitle = strings.Repeat("界", 260)
	s := runMirror(t, m, o, r)
	w := s.Slices[workFor(r).key()]
	if m.posts != 1 || w.ID == 0 || m.items[w.ID]["fields"].(map[string]any)["System.Title"] != childTitle(r.SliceTitle) {
		t.Fatal(s, m.posts)
	}
	child := m.items[w.ID]
	rels := child["relations"].([]any)
	if len(rels) != 2 {
		t.Fatal(rels)
	}
	claim := mirrorRecord(2, 1, "claimed")
	pr := mirrorRecord(3, 1, "pr_open")
	pr.PR = &flow.TransitionPR{Repo: "acme/app", Number: 7}
	runMirror(t, m, o, claim, pr)
	if child["fields"].(map[string]any)["System.State"] != "Doing" || len(m.items[12]["relations"].([]any)) != 0 || len(child["relations"].([]any)) != 3 {
		t.Fatal(m.items)
	}
	t.Run("dropping a run releases the parent's tag and assignment", func(t *testing.T) {
		release := mirrorRecord(4, 1, flow.TransitionClaimReleased)
		before := len(m.patches[w.ID])
		runMirror(t, m, o, release)
		fields := m.items[12]["fields"].(map[string]any)
		if fields["System.Tags"] != "" || fields["System.AssignedTo"] != nil || len(m.patches[w.ID]) != before {
			t.Fatal(fields, m.patches[w.ID])
		}
	})
	updated := mirrorRecord(5, 1, "slice_updated")
	updated.SliceTitle = "Changed"
	runMirror(t, m, o, updated)
	if child["fields"].(map[string]any)["System.Title"] != "Changed" {
		t.Fatal(child)
	}
	superseded := mirrorRecord(6, 1, "slice_superseded")
	s = runMirror(t, m, o, superseded)
	if len(s.Slices) != 0 || !strings.Contains(child["fields"].(map[string]any)["System.Tags"].(string), "metronome:slice-retired:") {
		t.Fatal(s, child)
	}
	if err := os.WriteFile(o.StateFile, []byte(`{"items":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	runMirror(t, m, o, r)
	if m.posts != 1 {
		t.Fatal(m.posts)
	}
}
func TestMirrorAmbiguousSupersession(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	m.uncertain = true
	r := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, r)
	if len(s.Ambiguous) != 1 || m.posts != 1 {
		t.Fatal(s, m.posts)
	}
	m.hidden = true
	m.uncertain = false
	superseded := mirrorRecord(2, 1, "slice_superseded")
	s = runMirror(t, m, o, superseded)
	if len(s.Pending)+len(s.Ambiguous) != 1 || !s.MetronomeHealth.HasPending {
		t.Fatal(s)
	}
	next := mirrorRecord(3, 1, "slice_created")
	next.PlanGen = 2
	next.SliceCreatedSeq = 3
	s = runMirror(t, m, o, next)
	if m.posts != 2 {
		t.Fatal(s, m.posts)
	}
	m.hidden = false
	s = runMirror(t, m, o)
	if len(s.Pending)+len(s.Ambiguous) != 0 || len(s.Slices) != 1 || m.posts != 2 {
		t.Fatal(s, m.posts)
	}
	tags := m.items[101]["fields"].(map[string]any)["System.Tags"].(string)
	if !strings.Contains(tags, "slice-retired:") || !strings.Contains(tags, ":g1") {
		t.Fatal(tags)
	}
	if m.items[102]["fields"].(map[string]any)["System.Tags"] != "metronome:slice:laptop-a:I3.1:g2" {
		t.Fatal(m.items[102])
	}
}
func TestMirrorCapsCoalescingAndCancelBeforeDrain(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.MaxChildrenPerItem = 1
	o.RoundID = "round-a"
	a, b := mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created")
	claim := mirrorRecord(3, 2, "claimed")
	pr := mirrorRecord(4, 2, "adopted")
	pr.PR = &flow.TransitionPR{Repo: "acme/app", Number: 8}
	other := mirrorRecord(5, 3, "slice_created")
	other.Ref = "AB#13"
	s := runMirror(t, m, o, a, b, claim, pr, other)
	if m.posts != 2 || len(s.Pending) != 1 {
		t.Fatal(s, m.posts)
	}
	w := s.Pending[workFor(b).key()]
	if w.State != "Doing" || len(w.Links) != 1 {
		t.Fatal(w)
	}
	runMirror(t, m, o)
	if m.posts != 2 {
		t.Fatal("cap not shared across pages")
	}
	o.RoundID = "round-b"
	superseded := mirrorRecord(6, 2, "slice_superseded")
	s = runMirror(t, m, o, superseded)
	if m.posts != 2 || len(s.Pending) != 0 {
		t.Fatal(s, m.posts)
	}
}
func TestMirrorHoldCoalescesAndPersistsHealth(t *testing.T) {
	for _, status := range []int{403, 429} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			m.hold = status
			a, b := mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created")
			claim := mirrorRecord(3, 2, "claimed")
			pr := mirrorRecord(4, 2, "pr_open")
			pr.PR = &flow.TransitionPR{Repo: "acme/app", Number: 9}
			title := mirrorRecord(5, 2, "slice_updated")
			title.SliceTitle = "Newest"
			s := runMirror(t, m, o, a, b, claim, pr, title)
			if len(s.Pending) != 2 || m.posts != 1 || len(s.MetronomeHealth.Issues) == 0 {
				t.Fatal(s, m.posts)
			}
			s = runMirror(t, m, o)
			if len(s.MetronomeHealth.Issues) == 0 {
				t.Fatal("hold vanished")
			}
			m.hold = 0
			s = runMirror(t, m, o)
			if len(s.Pending) != 0 || len(s.Slices) != 2 || len(s.MetronomeHealth.Issues) != 0 {
				t.Fatal(s)
			}
			w := s.Slices[workFor(b).key()]
			item := m.items[w.ID]
			if item["fields"].(map[string]any)["System.Title"] != "Newest" || item["fields"].(map[string]any)["System.State"] != "Doing" || len(item["relations"].([]any)) != 2 {
				t.Fatal(item)
			}
		})
	}
}
func TestMirrorMissingAndInvalidStateIsolation(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	missing := mirrorRecord(1, 1, "pr_open")
	missing.PR = &flow.TransitionPR{Repo: "acme/app", Number: 4}
	s := runMirror(t, m, o, missing)
	if len(m.patches) != 0 || s.MetronomeHealth.Issues[0].Code != "child_missing" {
		t.Fatal(s, m.patches)
	}
	create := mirrorRecord(2, 2, "slice_created")
	runMirror(t, m, o, create)
	o.TypeMapping["Task"]["claimed"] = "Invalid"
	m.invalid = true
	s = runMirror(t, m, o, mirrorRecord(3, 2, "claimed"))
	if !slices.ContainsFunc(s.MetronomeHealth.Issues, func(i mirrorIssue) bool { return i.Code == "invalid_state" }) {
		t.Fatal(s)
	}
	s = runMirror(t, m, o)
	if len(s.MetronomeHealth.Issues) != 2 {
		t.Fatal(s)
	}
}

func TestMirrorQueueSaturationDrainsWithoutLostCreates(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.MaxChildrenPerItem = 1000
	m.hold = 429
	records := make([]flow.Transition, 112)
	for i := range records {
		records[i] = mirrorRecord(int64(i+1), i+1, "slice_created")
	}
	_, _, err := publishRound(t, m.az(), o, mirrorInput(records...))
	s := mirrorState(t, o)
	if err == nil || !strings.Contains(err.Error(), "queue_full") || len(s.Pending) != 100 || s.Seq != 100 || m.posts != 1 {
		t.Fatal(err, len(s.Pending), s.Seq, m.posts)
	}
	if s.Failure != "queue_full" || len(s.Pending)+len(s.Ambiguous)+len(s.MetronomeHealth.Issues) > mirrorOperationCap {
		t.Fatal(s.Failure, s.MetronomeHealth)
	}
	_, _, err = publishRound(t, m.az(), o, mirrorInput(records...))
	s = mirrorState(t, o)
	if err == nil || !strings.Contains(err.Error(), "queue_full") || len(s.Pending) != 100 || s.Seq != 100 || m.posts != 2 {
		t.Fatal(err, len(s.Pending), s.Seq, m.posts)
	}
	for _, r := range records[:100] {
		if _, ok := s.Pending[workFor(r).key()]; !ok {
			t.Fatal("lost held create", r.SliceID)
		}
	}
	m.hold = 0
	s = runMirror(t, m, o, records...)
	if len(s.Pending) != 0 || len(s.Slices) != len(records) || m.posts != len(records)+2 || s.Seq != 112 {
		t.Fatal(len(s.Pending), len(s.Slices), m.posts, s.Seq)
	}
	runMirror(t, m, o, records...)
	if m.posts != len(records)+2 {
		t.Fatal("duplicate POST", m.posts)
	}
}
func TestMirrorWholeStateSaturationAndDepartureRecovery(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.MaxChildrenPerItem = 2000
	records := make([]flow.Transition, 500)
	for i := range records {
		r := mirrorRecord(int64(i+1), i+1, "slice_created")
		r.SliceID = "I3." + strings.Repeat("9", 220) + strconv.Itoa(i+1)
		if i%2 == 1 {
			r.Ref = "AB#13"
		}
		records[i] = r
	}
	_, _, err := publishRound(t, m.az(), o, mirrorInput(records...))
	s := mirrorState(t, o)
	data, _ := os.ReadFile(o.StateFile)
	if err == nil || !strings.Contains(err.Error(), "state_budget") || len(data) > flow.MaxPublisherState || m.posts != len(s.Slices) || s.Seq >= 500 {
		t.Fatal(err, len(data), m.posts, len(s.Slices), s.Seq)
	}
	if !slices.ContainsFunc(s.MetronomeHealth.Issues, func(i mirrorIssue) bool { return i.Code == "state_budget" }) {
		t.Fatal(s.MetronomeHealth)
	}
	posted := m.posts
	_, _, err = publishRound(t, m.az(), o, mirrorInput(records...))
	replayed := mirrorState(t, o)
	if err == nil || !strings.Contains(err.Error(), "state_budget") || m.posts != posted || replayed.Seq != s.Seq || len(replayed.Slices) != len(s.Slices) {
		t.Fatal("saturated replay lost progress or POSTed", err, m.posts, replayed.Seq, len(replayed.Slices))
	}
	o.AdoptedAway = map[string]int64{"AB#12": 1000}
	before := m.calls
	s = runMirror(t, m, o)
	if m.calls != before || len(s.Slices) == 0 || len(s.Slices) >= posted {
		t.Fatal(m.calls, before, len(s.Slices), posted)
	}
	s = runMirror(t, m, o, records...)
	if s.Seq != 500 || len(s.Pending) != 0 {
		t.Fatal(s.Seq, len(s.Pending))
	}

	expected := posted
	for _, r := range records {
		if r.Seq > int64(posted) && r.Ref == "AB#13" {
			expected++
		}
	}
	if m.posts != expected {
		t.Fatal("lost or duplicate POST", m.posts, expected)
	}
	for _, r := range records {
		if r.Ref == "AB#13" && s.Slices[workFor(r).key()].ID == 0 {
			t.Fatal("lost surviving binding", r.SliceID)
		}
	}
	runMirror(t, m, o, records...)
	if m.posts != expected {
		t.Fatal("duplicate POST after recovery", m.posts, expected)
	}
}
func TestMirrorHousekeepingAndIssueBound(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	a, b := mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created")
	b.Ref = "AB#13"
	runMirror(t, m, o, a, b)
	before := m.calls
	o.AdoptedAway = map[string]int64{"AB#12": 10}
	s := runMirror(t, m, o)
	if m.calls != before || len(s.Slices) != 1 || len(s.MetronomeHealth.TrackedRefs) != 1 || s.MetronomeHealth.TrackedRefs["AB#13"] != 0 {
		t.Fatal(s, m.calls, before)
	}
	o.ConfigSet = true
	o.Config = "changed"
	s = runMirror(t, m, o)
	if m.calls != before || s.SliceType != "" || s.MetronomeHealth != nil {
		t.Fatal(s, m.calls)
	}
	for _, state := range []string{`{"slice_type":"Task"}`, `{"config":"x"}`, `{"slices":{}}`, `{"pending":{}}`, `{"ambiguous":{}}`, `{"round":{"id":"x"}}`, `{"metronome_health":{"issues_overflow":1}}`} {
		if err := os.WriteFile(o.StateFile, []byte(state), 0600); err != nil {
			t.Fatal(err)
		}
		disabled := o
		disabled.SliceType = ""
		runMirror(t, m, disabled)
		s = mirrorState(t, disabled)
		if s.MetronomeHealth != nil || s.SliceType != "" || m.calls != before {
			t.Fatal(s, m.calls)
		}
	}
	o = mirrorOptions(t)
	m = newMirrorServer(t)
	var records []flow.Transition
	for i := 1; i <= 140; i++ {
		records = append(records, mirrorRecord(int64(i), i, "pr_open"))
	}
	s = runMirror(t, m, o, records...)
	if len(s.MetronomeHealth.Issues) != mirrorIssueCap || s.MetronomeHealth.IssuesOverflow != 140-mirrorIssueCap {
		t.Fatal(s.MetronomeHealth)
	}
}
func TestMirrorMarkerConflictsAndActiveReplay(t *testing.T) {
	for _, mode := range []string{"active", "duplicate", "wrong parent", "wrong type", "wrong project", "substring"} {
		t.Run(mode, func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			r := mirrorRecord(1, 1, "slice_created")
			runMirror(t, m, o, r)
			if err := os.WriteFile(o.StateFile, []byte(`{"items":{}}`), 0600); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "duplicate":
				data, _ := json.Marshal(m.items[101])
				var other map[string]any
				_ = json.Unmarshal(data, &other)
				other["id"] = 102
				m.items[102] = other
			case "wrong parent":
				m.items[101]["relations"] = []any{map[string]string{"rel": "System.LinkTypes.Hierarchy-Reverse", "url": "https://example.com/_apis/wit/workItems/13"}}
			case "wrong type":
				m.items[101]["fields"].(map[string]any)["System.WorkItemType"] = "Feature"
			case "wrong project":
				m.items[101]["fields"].(map[string]any)["System.TeamProject"] = "other"
			case "substring":
				m.items[101]["fields"].(map[string]any)["System.Tags"] = "metronome:slice:laptop-a:I3.1:g10"
			}
			s := runMirror(t, m, o, r)
			if mode == "substring" {
				if !slices.Contains(m.queryCandidates, 101) {
					t.Fatal("substring candidate never reached exact tag filtering", m.queryCandidates)
				}
				if m.posts != 2 {
					t.Fatal(m.posts)
				}
			} else if m.posts != 1 {
				t.Fatal(m.posts)
			}
			if mode == "wrong parent" || mode == "wrong type" || mode == "wrong project" || mode == "duplicate" {
				if len(s.MetronomeHealth.Issues) != 1 || len(s.Slices) != 0 || len(s.Pending)+len(s.Ambiguous) != 0 || len(m.patches) != 0 {
					t.Fatal(s, m.patches)
				}
			}
		})
	}
}

func TestMirrorPreCutoverRetainsParentRouting(t *testing.T) {
	for _, server := range []bool{false, true} {
		t.Run(strconv.FormatBool(server), func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			o.SliceSince = 1
			if server {
				o.SliceSinceSet = false
				o.ServerCutover = true
			}
			created := mirrorRecord(1, 1, "slice_created")
			claim := mirrorRecord(2, 1, "claimed")
			pr := mirrorRecord(3, 1, "pr_open")
			pr.PR = &flow.TransitionPR{Repo: "acme/app", Number: 5}
			merged := mirrorRecord(4, 1, "merged")
			records := []flow.Transition{created, claim, pr, merged}
			for i := range records {
				records[i].SliceCutover = 1
			}
			runMirror(t, m, o, records...)
			if m.posts != 0 || len(m.items[12]["relations"].([]any)) != 1 || m.items[12]["fields"].(map[string]any)["System.State"] != "Committed" {
				t.Fatal(m.posts, m.items)
			}
		})
	}
}
func TestMirrorDefiniteFailureAndRetirementRetry(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	m.hold = 400
	a := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, a)
	if len(s.Pending) != 0 || s.MetronomeHealth.Issues[0].Code != "create_failed" {
		t.Fatal(s)
	}
	m.hold = 0
	s = runMirror(t, m, o)
	if len(s.Pending) != 0 || len(s.MetronomeHealth.Issues) != 1 || m.posts != 1 {
		t.Fatal(s)
	}
	a.Seq = 2
	runMirror(t, m, o, a)
	s = mirrorState(t, o)
	w := s.Slices[workFor(a).key()]
	real := m.az()
	failed := false
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if !failed && slices.Contains(args, "PATCH") {
			failed = true
			return nil, errors.New("unavailable")
		}
		return real.Run(ctx, args...)
	}}
	_, _, err := publishRound(t, az, o, mirrorInput(mirrorRecord(3, 1, "slice_superseded")))
	if err != nil {
		t.Fatal(err)
	}
	s = mirrorState(t, o)
	if len(s.Pending) != 1 || len(s.Slices) != 1 {
		t.Fatal(s)
	}
	s = runMirror(t, m, o)
	if len(s.Pending)+len(s.Slices) != 0 || !strings.Contains(m.items[w.ID]["fields"].(map[string]any)["System.Tags"].(string), "slice-retired:") {
		t.Fatal(s, m.items[w.ID])
	}
}
func TestMirrorPendingAndAmbiguousCountDespiteIssueOverflow(t *testing.T) {
	o := mirrorOptions(t)
	s := mirrorState(t, o)
	s.initMirror(o)
	for i := 1; i <= 50; i++ {
		w := workFor(mirrorRecord(int64(i), i, "slice_created"))
		s.Pending[w.key()] = w
	}
	for i := 51; i <= 100; i++ {
		w := workFor(mirrorRecord(int64(i), i, "slice_created"))
		s.Ambiguous[w.key()] = w
	}
	for i := 1; i <= 50; i++ {
		s.issue(workFor(mirrorRecord(int64(i), i, "pr_open")), "child_missing", nil)
	}
	if code := s.check(); code != "" || len(s.MetronomeHealth.Issues) != 0 || s.MetronomeHealth.IssuesOverflow != 50 {
		t.Fatal(code, s.MetronomeHealth)
	}
	w := workFor(mirrorRecord(101, 101, "slice_created"))
	s.Pending[w.key()] = w
	if s.check() != "queue_full" {
		t.Fatal("durable work not capped")
	}
}

func TestMirrorInvisibleAmbiguityNeverPostsAgain(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	m.uncertain = true
	a := mirrorRecord(1, 1, "slice_created")
	runMirror(t, m, o, a)
	m.hidden = true
	for i := 0; i < 3; i++ {
		s := runMirror(t, m, o)
		if m.posts != 1 || len(s.Ambiguous) != 1 || !s.MetronomeHealth.HasPending {
			t.Fatal(m.posts, s)
		}
	}
	m.hidden = false
	m.uncertain = false
	s := runMirror(t, m, o)
	if m.posts != 1 || len(s.Slices) != 1 || len(s.Pending)+len(s.Ambiguous) != 0 || len(s.MetronomeHealth.Issues) != 0 {
		t.Fatal(m.posts, s)
	}
}

func TestMirrorParentBookkeepingBudgetBeforeWrites(t *testing.T) {
	for _, mode := range []string{"takeover", "completed", "items"} {
		t.Run(mode, func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			r := mirrorRecord(1, 1, "claimed")
			switch mode {
			case "takeover":
				o.TakeAssigned = []string{"pat@example.com"}
				r.Takeover = &flow.Takeover{Assignee: "pat@example.com", State: strings.Repeat("x", mirrorStateBudget)}
			case "completed":
				r.ItemID = strings.Repeat("I", mirrorStateBudget)
			case "items":
				s := mirrorState(t, o)
				s.Items["AB#13"] = publishedItem{Linked: []string{strings.Repeat("x", mirrorStateBudget)}}
				if err := savePublishState(o.StateFile, s); err != nil {
					t.Fatal(err)
				}
			}
			_, _, err := publishRound(t, m.az(), o, mirrorInput(r))
			if err == nil || !strings.Contains(err.Error(), "state_budget") || m.posts != 0 || len(m.patches) != 0 {
				t.Fatal(err, m.posts, m.patches)
			}
			s := mirrorState(t, o)
			if s.Seq != 0 {
				t.Fatal("unrepresented record acknowledged", s.Seq)
			}
			data, _ := os.ReadFile(o.StateFile)
			if len(data) > flow.MaxPublisherState {
				t.Fatal(len(data))
			}
		})
	}
}
func TestMirrorLargeInformationalIssuesYieldByteSpace(t *testing.T) {
	o := mirrorOptions(t)
	s := mirrorState(t, o)
	s.initMirror(o)
	for i := 1; i <= 30; i++ {
		w := workFor(mirrorRecord(int64(i), i, "pr_open"))
		w.SliceID = "I3." + strings.Repeat("9", 100*1024) + strconv.Itoa(i)
		s.issue(w, "child_missing", nil)
	}
	if code := s.check(); code != "" {
		t.Fatal(code)
	}
	data, _ := json.Marshal(s)
	if len(data) > mirrorStateBudget || len(s.MetronomeHealth.Issues) != 1 || s.MetronomeHealth.IssuesOverflow != 29 {
		t.Fatal(len(data), s.MetronomeHealth.IssuesOverflow)
	}
}
func TestMirrorResolvedMarkerIssueClears(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	r := mirrorRecord(1, 1, "slice_created")
	runMirror(t, m, o, r)
	if err := os.WriteFile(o.StateFile, []byte(`{"items":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	m.items[101]["fields"].(map[string]any)["System.WorkItemType"] = "Feature"
	s := runMirror(t, m, o, r)
	if s.MetronomeHealth.Issues[0].Code != "marker_elsewhere" {
		t.Fatal(s)
	}
	m.items[101]["fields"].(map[string]any)["System.WorkItemType"] = "Task"
	s = runMirror(t, m, o, mirrorRecord(2, 1, "slice_updated"))
	if len(s.Slices) != 1 || len(s.Pending) != 0 || len(s.MetronomeHealth.Issues) != 0 || m.posts != 1 {
		t.Fatal(s, m.posts)
	}
}

func TestMirrorCompletedGenerationsStayBounded(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	for i := 1; i <= 120; i++ {
		r := mirrorRecord(int64(2*i-1), i, "slice_created")
		retired := mirrorRecord(int64(2*i), i, "slice_superseded")
		s := runMirror(t, m, o, r, retired)
		if len(s.Slices)+len(s.Pending)+len(s.Ambiguous) != 0 || s.MetronomeHealth != nil {
			t.Fatal(i, s)
		}
		data, _ := os.ReadFile(o.StateFile)
		if len(data) > 1024 {
			t.Fatal(i, len(data))
		}
	}
	if m.posts != 120 {
		t.Fatal(m.posts)
	}
}

func TestMirrorUnboundLookupFailureRetainsTransition(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	r := mirrorRecord(1, 1, "slice_created")
	runMirror(t, m, o, r)
	if err := os.WriteFile(o.StateFile, []byte(`{"items":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	real := m.az()
	failed := false
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if !failed && slices.Contains(args, "wiql") {
			failed = true
			return nil, errors.New("lookup unavailable")
		}
		return real.Run(ctx, args...)
	}}
	transition := mirrorRecord(2, 1, "pr_open")
	transition.PR = &flow.TransitionPR{Repo: "acme/app", Number: 17}
	_, _, err := publishRound(t, az, o, mirrorInput(transition))
	if err != nil {
		t.Fatal(err)
	}
	s := mirrorState(t, o)
	if len(s.Pending) != 1 || !s.MetronomeHealth.HasPending {
		t.Fatal(s)
	}
	s = runMirror(t, m, o)
	if len(s.Pending) != 0 || len(s.Slices) != 1 || m.posts != 1 || len(m.items[101]["relations"].([]any)) != 2 {
		t.Fatal(s, m.posts, m.items[101])
	}
}

func TestMirrorOlderDeparturePreservesRoundAllowance(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.MaxChildrenPerItem = 1
	o.RoundID = "same-round"
	a := mirrorRecord(11, 1, "slice_created")
	a.AdoptedSeq = 10
	a.SliceCreatedSeq = 11
	runMirror(t, m, o, a)
	for _, departure := range []int64{9, 10} {
		o.AdoptedAway = map[string]int64{"AB#12": departure}
		before := m.calls
		s := runMirror(t, m, o)
		if m.calls != before || len(s.Slices) != 1 || s.Round.Counts["AB#12"] != 1 {
			t.Fatal(s, m.calls, before)
		}
	}
	b := mirrorRecord(12, 2, "slice_created")
	b.AdoptedSeq = 10
	b.SliceCreatedSeq = 12
	s := runMirror(t, m, o, b)
	if m.posts != 1 || len(s.Pending) != 1 {
		t.Fatal(m.posts, s)
	}
}

func TestMirrorRetirementBetweenPagesKeepsRoundCap(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.MaxChildrenPerItem = 1
	o.RoundID = "same-round"
	runMirror(t, m, o, mirrorRecord(1, 1, "slice_created"))
	s := runMirror(t, m, o, mirrorRecord(2, 1, "slice_superseded"))
	if s.MetronomeHealth != nil || s.SliceType != "" || len(s.Slices) != 0 {
		t.Fatal(s)
	}
	next := mirrorRecord(3, 1, "slice_created")
	next.PlanGen = 2
	next.SliceCreatedSeq = 3
	s = runMirror(t, m, o, next)
	if m.posts != 1 || len(s.Pending) != 1 {
		t.Fatal(m.posts, s)
	}
	o.RoundID = "next-round"
	s = runMirror(t, m, o)
	if m.posts != 2 || len(s.Pending) != 0 || len(s.Slices) != 1 {
		t.Fatal(m.posts, s)
	}
}

func TestLegacyPublishClearsIsolatedEmptyMirrorFieldsOnce(t *testing.T) {
	for _, field := range []string{"slice_type", "config", "slices", "pending", "ambiguous", "round", "metronome_health"} {
		values := []string{"null"}
		if field == "slice_type" || field == "config" {
			values = append(values, `""`)
		} else {
			values = append(values, `{}`)
		}
		for _, value := range values {
			t.Run(field+"="+value, func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				o.SliceType = ""
				initial := `{"items":{"AB#12":{"assigned":"agent"}},"seq":7,"completed":["I3//claimed"],"` + field + `":` + value + `}`
				if err := os.WriteFile(o.StateFile, []byte(initial), 0600); err != nil {
					t.Fatal(err)
				}
				runMirror(t, m, o)
				data, err := os.ReadFile(o.StateFile)
				if err != nil {
					t.Fatal(err)
				}
				var saved map[string]json.RawMessage
				if err := json.Unmarshal(data, &saved); err != nil {
					t.Fatal(err)
				}
				if _, exists := saved[field]; exists {
					t.Fatalf("mirroring field was not removed: %s", data)
				}
				s := mirrorState(t, o)
				if s.Seq != 7 || s.Items["AB#12"].Assigned != "agent" || !slices.Equal(s.Completed, []string{"I3//claimed"}) {
					t.Fatal("cleanup changed parent/replay progress", s)
				}
				before, err := os.Stat(o.StateFile)
				if err != nil {
					t.Fatal(err)
				}
				runMirror(t, m, o)
				after, err := os.Stat(o.StateFile)
				if err != nil || !os.SameFile(before, after) || m.calls != 0 {
					t.Fatal("idle cleanup rewrote state or invoked az", err, m.calls)
				}
			})
		}
	}
}
