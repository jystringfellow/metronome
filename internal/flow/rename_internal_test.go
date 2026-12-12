package flow

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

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
	s.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: "I1", Workstream: "default", Status: SlicePROpen, Repo: from, PushRepo: from, Notes: from, Criteria: []string{from}, DroppedPRMerged: &DroppedPRObservation{SliceID: "I1.1", Repo: from, Number: 7}, PR: &PR{Repo: from, Number: 7, HeadSHA: "abc", ApprovedSHA: "abc", ApprovedBy: "rev"}, Adopted: &AdoptedPR{Repo: from, Number: 7}, AfterItems: []string{ref}, WaitsOnItems: []string{ref}, ItemDependencies: deps(), CommandTracking: &CommandTracking{Repo: from, Number: 7}, ReviewCommands: []RecordedCommand{{Repo: from, Number: 7, HistoryCommand: HistoryCommand{URL: "https://github.com/acme/app/pull/7", Text: from}}}, ReviewOverflowPR: &HistoryPR{Repo: from, Number: 7}, PendingReplies: []PendingReplies{{Repo: from, Number: 7}}, PendingCriteriaSync: []PendingCriteriaSync{{Repo: from, Number: 7}}, ReviewHold: &ReviewHold{Repo: from, Number: 7, Head: "abc", Kind: ReviewHoldThreads, Threads: []HeldThread{{ID: "thread", URL: "https://github.com/acme/app/pull/7"}}}, MergeHold: &MergeHold{Repo: from, PRNumber: 7, HeadSHA: "abc", HeldAt: now, ExpiresAt: now.Add(time.Hour)}, mergeHoldHandoff: &MergeHold{Repo: from}, ReviewComments: []ReviewComment{{URL: "https://github.com/acme/app/pull/7", Text: from}}, ReviewRequestIDs: []string{"github:I1.1:acme/app#7:review:R1/0"}}
	s.Runs["R1"] = &Run{ID: "R1", Closed: true, History: SliceHistory{PR: &HistoryPR{Repo: from}, reviewScope: &ReviewScope{Repo: from}, Asks: []HistoryAsk{{Question: from, Answer: from}}, ReviewCommands: []HistoryCommand{{URL: "https://github.com/acme/app/pull/7", Text: from}}, ReviewComments: []ReviewComment{{URL: "https://github.com/acme/app/pull/7", Text: from}}}, PlanHistory: PlanHistory{Baseline: []BaselineSlice{{SliceSpec: spec()}}, Asks: []HistoryAsk{{Question: from}}}}
	s.Flags["F1"] = &Flag{ID: "F1", Closed: true, Question: from, Answer: from, DroppedPR: &DroppedPRObservation{SliceID: "I1.1", Repo: from, Number: 7}}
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
		for _, p := range []string{
			"State.Items[I1].Title", "State.Items[I1].Intent", "State.Items[I1].Details", "State.Items[I1].Criteria[0]",
			"State.Items[I1].PlannedSlices[0].Notes", "State.Items[I1].PlannedSlices[0].Criteria[0]",
			"State.Items[I1].Proposal[0].Notes", "State.Items[I1].Proposal[0].Criteria[0]",
			"State.Items[I1].Amend.Patch[0].Notes", "State.Items[I1].Amend.Patch[0].Criteria[0]",
			"State.Slices[I1.1].ReviewRequestIDs[0]", "State.Slices[I1.1].Notes", "State.Slices[I1.1].Criteria[0]",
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
		if containsRenameRepo(value, from) && !exempt(path) {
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
	if _, ok := s.seen[oldEvent.ID]; !ok || !reflect.DeepEqual(s.lastEvent, res.Events[len(res.Events)-1]) {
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
			eng.state.Workstreams["default"].Repos = []string{"old/app"}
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

func renameStringFields(root reflect.Type) []string {
	var fields []string
	active := map[reflect.Type]bool{}
	var walk func(reflect.Type, string)
	walk = func(typ reflect.Type, path string) {
		if typ == reflect.TypeOf(time.Time{}) {
			return
		}
		switch typ.Kind() {
		case reflect.Pointer:
			walk(typ.Elem(), path)
		case reflect.Struct:
			if path != "" {
				fields = append(fields, path+"{struct}")
			}
			if active[typ] {
				return
			}
			active[typ] = true
			for i := 0; i < typ.NumField(); i++ {
				f := typ.Field(i)
				walk(f.Type, typ.Name()+"."+f.Name)
			}
			delete(active, typ)
		case reflect.Map:
			walk(typ.Key(), path+"{key}")
			walk(typ.Elem(), path+"{value}")
		case reflect.Slice, reflect.Array:
			if typ.Elem().Kind() == reflect.Uint8 {
				fields = append(fields, path+"{bytes}")
			} else {
				walk(typ.Elem(), path+"[]")
			}
		case reflect.String, reflect.Interface:
			fields = append(fields, path)
		}
	}
	walk(root, "")
	slices.Sort(fields)
	return slices.Compact(fields)
}

func renameFieldClassification() map[string]string {
	classes := map[string]string{}
	for class, fields := range map[string]string{
		"traverse": `
			State.accessRequests{value}{struct}
			Slice.TriageAsk{struct} Slice.withdrawnApproval{struct}
 AutoMergeAttempt.AutoMergeStart{struct} AutoMergeAttempt.Record{struct}
 AutoMergeRecord.Approvals[]{struct} AutoMergeRecord.Policy{struct} Slice.LastAutoMergeAttempt{struct}
			ReviewScope.RunWindows[]{struct} Slice.RunWindows[]{struct} Slice.RunnerNotes[]{struct} SliceHistory.RunnerNotes[]{struct}
			AutoMergeHold.Approvals[]{struct} AutoMergeHold.Policy{struct}
			Slice.AutoMergeHoldAsk{struct} Slice.AutoMergeHold{struct} Slice.AutoMergeVeto{struct}
			AutoApproval.Gate{struct} BaselineSlice.SliceSpec{struct} CriteriaChange.Target{struct}
			CriteriaMetadata.CriteriaHistory[]{struct} DispatcherSpec.DispatcherSettings{struct} DispatcherSpec.SourceSpec{struct}
			Event.Auth{struct} Flag.DroppedPR{struct} Flag.Subject{struct} Handoff.Previous{value}{struct}
			Item.Amend{struct} Item.ApprovalOverrides[]{struct} Item.Assignment{struct}
			Item.AutoApproval{struct} Item.CriteriaMetadata{struct} Item.Decisions[]{struct}
			Item.Dependencies[]{struct} Item.LastRelease{struct} Slice.LastRelease{struct} Item.PRObserved[]{struct}
			Item.PlannedSlices[]{struct} Item.ProposalDecisions[]{struct} Item.Proposal[]{struct} Item.importOffered[]{struct}
			Item.ReleaseWait{struct} Item.RetiredCriteria{value}{struct} Item.Takeover{struct}
			Item.withdrawnDecisions[]{struct} PRRouted.Unroutable{struct} PendingCriteriaSync.CriteriaChange{struct}
			PendingReplies.Comments[]{struct} PendingReplies.Replies[]{struct} PersonSettings.NotifySlack{struct}
			PlanAmend.Changes[]{struct} PlanAmend.Patch[]{struct} PlanHistory.Asks[]{struct}
			PlanHistory.Baseline[]{struct} PlanHistory.Changes[]{struct} PlanHistory.Decisions[]{struct}
			PlanHistory.Handoff{struct} Proposal.Proposer{struct} Proposal.slack{struct}
			RecordedCommand.HistoryCommand{struct} RegisteredPR.acks{value}{key}{struct} RegisteredPR.acks{value}{value}{struct}
			RegisteredPR.routed{struct} ReleaseOutcome.ReleaseReport{struct} RetiredCriteria.CriteriaMetadata{struct}
			ReviewHold.Threads[]{struct} ReviewScope.Settings{struct} Rule.CopiedFrom{struct}
			RuleMatch.RulePair{struct} Run.ClaimAuth{struct} Run.Dispatcher{struct}
			Run.History{struct} Run.PlanHistory{struct} Run.ReleaseOutcome{struct}
			Slice.Adopted{struct} Slice.BranchUpdate{struct} Slice.ChecksRerun{struct}
			Slice.CommandTracking{struct} Slice.CriteriaMetadata{struct} Slice.DroppedPRMerged{struct}
			Slice.HoldAsks[]{struct} Slice.ItemDependencies[]{struct} Slice.MergeAsk{struct}
			Slice.MergeHold{struct} Slice.PR{struct} Slice.PendingCriteriaSync[]{struct}
			Slice.PendingReplies[]{struct} Slice.ReplyAsks[]{struct} Slice.ReviewAsks[]{struct}
			Slice.ReviewCommands[]{struct} Slice.ReviewComments[]{struct} Slice.ReviewHold{struct}
			Slice.ReviewOverflowPR{struct} Slice.ReviewOverflow[]{struct} Slice.keptApproval{struct}
			Slice.mergeHoldHandoff{struct} SliceHistory.Asks[]{struct} SliceHistory.Decisions[]{struct}
			SliceHistory.Handoff{struct} SliceHistory.Overflow[]{struct} SliceHistory.PR{struct}
			SliceHistory.ReviewCommands[]{struct} SliceHistory.ReviewComments[]{struct} SliceHistory.reviewScope{struct}
			State.Flags{value}{struct} State.Handoffs{value}{struct} State.Items{value}{struct}
			State.Proposals{value}{struct} State.Publishers{value}{struct} State.Runs{value}{struct}
			State.Slices{value}{struct} State.Workstreams{value}{struct} State.adoptedFrom{key}{struct}
			State.defaults{struct} State.lastEvent{struct} State.liveRules{key}{struct}
			State.personSettings{value}{struct} State.prRegistry{value}{struct} State.rulePending{value}{struct}
			State.rules{value}{struct} State.seen{value}{struct} State.slackAskOwners{value}[]{struct}
			State.slackDigests{value}{struct} StoredDispatcher.Pending{struct} PendingDispatcherUpdate.Spec{struct} PendingDispatcherUpdate.SkillPin{struct} PendingDispatcherUpdate.Cancellations[]{struct} Flag.UnconfirmedRemote{struct} UnconfirmedRemoteHold.Dispatcher{struct} StoredDispatcher.DispatcherSpec{struct} StoredSource.SourceSpec{struct}
			Workstream.Publishers{value}{struct} StoredPublisher.PublisherSpec{struct} PublisherSpec.SourceSpec{struct}
			Workstream.Dispatchers{value}{struct} Workstream.OwnLimits{struct} Workstream.OwnMerge{struct}
			Workstream.OwnPlanGate{struct} Workstream.OwnRelease{struct} Workstream.OwnReview{struct}
			Workstream.Sources{value}{struct} Workstream.defaults{struct} Workstream.stored{struct}
			WorkstreamDefaults.Limits{struct} WorkstreamDefaults.Merge{struct} WorkstreamDefaults.PlanGate{struct}
			WorkstreamDefaults.Release{struct} WorkstreamDefaults.Review{struct} settingDefaults.WorkstreamDefaults{struct}
			settingDefaults.builtInLimits{struct} slackAskOwner.post{struct} storedSettings.limits{struct}
			storedSettings.merge{struct} storedSettings.planGate{struct} storedSettings.release{struct}
			storedSettings.review{struct}
		`,

		"identity": `
			TriageAsk.Repo
 AutoMergeStart.Repo
			AutoMergeHold.Repo AutoMergeVeto.Repo
			AdoptedPR.Repo CommandTracking.Repo DroppedPRObservation.Repo HistoryPR.Repo
			MergeHold.Repo PR.Repo PendingCriteriaSync.Repo PendingReplies.Repo
			RecordedCommand.Repo ReviewHold.Repo ReviewScope.Repo Slice.PushRepo
			Slice.Repo SliceSpec.Repo State.repoRenames{value} State.repoTargets{value}
		`,
		"lowercase": `
			RegisteredPR.Repo Workstream.Repos[] State.repoTargets{key}
		`,
		"ref": `
			Item.After[] Item.Ref ItemDependency.Ref RulePair.Ref
			Slice.AfterItems[] Slice.WaitsOnItems[] SliceSpec.AfterItems[] State.adoptedFrom{value}{key}
			State.byRef{key} Slice.SourceRef SliceSpec.SourceRef
		`,
		"lowercase-ref": `
			Item.PRs[] PRObservation.Ref PRRouted.PR State.prRegistry{key} Slice.SourcePRs[] SliceSpec.PRs[]
		`,
		"target": `
			Item.SourceTarget State.Publishers{key} StoredSource.PublishTarget StoredSource.Target
			sourceProvenance.target
		`,
		"conditional-repo-parameter": `
			SourceSpec.Params{value}
		`,
		"immutable-or-opaque": `
 Item.ProposalSkill{struct} PlanAmend.Skill{struct} Run.BundleHash State.SkillFailures{key} DispatcherSettings.Skill Run.SkillPin{struct} SkillPin.Commit SkillPin.Digest SkillPin.Kind SkillPin.Name SkillPin.Path SkillPin.Repo SkillPin.Scripts SkillPin.SourceURL State.Skills{key} State.Skills{value}{struct} State.SkillsByReference{key} StoredDispatcher.SkillPin{struct}
			DispatchTokenFingerprint.SHA256 Run.DispatchTokenFingerprints[]{struct}
			Event.Actor Event.Data{bytes} Event.ID Event.Type
			EventAuth.Issuer EventAuth.Request EventAuth.RunToken EventAuth.Subject
			PublisherCursor.State{bytes} State.repoRenames{key} State.seen{key} State.teamNoticeState
			Proposal.Args{bytes}
			slackAskOwner.postedRef slackAskOwner.fallbackRef
		`,
		"authored": `
			AccessRequest.Message AccessRequest.Reason
			AutoMergeVeto.Reason SliceHistory.AutoMergeVetoReason
			CriteriaChange.Criteria[] CriteriaChange.PreviousCriteria[] CriteriaChange.Reason CriteriaMetadata.CriteriaRevisedReason
			DecisionAnswer.Answer DecisionAnswer.Assumed DecisionAnswer.Question DecisionChange.Answer
			DecisionChange.Previous DecisionOverride.Answer Flag.Answer Flag.Question
			Handoff.Note HeadAttempt.Detail HeldThread.URL HistoryAsk.Answer
			HistoryAsk.Question HistoryCommand.Text HistoryCommand.URL HistoryHandoff.Note
			Item.Criteria[] Item.Details Item.Intent Item.SendBackReason
			Item.Title PendingReplies.Footer PlanAmend.Reason PlanDecision.Assumed
			PlanDecision.Options[] PlanDecision.Question PlanHistory.AmendReason PlanHistory.SendBackReason
			Proposal.Note Proposal.Reason RegisteredPR.SliceTitle ReleaseReport.Evidence
			ReleaseReport.Reason ReleaseReport.Summary ReleaseWait.Text RetiredCriteria.Criteria[]
			ReviewComment.Text ReviewComment.URL ReviewHold.Reason ReviewReply.Note
			ReviewReply.Reason Slice.Criteria[] Slice.DroppedReason Slice.Notes
			Slice.Title SliceSpec.Criteria[] SliceSpec.Notes SliceSpec.Title
			PartialReviewSettings.Command PartialReviewSettings.PRFooter PartialReviewSettings.ReplyFooter ReviewSettings.Command
			ReviewSettings.PRFooter ReviewSettings.ReplyFooter Run.LastNote
			slackAskOwner.postedTitle slackAskOwner.fallbackTitle
		`,
		"metadata": `
			AccessRequest.Addressees[] AccessRequest.DecidedBy AccessRequest.ID AccessRequest.Requester
			AccessRequest.Status AccessRequest.Workstream State.accessRequests{key}
			Slice.FeedbackRule Slice.KeptApprovalHead TriageAsk.CommentIDs[] TriageAsk.FlagID TriageAsk.HeadSHA TriageAsk.LatestCommentID
 AutoMergeAttempt.Outcome AutoMergeHold.AttemptID AutoMergeRecord.ApprovedBy AutoMergeRecord.ApprovedKind
 AutoMergeStart.AttemptID AutoMergeStart.HeadSHA AutoMergeStart.HoldID AutoMergeStart.Method AutoMergeStart.SliceID
			Run.GitHubLogin RunWindow.Login RunWindow.RunID
			ApprovalEvidence.AuthorType ApprovalEvidence.By ApprovalEvidence.HeadSHA ApprovalEvidence.Kind
			ApprovalEvidence.ReviewID ApprovalEvidence.SliceID AutoMergeHold.HeadSHA
			AutoMergeVeto.By AutoMergeVeto.HeadSHA Slice.AutoMergeManualHead
			AdoptedPR.Author AdoptedPR.Branch Assignment.By Assignment.Issuer
			Assignment.Runner Assignment.Subject AutoApproval.NoticeID AutoApproval.RunID
			BaselineSlice.ID CommandTracking.Seen[] CriteriaChange.Actor CriteriaChange.EventID
			CriteriaChange.Origin CriteriaMetadata.CriteriaRevisedBy DecisionAnswer.AnsweredBy DispatcherRef.Name
			PendingDispatcherUpdate.AffectedRuns[] DispatcherCancellation.RunID DispatcherCancellation.Task DispatcherCancellation.State DispatcherCancellation.Detail UnconfirmedRemoteHold.RunID UnconfirmedRemoteHold.Task DispatcherRef.Origin DispatcherRef.Workstream DispatcherSettings.Idle DispatcherSettings.MaxIdle
			DispatcherSettings.PRBase DispatcherSettings.Poll DispatcherSettings.Runner DispatcherSettings.Stage
			DroppedPRObservation.SliceID Flag.AnsweredBy Flag.Ask Flag.ID
			Flag.Outcome Flag.Owner Flag.resolution Flag.itemID Handoff.By
			Handoff.From Handoff.ID Handoff.Items[] Handoff.Previous{key}
			Handoff.To Handoff.Workstream HeadAttempt.BaseSHA HeadAttempt.HeadSHA
			HeldThread.ID HeldThread.Path HistoryAsk.AnsweredBy HistoryAsk.ID
			HistoryAsk.Type HistoryCommand.Author HistoryCommand.CommandID HistoryCommand.EntryID
			HistoryCommand.Kind HistoryHandoff.By HistoryHandoff.ID HistoryPR.HeadSHA
			Item.Approver Item.ClaimedBy Item.DroppedSlices[] Item.HandProposer
			Item.HandoffID Item.ID Item.Labels[] Item.LastPlanRunID
			Item.LastReleaseRun Item.Owner Item.PlanApprovedBy Item.PlanResume
			Item.PlanRunID Item.PreviousOwner Item.ProposalFlag Item.ProposalRun
			Item.ProposalRunner Item.ProposalSource Item.ProposedBy Item.ReleaseFailure
			Item.ReleaseReporter Item.ReleaseRunID Item.ReleaseSignoff Item.RetiredCriteria{key}
			Item.ShelvedReason Item.Slices[] Item.Source Item.SourceOwner
			Item.SourceTargetID Item.Started Item.Status Item.Workstream
			ItemDependency.ItemID ItemDependency.Reason ItemDependency.Status ItemDependency.Workstream
			MergeHold.HeadSHA MergeHold.Reason MergeHold.WaitsOnSlice MergeSettings.Approvers[]
			MergeSettings.AutoMergeDelay MergeSettings.ClassicProtection MergeSettings.HoldTimeout MergeSettings.OnBehind MergeSettings.OnConflict
			MergeSettings.OnRedAfterApproval MergeSettings.UpdateBehind PR.ApprovedBy PR.ApprovedKind
			PR.Approvals[] PR.ReviewDecision PR.ApprovedSHA PR.HeadSHA PR.MergeCommit PR.inReviewSHA
			PRObservation.State PRRouted.Base PRRouted.Head PRRouted.Teams[]
			PRUnroutable.Reason PartialMergeSettings.Approvers[] PartialMergeSettings.AutoMergeDelay PartialMergeSettings.ClassicProtection PartialMergeSettings.HoldTimeout
			PartialMergeSettings.OnBehind PartialMergeSettings.OnConflict PartialMergeSettings.OnRedAfterApproval PartialMergeSettings.UpdateBehind PartialReleaseSettings.ClaimTiers
			PartialReviewSettings.ApprovalChecks[] PartialReviewSettings.FallbackApprovers[] PartialReviewSettings.Logins[] PartialReviewSettings.PromoteDrafts PartialReviewSettings.ReadyRequires PartialReviewSettings.RequiredAIReviewers[]
			PartialReviewSettings.AIReviewerAliases{key} PartialReviewSettings.AIReviewerAliases{value}[]
			PartialReviewSettings.Trust PartialReviewSettings.TrustedBots[] PendingReplies.Head PendingReplies.RunID
			PendingReplies.StartHead PlanAmend.Approver PlanAmend.Flag PlanAmend.Phase
			PlanAmend.ProposedBy PlanAmend.RunID PlanAmend.Source PlanGate.Approval
			PlanHistory.PreviousRun PlanHistory.Reason Proposal.Addressee Proposal.ClosedBy
			Proposal.Events[] Proposal.FlagID Proposal.ID Proposal.ItemID
			Proposal.Kind Proposal.StaleReason Proposal.Status ProposalActor.Actor
			ProposalActor.Issuer ProposalActor.Subject RecordedCommand.CarriedBy RecordedCommand.Path
			RegisteredPR.EndState RegisteredPR.ItemID RegisteredPR.LegacyTeam RegisteredPR.SliceID
			RegisteredPR.Workstream RegisteredPR.acks{key} RegisteredPR.endBase RegisteredPR.endHead
			RegisteredPR.threads{key} RegisteredPR.threads{value} ReleaseReport.Outcome ReleaseSettings.ClaimTiers
			ReleaseWait.FlagID ReleaseWait.Kind ReleaseWait.Owner ReleaseWait.RunID
			ReleaseWait.Runner ReviewComment.Author ReviewComment.ID ReviewComment.Kind
			ReviewComment.Path ReviewHold.Head ReviewHold.Kind ReviewReply.Comment
			ReviewScope.Approvers[] ReviewScope.Handled[] ReviewScope.HeadSHA ReviewScope.Owned[]
			ReviewScope.Replies[] ReviewScope.SliceID ReviewScope.Stored[] ReviewSettings.ApprovalChecks[] ReviewSettings.FallbackApprovers[]
			ReviewSettings.Logins[] ReviewSettings.PromoteDrafts ReviewSettings.ReadyRequires ReviewSettings.RequiredAIReviewers[] ReviewSettings.Trust
			ReviewSettings.AIReviewerAliases{key} ReviewSettings.AIReviewerAliases{value}[]
			ReviewSettings.TrustedBots[] Rule.ID Rule.Owner Rule.Trigger
			Rule.Workstream Rule.keys[] RuleMatch.Rule RuleMatch.Workstream
			RulePair.Event RulePair.FlagID RulePair.ID RulePair.ItemID
			RulePair.Kind RulePair.Match RulePair.Person RulePair.SliceID
			RulePair.Trigger RuleProvenance.Owner RuleProvenance.RuleID Run.AssignedBy
			Run.AssignedTo Run.Claimant Run.ClosedReason Run.ID
			Run.ItemID Run.ReleaseFailure Run.RemoteStatus[] Run.RemoteTask Run.RemoteURL
			Run.RunAs Run.RunnerID Run.ReleaseSlice Run.SliceID Run.Stage
			Run.TokenHash SlackAskCoordinates.Channel SlackAskCoordinates.TS SlackAskCoordinates.Team
			SlackPreference.Every SlackPreference.Mode SlackReceipt.Channel SlackReceipt.Recipient
			SlackReceipt.TS SlackReceipt.Team Slice.After[] Slice.Approvers[]
			Slice.Branch Slice.ChangesRequestedBy Slice.CriteriaSyncComments[] Slice.DroppedBy
			Slice.FailedHead Slice.ID Slice.ItemID Slice.LastMergeAskID
			Slice.LastReplyAskID Slice.LastReviewAskID Slice.LastRunID Slice.MergeHoldBypassHead
			Slice.PermissionReworkBases[] Slice.Resume Slice.ReviewAskHead Slice.ReviewHandled[] Slice.CarriedCommands[]
			Slice.ReviewReplies[] Slice.ReviewRequestIDs[] Slice.ReviewTrigger Slice.ReworkBy
			Slice.ReworkEvent Slice.ReworkReason Slice.RunID Slice.Status Slice.SubmittedHead
			Slice.ReleaseRunID Slice.WaitsFor[] Slice.WaitsOn[] Slice.Workstream SliceHistory.Branch SliceHistory.ChangesRequestedBy
			SliceHistory.FailedHead SliceHistory.PreviousRun SliceHistory.Reason SliceHistory.ReviewTrigger
			SliceHistory.ReworkBy SliceHistory.ReworkReason SliceSpec.Approvers[] SourceSpec.Command
			SourceSpec.Every SourceSpec.Name SourceSpec.Params{key} State.Flags{key} DispatcherSettings.LinkTemplate
			State.Handoffs{key} State.Items{key} State.Proposals{key} State.Runs{key}
			State.Slices{key} State.Workstreams{key} State.byRef{value} State.inReviewAt{key}
			State.inReviewSeq{key} State.liveRules{value}[] State.notified{key} State.personSettings{key}
			State.proposalEvents{key} State.proposalEvents{value} State.rulePending{key} State.ruleReleased{key}
			State.ruleReleased{value} State.rules{key} State.slackAskOwners{key} State.slackDigests{key}
			State.waitWorkstream{key} State.waitWorkstream{value} Subject.ID Subject.Kind
			Takeover.Assignee Takeover.State Workstream.AdoptLabel Workstream.Collaborators[]
			Workstream.Dispatchers{key} Workstream.Groups[] Workstream.Name Workstream.OwnerOnClaim
			Workstream.Publishers{key} PublisherSpec.GitHubOwner
			Workstream.Owners[] Workstream.Paused{key} Workstream.RunAs Workstream.RuntimeMembers[]
			Workstream.Sources{key} keptApproval.By keptApproval.Head keptApproval.Kind
			ruleIndex.eventType ruleIndex.ws slackAskOwner.action slackAskOwner.person
			slackAskOwner.recipient sourceProvenance.source sourceProvenance.workstream stageAck.Head
			stageKey.Head stageKey.Stage
		`,
	} {
		for _, field := range strings.Fields(fields) {
			classes[field] = class
		}
	}
	return classes
}

func unclassifiedRenameFields(root reflect.Type, classes map[string]string) []string {
	var missing []string
	for _, field := range renameStringFields(root) {
		if classes[field] == "" {
			missing = append(missing, field)
		}
	}
	return missing
}

func TestRenameTypeInventory(t *testing.T) {
	if missing := unclassifiedRenameFields(reflect.TypeOf(State{}), renameFieldClassification()); len(missing) != 0 {
		t.Fatalf("unclassified string-bearing fields: %v", missing)
	}
}

func TestRenameTypeInventoryDetectsUnpopulatedFields(t *testing.T) {
	type futureObservation struct{ Repo string }
	type futureState struct {
		Observation  *futureObservation
		Observations []futureObservation
		Index        map[string]*futureObservation
		Known        *HistoryPR
	}
	want := []string{"futureObservation.Repo", "futureState.Index{key}", "futureState.Index{value}{struct}", "futureState.Known{struct}", "futureState.Observation{struct}", "futureState.Observations[]{struct}"}
	slices.Sort(want)
	if missing := unclassifiedRenameFields(reflect.TypeOf(futureState{}), renameFieldClassification()); !reflect.DeepEqual(missing, want) {
		t.Fatalf("unpopulated fields escaped audit: %v", missing)
	}
}

func TestRenameSourceMustBeFollowed(t *testing.T) {
	for name, seed := range map[string]func(*State){
		"workstream": func(s *State) { s.Workstreams["default"].Repos = []string{"OLD/APP"} },
		"source": func(s *State) {
			s.Workstreams["default"].Sources = map[string]*StoredSource{"source": {Target: "github old/app"}}
		},
		"item":     func(s *State) { s.Items["I1"] = &Item{ID: "I1", Ref: "old/app#7", Status: ItemDone} },
		"slice":    func(s *State) { s.Slices["I1.1"] = &Slice{Repo: "old/app"} },
		"push":     func(s *State) { s.Slices["I1.1"] = &Slice{PushRepo: "old/app"} },
		"retained": func(s *State) { s.Slices["I1.1"] = &Slice{Status: SliceDropped, PR: &PR{Repo: "old/app", Number: 7}} },
		"registry": func(s *State) { s.prRegistry["old/app#7"] = RegisteredPR{Repo: "old/app", Number: 7} },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Operators = []string{"operator"}
			eng, err := NewEngine(t.Context(), cfg, &holdTestStore{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			seed(eng.state)
			if _, err := eng.RenameRepo(t.Context(), "operator", "", "old/app", "Acme/NewApp"); err != nil {
				t.Fatal(err)
			}
		})
	}
	for name, seed := range map[string]func(*State){
		"empty":    func(*State) {},
		"authored": func(s *State) { s.Items["I1"] = &Item{Title: "old/app", Details: "old/app#7"} },
		"prefix":   func(s *State) { s.Workstreams["default"].Repos = []string{"old/app-extra"} },
		"typo":     func(s *State) { s.Workstreams["default"].Repos = []string{"old/application"} },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Operators = []string{"operator"}
			eng, err := NewEngine(t.Context(), cfg, &holdTestStore{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			seed(eng.state)
			_, err = eng.RenameRepo(t.Context(), "operator", "rename", "old/app", "Acme/NewApp")
			if CodeOf(err) != CodeConflict || eng.LastSeq() != 0 || len(eng.state.repoRenames) != 0 || len(eng.state.repoTargets) != 0 {
				t.Fatal(err)
			}
			eng.state.Workstreams["default"].Repos = []string{"old/app"}
			if _, err = eng.RenameRepo(t.Context(), "operator", "rename", "old/app", "Acme/NewApp"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRenameRefCollisions(t *testing.T) {
	for _, indexOnly := range []bool{false, true} {
		for _, collision := range []bool{false, true} {
			t.Run(fmt.Sprintf("index=%t/collision=%t", indexOnly, collision), func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.Operators = []string{"operator"}
				eng, err := NewEngine(t.Context(), cfg, &holdTestStore{}, nil)
				if err != nil {
					t.Fatal(err)
				}
				s := eng.state
				second := "OLD/APP#8"
				if collision {
					second = "OLD/APP#7"
				}
				status := ItemReady
				if indexOnly {
					status = ItemDone
				}
				s.Items["I1"] = &Item{ID: "I1", Ref: "old/app#7", Status: status}
				s.byRef["old/app#7"] = "I1"
				s.byRef[second] = "I2"
				if !indexOnly {
					s.Items["I2"] = &Item{ID: "I2", Ref: second, Status: ItemReady}
				}
				s.Items["I3"] = &Item{ID: "I3", Ref: "old/app-extra#7"}
				s.byRef["old/app-extra#7"] = "I3"
				before, _ := json.Marshal(s.Items)
				index := maps.Clone(s.byRef)
				_, err = eng.RenameRepo(t.Context(), "operator", "", "old/app", "Acme/NewApp")
				if collision {
					after, _ := json.Marshal(s.Items)
					if CodeOf(err) != CodeConflict || string(before) != string(after) || !maps.Equal(index, s.byRef) || len(s.repoRenames) != 0 || len(s.repoTargets) != 0 || eng.LastSeq() != 0 {
						t.Fatal("collision changed state", err)
					}
				} else if err != nil || s.byRef["Acme/NewApp#7"] != "I1" || s.byRef["Acme/NewApp#8"] != "I2" || s.byRef["old/app-extra#7"] != "I3" {
					t.Fatal(s.byRef, err)
				}
			})
		}
	}
}

func TestRenameApplyPreservesHistory(t *testing.T) {
	s := NewState()
	old := Event{Seq: 1, ID: "old/app/event", Type: "example", Data: json.RawMessage(`{"repo":"old/app"}`)}
	s.lastEvent = old
	s.seen[old.ID] = struct{}{}
	s.repoRenames["old/app-legacy"] = "old/app"
	if err := s.applyRepoRenamed(Event{Seq: 2, Data: json.RawMessage(`{"from":"old/app","to":"Acme/NewApp"}`)}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.lastEvent, old) || string(s.lastEvent.Data) != `{"repo":"old/app"}` || !reflect.DeepEqual(s.seen, map[string]struct{}{old.ID: {}}) || s.repoRenames["old/app-legacy"] != "Acme/NewApp" {
		t.Fatal("historical metadata changed")
	}
}

func containsRenameRepo(value, repo string) bool {
	value, repo = strings.ToLower(value), strings.ToLower(repo)
	if repo == "" {
		return false
	}
	ownerByte := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-'
	}
	for offset := 0; offset < len(value); {
		i := strings.Index(value[offset:], repo)
		if i < 0 {
			return false
		}
		i += offset
		end := i + len(repo)
		left := i == 0 || !ownerByte(value[i-1])
		right := end == len(value) || !(ownerByte(value[end]) || value[end] == '_' || value[end] == '.')
		if !right && strings.HasSuffix(value[:i], "https://github.com/") && strings.HasPrefix(value[end:], ".git") {
			cloneEnd := end + len(".git")
			right = cloneEnd == len(value) || strings.ContainsRune("/?# \t\r\n", rune(value[cloneEnd]))
		}
		if left && right {
			return true
		}
		offset = i + 1
	}
	return false
}

func TestRenameInventoryTokens(t *testing.T) {
	for _, test := range []struct {
		value string
		want  bool
	}{
		{"acme/app", true}, {"ACME/App#7", true}, {"github acme/app project=acme/3", true},
		{"github:I1.1:acme/app#7:review:R1/0", true}, {"acme/app-extra", false},
		{"acme/app-extra#7 acme/app#8", true}, {"acme/app-extra ACME/APP", true},
		{"other/acme/app", true}, {"a/b/acme/app", true}, {"prefix/acme/app#7", true},
		{"https://github.com/acme/app/pull/7", true}, {"https://github.com/ACME/APP/pull/7", true},
		{"other-acme/app", false}, {"xacme/app", false}, {"1acme/app", false},
		{"acme/app.git", false}, {"acme/app_extra", false}, {"acme/application", false},
		{"acme/app7", false}, {"other-acme/app acme/app.git prefix/ACME/APP#7", true},
		{"acme/app.git prefix/acme/app-extra", false}, {"", false},
		{"https://github.com/acme/app.git", true}, {"https://github.com/ACME/APP.git/", true},
		{"https://github.com/acme/app.git?ref=main", true}, {"https://github.com/acme/app.git_extra", false},
		{"https://github.com/acme/app.git-extra", false}, {"https://example.com/acme/app.git", false},
	} {
		if got := containsRenameRepo(test.value, "acme/app"); got != test.want {
			t.Errorf("%q: got %t", test.value, got)
		}
	}
}

func TestRenameInventoryRepoNameCharacters(t *testing.T) {
	for _, repo := range []string{"acme/app.git", "acme/app_extra", "acme/app.extra"} {
		for _, value := range []string{repo, strings.ToUpper(repo) + "#7", "prefix/" + repo, "https://github.com/" + repo + "/pull/7", "https://github.com/" + repo + ".git"} {
			if !containsRenameRepo(value, repo) {
				t.Errorf("%q: missing %q", value, repo)
			}
		}
		for _, value := range []string{repo + "-extra", repo + "_extra", repo + ".extra"} {
			if containsRenameRepo(value, repo) {
				t.Errorf("%q: matched distinct repo %q", value, repo)
			}
		}
	}
}

func TestRenameRefCollisionsHistoricalAndSameOwner(t *testing.T) {
	for _, sameOwner := range []bool{false, true} {
		s := NewState()
		s.Items["I1"] = &Item{ID: "I1", Ref: "old/app#7", Status: ItemDropped}
		s.Items["I2"] = &Item{ID: "I2", Ref: "old/app#7", Status: ItemReady}
		s.byRef["old/app#7"] = "I2"
		if sameOwner {
			s.byRef["OLD/APP#7"] = "I2"
		}
		if s.repoRenameCollides("old/app", "Acme/NewApp") {
			t.Fatal("shared historical ref or same owner collided")
		}
		ev := Event{Seq: 1, Type: EvRepoRenamed, Data: json.RawMessage(`{"from":"old/app","to":"Acme/NewApp"}`)}
		if err := s.Apply(ev); err != nil {
			t.Fatal(err)
		}
		if len(s.byRef) != 1 || s.byRef["Acme/NewApp#7"] != "I2" || s.Items["I1"].Ref != "Acme/NewApp#7" || s.itemByRef("OLD/APP#7").ID != "I2" || s.itemByRef("acme/newapp#7").ID != "I2" {
			t.Fatal(s.byRef)
		}
	}
}

func TestRenameAdoptedProvenanceDeterministic(t *testing.T) {
	ev := Event{Seq: 1, Type: EvRepoRenamed, Data: json.RawMessage(`{"from":"old/app","to":"Acme/NewApp"}`)}
	var expected map[sourceProvenance]map[string]int64
	for i := range 40 {
		s := NewState()
		keys := []sourceProvenance{{"default", "issues", "github old/app"}, {"default", "issues", "github OLD/APP"}}
		if i%2 == 0 {
			slices.Reverse(keys)
		}
		for _, key := range keys {
			s.adoptedFrom[key] = map[string]int64{"old/app#7": 4, "OLD/APP#7": 9, "other/app#8": 2}
			if key.target == "github old/app" {
				s.adoptedFrom[key]["old/app#9"] = 12
			} else {
				s.adoptedFrom[key]["OLD/APP#9"] = 3
				s.adoptedFrom[key]["old/app#10"] = 6
			}
		}
		s.adoptedFrom[sourceProvenance{"other", "issues", "github other/app"}] = map[string]int64{"other/app#1": 3}
		before := s.adoptedFrom
		s.repoFollowed("old/app")
		if !reflect.DeepEqual(before, s.adoptedFrom) {
			t.Fatal("read-only visitor changed provenance")
		}
		if err := s.Apply(ev); err != nil {
			t.Fatal(err)
		}
		key := sourceProvenance{"default", "issues", "github acme/newapp"}
		if len(s.adoptedFrom) != 2 || !maps.Equal(s.adoptedFrom[key], map[string]int64{"Acme/NewApp#7": 9, "Acme/NewApp#9": 12, "Acme/NewApp#10": 6, "other/app#8": 2}) || s.adoptedFrom[sourceProvenance{"other", "issues", "github other/app"}]["other/app#1"] != 3 {
			t.Fatal(s.adoptedFrom)
		}
		if expected != nil && !reflect.DeepEqual(expected, s.adoptedFrom) {
			t.Fatal("nondeterministic replay")
		}
		expected = s.adoptedFrom
	}
}
