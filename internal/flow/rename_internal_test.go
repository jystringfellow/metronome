package flow

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// This walker is deliberately independent of the production inventory. Exemptions
// name authored/opaque fields, never a whole item, source, slice or run subtree.
func walkRenameStrings(v reflect.Value, path string, field func(string, string)) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			walkRenameStrings(v.Elem(), path, field)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			walkRenameStrings(v.Field(i), path+"."+v.Type().Field(i).Name, field)
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			label := fmt.Sprint(k)
			if k.Kind() == reflect.String {
				label = k.String()
			}
			walkRenameStrings(k, path+"{key}", field)
			walkRenameStrings(v.MapIndex(k), path+"["+label+"]", field)
		}
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			raw := make([]byte, v.Len())
			for i := range raw {
				raw[i] = byte(v.Index(i).Uint())
			}
			field(path, string(raw))
			return
		}
		for i := 0; i < v.Len(); i++ {
			walkRenameStrings(v.Index(i), fmt.Sprintf("%s[%d]", path, i), field)
		}
	case reflect.String:
		field(path, v.String())
	}
}

func TestRenameStructuredStateInventory(t *testing.T) {
	const from = "acme/app"
	const ref = from + "#7"
	const target = "github acme/app project=acme/3"
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.Operators = []string{"operator"}
	eng, err := NewEngine(t.Context(), cfg, &holdTestStore{}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	s := eng.state
	spec := func() SliceSpec {
		return SliceSpec{Repo: from, AfterItems: []string{ref}, Notes: "authored acme/app", Title: "Export", Criteria: []string{"acme/app criteria"}}
	}
	deps := func() []ItemDependency { return []ItemDependency{{Ref: ref, ItemID: "I1", Workstream: "default"}} }
	s.Items["I1"] = &Item{ID: "I1", Workstream: "default", Status: ItemExecuting, Ref: ref, Title: from, Intent: from, Details: from, Criteria: []string{from}, PRs: []string{ref}, PRObserved: []PRObservation{{Ref: ref, State: "OPEN"}}, After: []string{ref}, Dependencies: deps(), PlannedSlices: []SliceSpec{spec()}, Proposal: []SliceSpec{spec()}, Amend: &PlanAmend{Patch: []SliceSpec{spec()}}, SourceTarget: target, SourceTargetID: SourceTargetID(target), Slices: []string{"I1.1"}}
	s.byRef[ref] = "I1"
	s.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: "I1", Workstream: "default", Status: SlicePROpen, Repo: from, PushRepo: from, Notes: from, Criteria: []string{from}, PR: &PR{Repo: from, Number: 7, HeadSHA: "abc", ApprovedSHA: "abc", ApprovedBy: "rev"}, Adopted: &AdoptedPR{Repo: from, Number: 7}, AfterItems: []string{ref}, WaitsOnItems: []string{ref}, ItemDependencies: deps(), CommandTracking: &CommandTracking{Repo: from, Number: 7}, ReviewCommands: []RecordedCommand{{Repo: from, Number: 7, HistoryCommand: HistoryCommand{URL: "https://github.com/acme/app/pull/7", Text: from}}}, ReviewOverflowPR: &HistoryPR{Repo: from, Number: 7}, PendingReplies: []PendingReplies{{Repo: from, Number: 7}}, PendingCriteriaSync: []PendingCriteriaSync{{Repo: from, Number: 7}}, ReviewHold: &ReviewHold{Repo: from, Number: 7, Head: "abc", Kind: ReviewHoldThreads, Threads: []HeldThread{{ID: "thread", URL: "https://github.com/acme/app/pull/7"}}}, MergeHold: &MergeHold{Repo: from, PRNumber: 7, HeadSHA: "abc", HeldAt: now, ExpiresAt: now.Add(time.Hour)}, mergeHoldHandoff: &MergeHold{Repo: from}, ReviewComments: []ReviewComment{{URL: "https://github.com/acme/app/pull/7", Text: from}}}
	s.Runs["R1"] = &Run{ID: "R1", Closed: true, History: SliceHistory{PR: &HistoryPR{Repo: from}, reviewScope: &ReviewScope{Repo: from}, Asks: []HistoryAsk{{Question: from, Answer: from}}, ReviewCommands: []HistoryCommand{{URL: "https://github.com/acme/app/pull/7", Text: from}}, ReviewComments: []ReviewComment{{URL: "https://github.com/acme/app/pull/7", Text: from}}}, PlanHistory: PlanHistory{Baseline: []BaselineSlice{{SliceSpec: spec()}}, Asks: []HistoryAsk{{Question: from}}}}
	s.Flags["F1"] = &Flag{ID: "F1", Closed: true, Question: from, Answer: from}
	params := map[string]string{"repo": from, "project": "acme/3"}
	source := &StoredSource{SourceSpec: SourceSpec{Name: "source", Params: params}, Target: target, PublishTarget: target, Paired: true, Revision: 1}
	untouchedSource := &StoredSource{SourceSpec: SourceSpec{Name: "other", Params: map[string]string{"repo": "Acme/App-Extra"}}, Target: "github acme/app-extra", Revision: 1}
	s.Workstreams["default"].Repos = []string{from, "acme/app-extra"}
	s.Workstreams["default"].Sources = map[string]*StoredSource{"source": source, "other": untouchedSource}
	route := &PRRouted{PR: ref, Head: "abc", Teams: []string{"team"}}
	s.prRegistry[ref] = RegisteredPR{Repo: from, Number: 7, routed: route}
	s.rulePending["match"] = RuleMatch{RulePair: RulePair{Ref: ref}}
	s.adoptedFrom[sourceProvenance{"default", "source", target}] = map[string]int64{ref: 4}
	s.Publishers[publisherKey("default", "source", target)] = PublisherCursor{Seq: 4, State: json.RawMessage(`{"ref":"acme/app#7"}`)}
	s.teamNoticeState = `{"repo":"acme/app"}`
	s.repoRenames["earlier/app"] = from
	s.repoRenames["acme/app-legacy"] = from
	s.repoTargets[from] = from
	oldEvent := Event{Seq: 1, ID: "acme/app/event", Data: json.RawMessage(`{"repo":"acme/app"}`)}
	s.seen[oldEvent.ID] = struct{}{}
	s.lastEvent = oldEvent
	s.Items["I2"] = &Item{ID: "I2", Workstream: "default", Ref: "acme/app-extra#7", Status: ItemDone, PRs: []string{"acme/app-extra#7"}, PlannedSlices: []SliceSpec{{Repo: "acme/app-extra"}}}
	s.byRef["acme/app-extra#7"] = "I2"
	s.Slices["I2.1"] = &Slice{ID: "I2.1", ItemID: "I2", Workstream: "default", Status: SliceMerged, Repo: "acme/app-extra", PR: &PR{Repo: "acme/app-extra", Number: 7}}
	s.prRegistry["acme/app-extra#7"] = RegisteredPR{Repo: "acme/app-extra", Number: 7}

	exempt := func(path string) bool {
		for _, p := range []string{"State.repoRenames{key}", "State.seen{key}", "State.lastEvent.ID", "State.lastEvent.Data", "State.teamNoticeState", "State.Publishers[default/source@github acme/app project=acme/3].State", "State.Publishers[default/source@github acme/newapp project=acme/3].State"} {
			if path == p {
				return true
			}
		}
		// Explicit authored paths keep this independent audit from hiding new
		// structured fields with an accidentally matching name.
		for _, p := range []string{
			"State.Items[I1].Title", "State.Items[I1].Intent", "State.Items[I1].Details", "State.Items[I1].Criteria[0]",
			"State.Items[I1].PlannedSlices[0].Notes", "State.Items[I1].PlannedSlices[0].Criteria[0]",
			"State.Items[I1].Proposal[0].Notes", "State.Items[I1].Proposal[0].Criteria[0]",
			"State.Items[I1].Amend.Patch[0].Notes", "State.Items[I1].Amend.Patch[0].Criteria[0]",
			"State.Slices[I1.1].Notes", "State.Slices[I1.1].Criteria[0]",
			"State.Slices[I1.1].ReviewCommands[0].HistoryCommand.URL", "State.Slices[I1.1].ReviewCommands[0].HistoryCommand.Text",
			"State.Slices[I1.1].ReviewHold.Threads[0].URL", "State.Slices[I1.1].ReviewComments[0].URL", "State.Slices[I1.1].ReviewComments[0].Text",
			"State.Runs[R1].History.Asks[0].Question", "State.Runs[R1].History.Asks[0].Answer",
			"State.Runs[R1].History.ReviewCommands[0].URL", "State.Runs[R1].History.ReviewCommands[0].Text",
			"State.Runs[R1].History.ReviewComments[0].URL", "State.Runs[R1].History.ReviewComments[0].Text",
			"State.Runs[R1].PlanHistory.Baseline[0].SliceSpec.Notes", "State.Runs[R1].PlanHistory.Baseline[0].SliceSpec.Criteria[0]",
			"State.Runs[R1].PlanHistory.Asks[0].Question", "State.Flags[F1].Question", "State.Flags[F1].Answer",
		} {
			if path == p {
				return true
			}
		}

		return false
	}
	preserved := map[string]string{}
	walkRenameStrings(reflect.ValueOf(s), "State", func(path, value string) {
		if exempt(path) && strings.Contains(value, from) && !strings.HasPrefix(path, "State.lastEvent.") && path != "State.seen{key}" && path != "State.repoRenames{key}" && !strings.Contains(path, "Publishers[") {
			preserved[path] = value
		}
	})
	beforeItem, _ := json.Marshal(s.Items["I2"])
	beforeSlice, _ := json.Marshal(s.Slices["I2.1"])
	beforeSource, _ := json.Marshal(untouchedSource)
	beforePR := s.prRegistry["acme/app-extra#7"]
	res, err := eng.RenameRepo(t.Context(), "operator", "rename", from, "Acme/NewApp")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Events) != 1 || res.Events[0].Type != EvRepoRenamed {
		t.Fatal(res)
	}
	seenPreserved := map[string]string{}
	walkRenameStrings(reflect.ValueOf(s), "State", func(path, value string) {
		if _, ok := preserved[path]; ok {
			seenPreserved[path] = value
		}
		if strings.Contains(strings.ToLower(value), from) && !strings.Contains(strings.ToLower(value), from+"-extra") && !exempt(path) {
			t.Errorf("unrewritten field %s = %q", path, value)
		}
	})
	if !reflect.DeepEqual(preserved, seenPreserved) {
		t.Fatalf("preserved fields changed: before=%v after=%v", preserved, seenPreserved)
	}
	afterItem, _ := json.Marshal(s.Items["I2"])
	afterSlice, _ := json.Marshal(s.Slices["I2.1"])
	afterSource, _ := json.Marshal(untouchedSource)
	if string(beforeItem) != string(afterItem) || string(beforeSlice) != string(afterSlice) || string(beforeSource) != string(afterSource) || !reflect.DeepEqual(beforePR, s.prRegistry["acme/app-extra#7"]) {
		t.Fatal("prefixed repository changed")
	}
	if source.Revision != res.Events[0].Seq || params["repo"] != from || route.PR != ref {
		t.Fatal("source revision missing or shared input mutated")
	}
	if source.Params["repo"] != "Acme/NewApp" {
		t.Fatal("source parameter lost destination spelling", source.Params)
	}
	if s.Items["I1"].SourceTargetID != SourceTargetID("github acme/newapp project=acme/3") {
		t.Fatal("source target ID was not rewritten")
	}
	cursor := s.Publishers[publisherKey("default", "source", "github acme/newapp project=acme/3")]
	if cursor.Seq != 4 || string(cursor.State) != `{"ref":"acme/app#7"}` {
		t.Fatal("cursor changed")
	}
	if _, ok := s.seen[oldEvent.ID]; !ok || !reflect.DeepEqual(oldEvent.Data, json.RawMessage(`{"repo":"acme/app"}`)) {
		t.Fatal("historical identity changed")
	}
	for _, r := range []string{ref, "ACME/NEWAPP#7"} {
		if s.itemByRef(r) != s.Items["I1"] {
			t.Fatal("dependency lookup failed", r)
		}
	}
	if s.repoRenames["earlier/app"] != "Acme/NewApp" || s.repoRenames["acme/app-legacy"] != "Acme/NewApp" {
		t.Fatal("alias not flattened")
	}
}

func TestRenameCanonicalTransitionCopies(t *testing.T) {
	s := NewState()
	s.repoRenames["old/app"] = "Acme/NewApp"
	s.repoTargets["acme/newapp"] = "Acme/NewApp"
	original := &TransitionPR{Repo: "old/app", Number: 7}
	eng := &Engine{state: s, transitions: []Transition{{Seq: 1, Workstream: "default", Ref: "old/app#1", PR: original}}}
	for i := 0; i < 2; i++ {
		out, more := eng.transitionsAfter("default", 0, 1, nil, false)
		if more || len(out) != 1 || out[0].Ref != "Acme/NewApp#1" || out[0].PR.Repo != "Acme/NewApp" {
			t.Fatal(out, more)
		}
		out[0].PR.Repo = "caller/mutation"
		if original.Repo != "old/app" || eng.transitions[0].Ref != "old/app#1" {
			t.Fatal("read mutated stored transitions")
		}
	}
}

func TestRenameDestinationOccupancy(t *testing.T) {
	for name, seed := range map[string]func(*State){
		"history": func(s *State) {
			s.Runs["R1"] = &Run{Closed: true, History: SliceHistory{PR: &HistoryPR{Repo: "taken/app"}}}
		},
		"registry":   func(s *State) { s.prRegistry["taken/app#7"] = RegisteredPR{Repo: "taken/app"} },
		"dependency": func(s *State) { s.Items["I1"] = &Item{Status: ItemDone, After: []string{"taken/app#7"}} },
		"source": func(s *State) {
			s.Workstreams["default"].Sources = map[string]*StoredSource{"source": {Target: "github taken/app"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Operators = []string{"operator"}
			eng, err := NewEngine(t.Context(), cfg, &holdTestStore{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			seed(eng.state)
			_, err = eng.RenameRepo(t.Context(), "operator", "", "old/app", "TAKEN/APP")
			if CodeOf(err) != CodeConflict {
				t.Fatal(err)
			}
			if eng.LastSeq() != 0 {
				t.Fatal("refusal wrote events")
			}
		})
	}
}

func TestRenameRequestReplayGroup(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	storage := &holdTestStore{events: []Event{
		{ID: "group/0", Seq: 1, Type: EvPublisherAdvanced, Actor: "metronome", At: now, Data: json.RawMessage(`{"workstream":"default","publisher":"example","seq":0}`)},
		{ID: "group/1", Seq: 2, Type: EvRepoRenamed, Actor: "operator", At: now, Data: json.RawMessage(`{"from":"old/app","to":"Acme/NewApp"}`)},
	}}
	cfg := DefaultConfig()
	cfg.Operators = []string{"operator"}
	eng, err := NewEngine(t.Context(), cfg, storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	result, err := eng.RenameRepo(t.Context(), "operator", "group", "old/app", "Acme/NewApp")
	if err != nil || !result.Duplicate || len(result.Events) != 2 {
		t.Fatal(result, err)
	}
	_, err = eng.SyncBacklog(t.Context(), "operator", "group", "default", nil)
	if CodeOf(err) != CodeConflict {
		t.Fatal(err)
	}
	_, err = eng.TickRequest(t.Context(), "group")
	if CodeOf(err) != CodeConflict {
		t.Fatal(err)
	}
}
