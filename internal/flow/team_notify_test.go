package flow

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTeamNotifyLegacyEventFixture(t *testing.T) {
	file, err := os.Open("testdata/team_notify_legacy.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	state := NewState()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var event Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if err := state.Apply(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)
	want := RegisteredPR{Repo: "acme/app", Number: 1, FirstSeenAt: start, NoticedAt: start.Add(time.Minute), EndedAt: start.Add(2 * time.Minute),
		EndState: "closed", Workstream: "default", ItemID: "I1", SliceID: "I1.1", SliceTitle: "Example PR", LegacyTeam: "example",
		recordedMergeAt: start.Add(4 * time.Minute), recordedMergeReachAt: start.Add(4 * time.Minute)}
	if len(state.prRegistry) != 1 || !reflect.DeepEqual(state.prRegistry["acme/app#1"], want) {
		t.Fatalf("legacy replay: got %+v, want %+v", state.prRegistry, want)
	}
	routes := map[string]TeamRoute{"acme/app": {Since: start, Team: "example", Stages: []string{"merged"}}}
	page := state.teamNotifyCandidates(routes, nil, nil, nil, 5, TeamStagesPolicy{Stages: []string{"merged"}, StagesSince: start.Add(3 * time.Minute)})
	if len(page.Candidates) != 1 || page.Candidates[0].Ended == nil || page.Candidates[0].Ended.State != "merged" ||
		!page.Candidates[0].Ended.ReachAt.Equal(want.recordedMergeReachAt) {
		t.Fatalf("staged replay did not discover the recorded merge: %+v", page.Candidates)
	}
}

func TestTeamNotifyStagedRegistryReplay(t *testing.T) {
	first := time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)
	state := NewState()
	var events []Event
	apply := func(kind string, payload any) {
		t.Helper()
		events = append(events, applyNotifyEvent(t, state, kind, first.Add(time.Duration(len(events))*time.Minute), payload))
	}
	const key, head, next = "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	apply(EvPRAdopted, prAdopted{ItemID: "I1", Workstream: "default", SliceID: "I1.1", Repo: "acme/app", Number: 1, HeadSHA: head})
	apply(EvPREnded, prEnded{PR: key, State: "closed", Draft: true, Staged: true, ReachAt: first})
	apply(EvPROpened, prOpened{SliceID: "I1.1", Repo: "acme/app", Number: 1, HeadSHA: head})
	apply(EvChecksCompleted, checksCompleted{SliceID: "I1.1", HeadSHA: head, Success: true})
	apply(EvPRApproved, prApproved{SliceID: "I1.1", HeadSHA: head})
	if pr := state.prRegistry[key]; pr.EndState != "closed" || !pr.EndDraft || !pr.EndReachAt.Equal(first) {
		t.Fatalf("recorded PR update affected the closed end: %+v", pr)
	}
	stage := func(name, keyHead, toldHead string) TeamStageNotice {
		return TeamStageNotice{TeamNotice: TeamNotice{PR: key, Team: "example"}, TeamStageAck: TeamStageAck{Stage: name, KeyHead: keyHead, Head: toldHead}}
	}
	apply(EvPRStageNoticesRecorded, prStageNoticesRecorded{Notices: []TeamStageNotice{stage("checks_green", "", head), stage("checks_green", next, next)}})
	apply(EvPRReopened, prReopened{PR: key})
	if pr := state.prRegistry[key]; pr.EndState != "" || pr.EndDraft || !pr.EndReachAt.IsZero() || !pr.EndedAt.IsZero() || !pr.NoticedAt.Equal(events[5].At) {
		t.Fatalf("bad reopened PR: %+v", pr)
	}
	apply(EvPREnded, prEnded{PR: key, State: "closed", Staged: true})
	apply(EvPRStageNoticesRecorded, prStageNoticesRecorded{Notices: []TeamStageNotice{stage("closed", "", next)}})
	apply(EvPRMerged, prMerged{SliceID: "I1.1", MergeDetails: MergeDetails{MergedAt: first.Add(time.Hour)}})
	apply(EvPRStageNoticesRecorded, prStageNoticesRecorded{Notices: []TeamStageNotice{stage("merged", "", next)}})
	if err := state.Apply(Event{Type: EvPRReopened, Data: json.RawMessage(`{"pr":"acme/app#1"}`)}); err == nil {
		t.Fatal("merged end was reopened")
	}
	pr := state.prRegistry[key]
	if pr.EndState != "merged" || !pr.EndedAt.Equal(events[7].At) || !pr.EndReachAt.Equal(first.Add(time.Hour)) || len(pr.acks["example"]) != 4 {
		t.Fatalf("incorrect upgraded end or receipts: %+v", pr)
	}
	if ack := pr.acks["example"][stageKey{"checks_green", ""}]; ack.Head != head || !ack.At.Equal(events[5].At) {
		t.Fatalf("bad empty-key ack: %+v", ack)
	}
	replay := NewState()
	for _, event := range events {
		if err := replay.Apply(event); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(replay.prRegistry, state.prRegistry) {
		t.Fatalf("staged replay mismatch: %+v, want %+v", replay.prRegistry, state.prRegistry)
	}
}

func TestTeamNotifyPathTerminalEvidence(t *testing.T) {
	const key, head, base = "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	first := time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)
	cutoff := first.Add(time.Hour)
	for _, test := range []struct {
		name  string
		reach time.Time
		want  bool
	}{
		{name: "pre-cutoff merge recorded after cutoff", reach: first},
		{name: "unknown live reach falls back to registration"},
		{name: "matching stage still owed", reach: cutoff, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := NewState()
			applyNotifyEvent(t, state, EvPRAdopted, first, prAdopted{ItemID: "I1", Workstream: "default", SliceID: "I1.1", Repo: "acme/app", Number: 1, HeadSHA: head})
			observed := cutoff.Add(time.Minute)
			applyNotifyEvent(t, state, EvPREnded, observed, prEnded{PR: key, State: "closed", Staged: true, Head: head, Base: base})
			applyNotifyEvent(t, state, EvPRRouted, observed, PRRouted{PR: key, Head: head, Base: base, Teams: []string{"example"}})
			applyNotifyEvent(t, state, EvPRMerged, observed, prMerged{SliceID: "I1.1", MergeDetails: MergeDetails{MergedAt: test.reach}})
			policy := TeamStagesPolicy{RoutePaths: true, Stages: []string{"closed"}, TeamStages: map[string][]string{"example": {"merged", "closed"}}, StagesSince: cutoff}
			routes := map[string]TeamRoute{"acme/app": {Since: first}}
			assert := func(want bool) {
				t.Helper()
				page := state.teamNotifyCandidates(routes, nil, nil, nil, 5, policy)
				repos := state.teamNotifyRepos(first, "", nil, nil, 200, policy)
				if (len(page.Candidates) > 0) != want || (len(repos.Repos) > 0) != want {
					t.Fatalf("want candidate=%v, got %+v %+v", want, page, repos)
				}
			}
			assert(true)
			applyNotifyEvent(t, state, EvPREnded, observed, prEnded{PR: key, State: "merged", Staged: true, ReachAt: test.reach, Head: head, Base: base})
			for _, stage := range []string{"closed", "merged"} {
				assert(test.want)
				applyNotifyEvent(t, state, EvPRStageNoticesRecorded, observed, prStageNoticesRecorded{Notices: []TeamStageNotice{{
					TeamNotice: TeamNotice{PR: key, Team: "example"}, TeamStageAck: TeamStageAck{Stage: stage, Head: head},
				}}})
			}
			assert(false)
		})
	}
}

func TestTeamNotifyPathTerminalDebtAcrossTeams(t *testing.T) {
	const key, head, base = "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	first := time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)
	ended := first.Add(time.Hour)
	state := NewState()
	applyNotifyEvent(t, state, EvPRAdopted, first, prAdopted{ItemID: "I1", Workstream: "default", SliceID: "I1.1", Repo: "acme/app", Number: 1, HeadSHA: head})
	applyNotifyEvent(t, state, EvPREnded, ended, prEnded{PR: key, State: "merged", Staged: true, Head: head, Base: base, ReachAt: ended})
	policy := TeamStagesPolicy{RoutePaths: true, Stages: []string{"merged"}, TeamStages: map[string][]string{"watch": {"ready"}}}
	routes := map[string]TeamRoute{"acme/app": {Since: first}}
	check := func(want bool) {
		t.Helper()
		page := state.teamNotifyCandidates(routes, nil, nil, nil, 5, policy)
		repos := state.teamNotifyRepos(first, "", nil, nil, 200, policy)
		if (len(page.Candidates) > 0) != want || (len(repos.Repos) > 0) != want {
			t.Fatalf("want candidate=%v, got %+v and %+v", want, page, repos)
		}
	}
	check(true)
	applyNotifyEvent(t, state, EvPRRouted, ended, PRRouted{PR: key, Head: head, Base: base, Teams: []string{"alpha", "bravo", "watch"}})
	for _, receipt := range []struct{ team, stage string }{{"alpha", "merged"}, {"bravo", "closed"}, {"bravo", "merged"}} {
		check(true)
		applyNotifyEvent(t, state, EvPRStageNoticesRecorded, ended, prStageNoticesRecorded{Notices: []TeamStageNotice{{
			TeamNotice: TeamNotice{PR: key, Team: receipt.team}, TeamStageAck: TeamStageAck{Stage: receipt.stage, Head: head},
		}}})
	}
	check(false)
}

func TestTeamNotifyPathEvidencePaging(t *testing.T) {
	state := NewState()
	now := time.Now().UTC()
	const head, base = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for idx, repo := range []string{"acme/app", "acme/outside"} {
		item := fmt.Sprintf("I%d", idx+1)
		key := repo + "#1"
		applyNotifyEvent(t, state, EvPRAdopted, now, prAdopted{ItemID: item, Workstream: "default", SliceID: item + ".1", Repo: repo, Number: 1, HeadSHA: head})
		state.Items[item].Title = strings.Repeat("<", NotifyRecordBudget/10)
		applyNotifyEvent(t, state, EvPRRouted, now, PRRouted{PR: key, Head: head, Base: base, Teams: []string{"example"}})
		applyNotifyEvent(t, state, EvPRStageNoticesRecorded, now, prStageNoticesRecorded{Notices: []TeamStageNotice{{
			TeamNotice: TeamNotice{PR: key, Team: "example"}, TeamStageAck: TeamStageAck{Stage: "checks_green", KeyHead: head, Head: head},
		}}})
	}
	policy := TeamStagesPolicy{RoutePaths: true, Stages: []string{"ready"}}
	routes := map[string]TeamRoute{"acme/app": {Since: now}, "acme/outside": {Since: now, carryOnly: true}}
	carry := []string{"acme/outside#1", "acme/outside#1"}
	first := state.teamNotifyCandidates(routes, nil, carry, nil, 10, policy)
	second := state.teamNotifyCandidates(routes, first.Next, nil, nil, 10, policy)
	for idx, page := range []TeamCandidates{first, second} {
		body, err := json.Marshal(page)
		if err != nil || len(body) > NotifyRecordBudget || len(page.Candidates) != 1 || page.Exhausted != (idx == 1) {
			t.Fatalf("page %d: size=%d candidates=%d exhausted=%v err=%v", idx, len(body), len(page.Candidates), page.Exhausted, err)
		}
		got := page.Candidates[0]
		if got.PR != []string{"acme/outside#1", "acme/app#1"}[idx] || !got.Routed.Matches(head, base) || !slices.Equal(got.TeamAcks["example"], []TeamStageAck{{Stage: "checks_green", KeyHead: head, Head: head}}) {
			t.Fatalf("route or receipt evidence lost on page %d", idx)
		}
	}
}

func TestTeamNoticeState(t *testing.T) {
	ctx := t.Context()
	storage := &holdTestStore{}
	eng, err := NewEngine(ctx, DefaultConfig(), storage, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	const repo, key, head = "acme/app", "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := eng.AdoptPR(ctx, "instance", "", Adoption{Repo: repo, HeadRepo: repo, Number: 1, Branch: "example", HeadSHA: head, Author: "pat", Title: "Example"}); err != nil {
		t.Fatal(err)
	}
	notices := []TeamNotice{{PR: key, Team: "example"}}
	stages := []TeamStageNotice{{TeamNotice: notices[0], TeamStageAck: TeamStageAck{Stage: "ready", Head: head}}}
	before := eng.LastSeq()
	count := len(storage.events)
	for _, invalid := range []string{strings.Repeat("a", MaxTeamNoticeState+1), "\x00", "\xff"} {
		if _, err := eng.RecordTeamNotices(ctx, "instance", notices, &invalid); CodeOf(err) != CodeInvalid {
			t.Fatalf("expected invalid state error: %v", err)
		}
		if _, err := eng.RecordStageNotices(ctx, "instance", stages, &invalid); CodeOf(err) != CodeInvalid {
			t.Fatalf("expected invalid staged state error: %v", err)
		}
		if eng.LastSeq() != before || len(storage.events) != count {
			t.Fatal("invalid state appended events")
		}
	}
	for _, step := range []struct {
		state  string
		events []string
	}{
		{"", []string{EvPRNoticesRecorded}},
		{"line\n\t界", []string{EvTeamNoticeStateUpdated}},
		{"line\n\t界", nil},
		{"", []string{EvTeamNoticeStateUpdated}},
	} {
		result, err := eng.RecordTeamNotices(ctx, "instance", notices, &step.state)
		var types []string
		for _, event := range result.Events {
			types = append(types, event.Type)
		}
		if err != nil || !slices.Equal(types, step.events) || eng.TeamNoticeState() != step.state {
			t.Fatalf("state update: events %v, error %v", types, err)
		}
		eng, err = NewEngine(ctx, DefaultConfig(), storage, time.Now)
		if err != nil || eng.TeamNoticeState() != step.state {
			t.Fatalf("replay did not restore state: %v", err)
		}
	}
	for _, raw := range []string{`null`, `"\ud800"`, `"\udc00"`, `"\u0000"`} {
		if _, ok := DecodeTeamNoticeState(json.RawMessage(raw)); ok {
			t.Errorf("accepted invalid state: %s", raw)
		}
	}
	for _, step := range []struct {
		state  string
		events []string
	}{
		{"", []string{EvPRStageNoticesRecorded}},
		{strings.Repeat("a", MaxTeamNoticeState), []string{EvTeamNoticeStateUpdated}},
		{strings.Repeat("a", MaxTeamNoticeState), nil},
		{"", []string{EvTeamNoticeStateUpdated}},
	} {
		result, err := eng.RecordStageNotices(ctx, "instance", stages, &step.state)
		var types []string
		for _, event := range result.Events {
			types = append(types, event.Type)
		}
		if err != nil || !slices.Equal(types, step.events) || eng.TeamNoticeState() != step.state {
			t.Fatalf("staged update: %v (%v)", types, err)
		}
		eng, err = NewEngine(ctx, DefaultConfig(), storage, time.Now)
		if err != nil || eng.TeamNoticeState() != step.state {
			t.Fatalf("staged replay: %v", err)
		}
	}
	for _, raw := range []string{`{}`, `{"state":null}`, `{"state":"ok","unknown":true}`, `{"state":"\ud800"}`, `{"state":"\u0000"}`, `{"state":"` + strings.Repeat("a", MaxTeamNoticeState+1) + `"}`} {
		if err := eng.state.applyTeamNoticeStateUpdated(Event{Data: json.RawMessage(raw)}); err == nil {
			t.Fatal("invalid event accepted")
		}
	}
	for raw, want := range map[string]string{`"�"`: "�", `"\ufffd"`: "�", `"\ud83d\ude00"`: "😀"} {
		if got, ok := DecodeTeamNoticeState(json.RawMessage(raw)); !ok || got != want {
			t.Fatalf("valid state rejected: %s", raw)
		}
	}
	eng.state.teamNoticeState = "example-private-state"
	encoded, err := json.Marshal(eng.state)
	if err != nil || strings.Contains(string(encoded), "example-private-state") {
		t.Fatal("state exposed in generic JSON")
	}
}

func TestStateSizeLimits(t *testing.T) {
	const limit = 256 * 1024
	if MaxTeamNoticeState != limit {
		t.Errorf("MaxTeamNoticeState = %d, want %d", MaxTeamNoticeState, limit)
	}
	if MaxPublisherState != limit {
		t.Errorf("MaxPublisherState = %d, want %d", MaxPublisherState, limit)
	}
	accepted := strings.Repeat("a", limit)
	rejected := accepted + "a"
	if !ValidTeamNoticeState(accepted) || ValidTeamNoticeState(rejected) {
		t.Fatal("team notice validator did not enforce the exact byte limit")
	}
	const repo, key, head = "acme/app", "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, stage := range []bool{false, true} {
		name := "RecordTeamNotices"
		if stage {
			name = "RecordStageNotices"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			storage := &holdTestStore{}
			eng, err := NewEngine(ctx, DefaultConfig(), storage, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := eng.AdoptPR(ctx, "instance", "", Adoption{Repo: repo, HeadRepo: repo, Number: 1, Branch: "example", HeadSHA: head, Author: "pat", Title: "Example"}); err != nil {
				t.Fatal(err)
			}
			notice := TeamNotice{PR: key, Team: "example"}
			record := func(state *string) (Result, error) {
				if stage {
					return eng.RecordStageNotices(ctx, "instance", []TeamStageNotice{{TeamNotice: notice, TeamStageAck: TeamStageAck{Stage: "ready", Head: head}}}, state)
				}
				return eng.RecordTeamNotices(ctx, "instance", []TeamNotice{notice}, state)
			}
			before, count := eng.LastSeq(), len(storage.events)
			if _, err := record(&rejected); CodeOf(err) != CodeInvalid {
				t.Fatalf("oversized state: code %v, want %v", CodeOf(err), CodeInvalid)
			}
			if eng.LastSeq() != before || len(storage.events) != count || eng.TeamNoticeState() != "" {
				t.Fatal("oversized state changed stored data")
			}
			if _, err := record(&accepted); err != nil {
				t.Fatalf("exact-cap state rejected: code %v", CodeOf(err))
			}
			if got := eng.TeamNoticeState(); got != accepted {
				t.Fatalf("stored state mismatch: %d bytes", len(got))
			}
			if !slices.ContainsFunc(storage.events[count:], func(event Event) bool { return event.Type == EvTeamNoticeStateUpdated }) {
				t.Fatal("missing team notice state event")
			}
		})
	}
	t.Run("AdvancePublisher", func(t *testing.T) {
		ctx := t.Context()
		storage := &holdTestStore{}
		eng, err := NewEngine(ctx, DefaultConfig(), storage, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		accepted := json.RawMessage(`"` + strings.Repeat("a", limit-2) + `"`)
		rejected := json.RawMessage(`"` + strings.Repeat("a", limit-1) + `"`)
		before, count := eng.LastSeq(), len(storage.events)
		if _, err := eng.AdvancePublisher(ctx, "instance", DefaultWorkstream, "board", 0, 0, rejected); CodeOf(err) != CodeInvalid {
			t.Fatalf("oversized publisher state: code %v, want %v", CodeOf(err), CodeInvalid)
		}
		cursor, state := eng.Publisher(DefaultWorkstream, "board")
		if eng.LastSeq() != before || len(storage.events) != count || cursor != 0 || len(state) != 0 {
			t.Fatal("oversized publisher state changed stored data")
		}
		if _, err := eng.AdvancePublisher(ctx, "instance", DefaultWorkstream, "board", 0, 0, accepted); err != nil {
			t.Fatalf("exact-cap publisher state rejected: code %v", CodeOf(err))
		}
		cursor, state = eng.Publisher(DefaultWorkstream, "board")
		if cursor != 0 || !slices.Equal(state, accepted) {
			t.Fatalf("stored publisher state mismatch: cursor %d, %d bytes", cursor, len(state))
		}
		if !slices.ContainsFunc(storage.events[count:], func(event Event) bool { return event.Type == EvPublisherAdvanced }) {
			t.Fatal("missing publisher state event")
		}
	})
}

func TestTeamNotifyFirstThreadWins(t *testing.T) {
	ctx := t.Context()
	first := time.Now().UTC()
	storage := &holdTestStore{}
	eng, err := NewEngine(ctx, DefaultConfig(), storage, func() time.Time { return first })
	if err != nil {
		t.Fatal(err)
	}
	const repo, key, head = "acme/app", "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := eng.AdoptPR(ctx, "instance", "", Adoption{Repo: repo, HeadRepo: repo, Number: 1, Branch: "example", HeadSHA: head, Author: "pat", Title: "Example"}); err != nil {
		t.Fatal(err)
	}
	notice := func(team, stage, thread string) TeamStageNotice {
		return TeamStageNotice{TeamNotice: TeamNotice{PR: key, Team: team}, TeamStageAck: TeamStageAck{Stage: stage, Head: head}, Thread: thread}
	}
	record := func(notices ...TeamStageNotice) []TeamStageNotice {
		t.Helper()
		result, err := eng.RecordStageNotices(ctx, "instance", notices, nil)
		var event prStageNoticesRecorded
		if err != nil || len(result.Events) != 1 || json.Unmarshal(result.Events[0].Data, &event) != nil {
			t.Fatalf("bad stage record: %+v (%v)", result, err)
		}
		return event.Notices
	}
	if _, err := eng.RecordStageNotices(ctx, "instance", []TeamStageNotice{notice("example", "ready", "invalid\n")}, nil); CodeOf(err) != CodeInvalid {
		t.Fatalf("invalid thread returned %v", err)
	}
	if got := record(notice("example", "ready", "first")); got[0].Thread != "first" {
		t.Fatal("first thread was not recorded")
	}
	if got := record(notice("example", "checks_green", "later")); got[0].Thread != "" {
		t.Fatal("later thread was written")
	}
	got := record(notice("team", "ready", "other first"), notice("team", "checks_green", "other later"))
	if len(got) != 2 || got[0].Thread != "other first" || got[1].Thread != "" {
		t.Fatal("first thread in the same request did not win")
	}
	if _, err := eng.RecordPREnded(ctx, "instance", key, "closed", true, false, first); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RecordPRReopened(ctx, "instance", key); err != nil {
		t.Fatal(err)
	}
	replay, err := NewEngine(ctx, DefaultConfig(), storage, func() time.Time { return first })
	if err != nil {
		t.Fatal(err)
	}
	stages := []string{"approved"}
	for team, want := range map[string]string{"example": "first", "team": "other first", "acme": ""} {
		page, err := replay.TeamNotifyCandidates([]TeamRoute{{Repo: repo, Since: first, Team: team, Stages: stages}}, nil, nil, nil, 1, TeamStagesPolicy{Stages: stages})
		if err != nil || len(page.Candidates) != 1 || page.Candidates[0].Thread != want {
			t.Fatalf("wrong thread after replay for %s: %+v (%v)", team, page, err)
		}
	}
	page, err := replay.TeamNotifyCandidates([]TeamRoute{{Repo: repo, Since: first}}, nil, nil, nil, 1, TeamStagesPolicy{})
	if err != nil || len(page.Candidates) != 0 {
		t.Fatalf("legacy mode reissued a staged PR: %+v (%v)", page, err)
	}
}

func TestTeamNotifyInReviewEvidence(t *testing.T) {
	const key, head = "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	state := NewState()
	now := time.Now().UTC()
	applyNotifyEvent(t, state, EvPRAdopted, now, prAdopted{ItemID: "I1", Workstream: "default", SliceID: "I1.1", Repo: "acme/app", Number: 1, HeadSHA: head})
	evidence := func(want string) {
		t.Helper()
		got := state.teamStageEvidence(state.prRegistry[key])
		if got.InReviewSHA != want || (want != "" && !got.InReviewAt.Equal(now)) {
			t.Fatalf("unexpected admission evidence: %+v", got)
		}
	}
	applyNotifyEvent(t, state, EvPRReadyForReview, now, sliceRef{SliceID: "I1.1"})
	evidence("")
	applyNotifyEvent(t, state, EvPRReadyForReview, now, prReadyForReview{SliceID: "I1.1", AfterHold: true})
	evidence(head)
	applyNotifyEvent(t, state, EvPRApproved, now.Add(time.Minute), prApproved{SliceID: "I1.1", HeadSHA: head})
	evidence(head)
	applyNotifyEvent(t, state, EvPROpened, now.Add(time.Minute), prOpened{SliceID: "I1.1", Repo: "acme/app", Number: 1, HeadSHA: strings.Repeat("b", 40)})
	evidence("")
	if !TeamStagePerHead(TeamStageInReview) {
		t.Fatal("in_review must be per-head eligible")
	}
}

func TestTeamNotifyStageCandidacy(t *testing.T) {
	state := NewState()
	const key = "acme/app#1"
	now := time.Now().UTC()
	applyNotifyEvent(t, state, EvPRAdopted, now, prAdopted{ItemID: "I1", Workstream: "default", SliceID: "I1.1", Repo: "acme/app", Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
	stage := func(team string, want bool, stages ...string) {
		t.Helper()
		policy := TeamStagesPolicy{Stages: stages}
		routes := map[string]TeamRoute{"acme/app": {Since: now, Team: team, Stages: stages}}
		page := state.teamNotifyCandidates(routes, nil, nil, nil, 5, policy)
		if got := len(page.Candidates) != 0; got != want {
			t.Fatalf("%v for %s: candidate = %v, want %v", stages, team, got, want)
		}
	}
	stage("example", true, "ready")
	applyNotifyEvent(t, state, EvPRNoticesRecorded, now, prNoticesRecorded{Notices: []TeamNotice{{PR: key, Team: "example"}}})
	stage("example", false, "ready")
	stage("other", true, "ready")
	applyNotifyEvent(t, state, EvPREnded, now, prEnded{PR: key, State: "closed", Staged: true})
	stage("example", true, "ready", "approved")
	applyNotifyEvent(t, state, EvPROpened, now, prOpened{SliceID: "I1.1", Repo: "acme/app", Number: 2, HeadSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"})
	delete(state.prRegistry, "acme/app#2")
	stage("example", false, "ready", "approved")
	stage("example", true, "closed")
}

func TestTeamNotifyCandidacyUsesStageFloor(t *testing.T) {
	state := NewState()
	const key, head = "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	now := time.Now().UTC()
	applyNotifyEvent(t, state, EvPRAdopted, now, prAdopted{ItemID: "I1", Workstream: "default", SliceID: "I1.1", Repo: "acme/app", Number: 1, HeadSHA: head})
	tell := func(stage string) {
		t.Helper()
		applyNotifyEvent(t, state, EvPRStageNoticesRecorded, now, prStageNoticesRecorded{Notices: []TeamStageNotice{{
			TeamNotice: TeamNotice{PR: key, Team: "example"}, TeamStageAck: TeamStageAck{Stage: stage, Head: head},
		}}})
	}
	check := func(want bool, perHead bool, team string, stages ...string) {
		t.Helper()
		policy := TeamStagesPolicy{Stages: stages, PerHead: perHead}
		route := TeamRoute{Team: team, Since: now, Stages: stages}
		if got := state.owesTeamAck(state.prRegistry[key], route, policy); got != want {
			t.Fatalf("owes(%q, %v, per_head=%v) = %v, want %v", team, stages, perHead, got, want)
		}
	}
	tell("checks_green")
	check(true, true, "example", "ready", "checks_green")
	check(false, true, "example", "ready")
	check(true, false, "example", "review_ready")
	tell("review_ready")
	check(false, true, "example", "checks_green")
	check(false, false, "example", "review_ready")
	check(true, true, "example", "review_ready")
	check(true, false, "", "review_ready")
	tell("approved")
	check(false, true, "example", "review_ready")
	check(false, false, "example", "ready", "checks_green", "approved")
	check(false, true, "example", "checks_green", "approved")
	check(true, false, "other", "ready", "approved")
	check(true, false, "", "ready", "approved")
	applyNotifyEvent(t, state, EvPREnded, now, prEnded{PR: key, State: "closed", Staged: true})
	check(true, false, "example", "ready", "approved", "closed")
	tell("closed")
	check(false, false, "example", "ready", "approved", "closed")
}

func TestTeamNotifyEndCutoffCandidacy(t *testing.T) {
	const key, head = "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	first := time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)
	cutoff, later := first.Add(time.Minute), first.Add(2*time.Minute)
	seed := func(t *testing.T) *State {
		t.Helper()
		state := NewState()
		applyNotifyEvent(t, state, EvPRAdopted, first, prAdopted{ItemID: "I1", Workstream: "default", SliceID: "I1.1", Repo: "acme/app", Number: 1, HeadSHA: head})
		return state
	}
	check := func(t *testing.T, state *State, stage string, want bool) {
		t.Helper()
		policy := TeamStagesPolicy{Stages: []string{stage}, StagesSince: cutoff}
		route := TeamRoute{Team: "example", Since: first, Stages: policy.Stages}
		if got := state.owesTeamAck(state.prRegistry[key], route, policy); got != want {
			t.Fatalf("owes %s = %v, want %v (PR: %+v)", stage, got, want, state.prRegistry[key])
		}
	}
	t.Run("merge reach overrides old close observation", func(t *testing.T) {
		state := seed(t)
		applyNotifyEvent(t, state, EvPREnded, first, prEnded{PR: key, State: "closed", Staged: true, ReachAt: first})
		applyNotifyEvent(t, state, EvPRMerged, later, prMerged{SliceID: "I1.1", MergeDetails: MergeDetails{MergedAt: cutoff}})
		if !state.prRegistry[key].EndedAt.Equal(first) {
			t.Fatal("original end observation was lost")
		}
		check(t, state, "merged", true)
	})
	for _, stage := range []string{"closed", "merged"} {
		t.Run("unread legacy "+stage, func(t *testing.T) {
			state := seed(t)
			applyNotifyEvent(t, state, EvPREnded, later, prEnded{PR: key, State: stage})
			check(t, state, stage, true)
			applyNotifyEvent(t, state, EvPREnded, later, prEnded{PR: key, State: stage, Staged: true, ReachAt: first})
			check(t, state, stage, false)
		})
	}
	t.Run("prior stage ack is not an end read", func(t *testing.T) {
		state := seed(t)
		applyNotifyEvent(t, state, EvPRStageNoticesRecorded, first, prStageNoticesRecorded{Notices: []TeamStageNotice{{
			TeamNotice: TeamNotice{PR: key, Team: "example"}, TeamStageAck: TeamStageAck{Stage: "ready", Head: head},
		}}})
		applyNotifyEvent(t, state, EvPRMerged, later, prMerged{SliceID: "I1.1"})
		check(t, state, "merged", true)
		applyNotifyEvent(t, state, EvPREnded, later, prEnded{PR: key, State: "merged", Staged: true})
		check(t, state, "merged", false)
	})
	t.Run("merge observed before cutoff does not need a live read", func(t *testing.T) {
		state := seed(t)
		applyNotifyEvent(t, state, EvPREnded, first, prEnded{PR: key, State: "merged"})
		check(t, state, "merged", false)
	})
	t.Run("merge recorded after cutoff needs a live read despite earlier close", func(t *testing.T) {
		state := seed(t)
		applyNotifyEvent(t, state, EvPREnded, first, prEnded{PR: key, State: "closed"})
		applyNotifyEvent(t, state, EvPRMerged, later, prMerged{SliceID: "I1.1"})
		check(t, state, "merged", true)
	})
}

func TestTeamPRRegistryReplay(t *testing.T) {
	first := time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)
	var events []Event
	seed := func() *State {
		state := NewState()
		state.Items["I2"] = &Item{ID: "I2", Workstream: "default", Status: ItemExecuting, Slices: []string{"S2"}, AutoApproval: &AutoApproval{}}
		state.Slices["S2"] = &Slice{ID: "S2", ItemID: "I2", Workstream: "default", Title: "Withdrawn", Status: SliceQueued}
		return state
	}
	state := seed()
	apply := func(kind string, payload any) {
		t.Helper()
		events = append(events, applyNotifyEvent(t, state, kind, first.Add(time.Duration(len(events))*time.Minute), payload))
	}
	apply(EvPRAdopted, prAdopted{ItemID: "I1", Workstream: "default", SliceID: "S1", SliceTitle: "Example", Repo: "Acme/App", Number: 1})
	apply(EvPROpened, prOpened{SliceID: "S1", Repo: "acme/app", Number: 1, HeadSHA: "new"})
	apply(EvPROpened, prOpened{SliceID: "S1", Repo: "acme/app", Number: 2})
	apply(EvPRMerged, prMerged{SliceID: "S1"})
	apply(EvPROpened, prOpened{SliceID: "S2", Repo: "acme/app", Number: 3})
	apply(EvPlanSentBack, planSentBack{ItemID: "I2", SliceIDs: []string{"S2"}})
	if state.Slices["S2"] != nil {
		t.Fatal("send-back did not delete slice")
	}
	old, _ := state.RegisteredPR("acme/app#1")
	merged, _ := state.RegisteredPR("acme/app#2")
	deleted, _ := state.RegisteredPR("acme/app#3")
	if old.FirstSeenAt != first || !old.EndedAt.IsZero() || merged.EndState != "merged" || deleted.SliceTitle != "Withdrawn" {
		t.Fatalf("unexpected registered PRs: %+v %+v %+v", old, merged, deleted)
	}
	apply(EvPREnded, prEnded{PR: "acme/app#1", State: "closed"})
	apply(EvPREnded, prEnded{PR: "acme/app#1", State: "merged"})
	apply(EvPRNoticesRecorded, prNoticesRecorded{Notices: []TeamNotice{{PR: "acme/app#3", Team: "example"}}})
	old, _ = state.RegisteredPR("acme/app#1")
	deleted, _ = state.RegisteredPR("acme/app#3")
	if old.EndState != "closed" || old.EndedAt != events[6].At || deleted.NoticedAt != events[8].At {
		t.Fatalf("unexpected end or notice: %+v %+v", old, deleted)
	}
	replayed := seed()
	for _, event := range events {
		if err := replayed.Apply(event); err != nil {
			t.Fatal(err)
		}
	}
	for key, want := range state.prRegistry {
		if got, ok := replayed.RegisteredPR(key); !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("replayed %s = %+v; want %+v", key, got, want)
		}
	}
	for _, event := range []Event{
		{Type: EvPREnded, Data: json.RawMessage(`{"pr":"acme/app#1","state":"closed","extra":true}`)},
		{Type: EvPREnded, Data: json.RawMessage(`{"pr":"acme/app#1","state":"closed"}{}`)},
		{Type: EvPRNoticesRecorded, Data: json.RawMessage(`{"notices":[]}`)},
		{Type: EvPRNoticesRecorded, Data: json.RawMessage(`{"notices":[{"pr":"acme/app#3","team":"example","channel":"#team"}]}`)},
	} {
		if err := state.Apply(event); err == nil {
			t.Fatal("accepted invalid event", event.Type, string(event.Data))
		}
	}
}

func TestTeamReposOrderAndCursor(t *testing.T) {
	state := NewState()
	now := time.Now().UTC()
	for _, pr := range []RegisteredPR{
		{Repo: "acme/second", Number: 1, FirstSeenAt: now.Add(time.Minute)},
		{Repo: "acme/app", Number: 9, FirstSeenAt: now}, {Repo: "acme/app", Number: 2, FirstSeenAt: now},
		{Repo: "acme/ended", Number: 1, FirstSeenAt: now, EndedAt: now},
		{Repo: "acme/noticed", Number: 1, FirstSeenAt: now, NoticedAt: now},
		{Repo: "acme/old", Number: 1, FirstSeenAt: now.Add(-time.Nanosecond)},
	} {
		state.prRegistry[prKey(pr.Repo, pr.Number)] = pr
	}
	for _, test := range []struct {
		after string
		limit int
		want  []string
		next  string
	}{
		{"", 200, []string{"acme/app", "acme/second"}, ""},
		{"", 1, []string{"acme/app"}, "acme/app"},
		{"acme/app", 1, []string{"acme/second"}, ""},
		{"acme/second", 200, []string{}, ""},
	} {
		page := state.teamNotifyRepos(now, test.after, nil, nil, test.limit, TeamStagesPolicy{})
		if page.Repos == nil || !slices.Equal(page.Repos, test.want) || page.Exhausted != (test.next == "") ||
			(page.Next == nil) != (test.next == "") || (page.Next != nil && *page.Next != test.next) {
			t.Fatalf("after %q limit %d: %+v", test.after, test.limit, page)
		}
	}
	for _, test := range []struct {
		since time.Time
		after string
		limit int
	}{{time.Time{}, "", 200}, {now, "Acme/App", 200}, {now, "", 0}, {now, "", 201}} {
		engine := &Engine{state: state}
		if _, err := engine.TeamNotifyRepos(test.since, test.after, nil, nil, test.limit, TeamStagesPolicy{}); CodeOf(err) != CodeInvalid {
			t.Fatalf("accepted invalid repos request: %+v (%v)", test, err)
		}
	}
}

func TestTeamNotifyCandidateOwnerProjection(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	engine, err := NewEngine(ctx, DefaultConfig(), &holdTestStore{}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	for number := 1; number <= 2; number++ {
		key := prKey("acme/app", number)
		ref := fmt.Sprintf("EX-%d", number)
		if _, err := engine.SyncBacklog(ctx, "pat", "", "default", []BacklogItem{{Ref: ref, Title: "Example", Owner: "pat", OwnerDefaulted: number == 1, PRs: []string{key}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.AdoptPR(ctx, "instance", "", Adoption{ItemID: fmt.Sprintf("I%d", number), Repo: "acme/app", HeadRepo: "acme/app", Number: number, Branch: fmt.Sprintf("branch-%d", number), HeadSHA: strings.Repeat("a", 40), Author: "pat", Title: "Example"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := engine.SetOwner(ctx, "pat", "", "I2", "team"); err != nil {
		t.Fatal(err)
	}
	engine.View(func(state *State) {
		state.prRegistry["acme/app#3"] = RegisteredPR{Repo: "acme/app", Number: 3, FirstSeenAt: now, Workstream: "default"}
	})
	page, err := engine.TeamNotifyPathCandidates([]string{"acme/app"}, nil, now, nil, nil, nil, 10, TeamStagesPolicy{RoutePaths: true, Stages: []string{"ready"}})
	if err != nil || len(page.Candidates) != 3 {
		t.Fatalf("candidates: %+v (%v)", page, err)
	}
	for index, want := range [][3]string{{"EX-1", "pat", ""}, {"EX-2", "team", "pat"}, {"", "", ""}} {
		got := page.Candidates[index]
		if [3]string{got.Ref, got.ItemOwner, got.SourceOwner} != want {
			t.Fatalf("metadata: %+v, want %v", got, want)
		}
	}
}

func TestTeamNotifyUnroutableMarkers(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	storage := &holdTestStore{}
	engine, err := NewEngine(ctx, DefaultConfig(), storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	const repo, key = "acme/app", "acme/app#1"
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	if _, err := engine.AdoptPR(ctx, "instance", "", Adoption{Repo: repo, HeadRepo: repo, Number: 1, Branch: "example", HeadSHA: head, Author: "pat", Title: "Example"}); err != nil {
		t.Fatal(err)
	}
	marker := PRRouted{PR: key, Head: head, Base: base, Teams: []string{}, Unroutable: &PRUnroutable{Reason: "No owner"}}
	observe := func(marker PRRouted) (Result, error) {
		return engine.ObservePRRoutes(ctx, "instance", []PRRouteObservation{{PR: key, Head: marker.Head, Base: marker.Base, State: "open", Routed: &marker}})
	}
	for _, invalid := range []PRRouted{{PR: key, Head: head, Base: base, Teams: []string{"team"}, Unroutable: marker.Unroutable}, {PR: key, Head: head, Base: base, Teams: []string{}, Unroutable: &PRUnroutable{Reason: " bad "}}} {
		if _, err := observe(invalid); CodeOf(err) != CodeInvalid {
			t.Fatalf("invalid marker: %v", err)
		}
	}
	for index, next := range []PRRouted{marker, marker, {PR: key, Head: head, Base: base, Teams: []string{}, Unroutable: &PRUnroutable{Reason: "Different reason"}}, {PR: key, Head: strings.Repeat("c", 40), Base: base, Teams: []string{}, Unroutable: marker.Unroutable}, {PR: key, Head: head, Base: base, Teams: []string{"team"}}, marker} {
		result, err := observe(next)
		want := 1
		if index == 1 {
			want = 0
		}
		if err != nil || len(result.Events) != want {
			t.Fatalf("transition %d: %+v (%v)", index, result, err)
		}
		if index == 4 && string(result.Events[0].Data) != fmt.Sprintf(`{"pr":%q,"head":%q,"base":%q,"teams":["team"]}`, key, head, base) {
			t.Fatal("routable marker JSON changed")
		}
	}
	replay, err := NewEngine(ctx, DefaultConfig(), storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	page, err := replay.TeamNotifyUnroutable(now, nil, nil, 20)
	if err != nil || page.Count != 1 || page.PRs[0].Reason != "No owner" {
		t.Fatalf("replay: %+v (%v)", page, err)
	}
	replay.View(func(state *State) {
		if err := state.applyPRRouted(Event{Data: json.RawMessage(fmt.Sprintf(`{"pr":%q,"head":%q,"base":%q,"teams":[],"unroutable":{"reason":"No owner","extra":true}}`, key, head, base))}); err == nil {
			t.Fatal("unknown replay field accepted")
		}
	})
}

func TestTeamNotifyUnroutablePagination(t *testing.T) {
	state := NewState()
	now := time.Now().UTC()
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for number := 1; number <= 25; number++ {
		key := prKey("acme/app", number)
		state.prRegistry[key] = RegisteredPR{Repo: "acme/app", Number: number, FirstSeenAt: now, Workstream: "default"}
		applyNotifyEvent(t, state, EvPRRouted, now, PRRouted{PR: key, Head: head, Base: base, Teams: []string{}, Unroutable: &PRUnroutable{Reason: strings.Repeat("x", 256)}})
	}
	state.endRegisteredPR(prEnded{PR: "acme/app#1", State: "closed"}, now)
	engine := &Engine{state: state}
	preview, err := engine.TeamNotifyRepos(now, "", nil, []string{"default"}, 200, TeamStagesPolicy{RoutePaths: true, Stages: []string{"ready"}})
	if err != nil || preview.Unroutable == nil || preview.Unroutable.Count != 24 || len(preview.Unroutable.PRs) != 20 || preview.Unroutable.Next.Number != 21 || preview.Unroutable.Exhausted {
		t.Fatalf("preview: %+v (%v)", preview, err)
	}
	page, err := engine.TeamNotifyUnroutable(now, []string{"default"}, preview.Unroutable.Next, 100)
	if err != nil || page.Count != 24 || len(page.PRs) != 4 || !page.Exhausted || page.PRs[0].PR != "acme/app#22" || page.Next != nil {
		t.Fatalf("page: %+v (%v)", page, err)
	}
	page, err = engine.TeamNotifyUnroutable(now, []string{"other"}, nil, 100)
	if err != nil || page.Count != 0 || !page.Exhausted {
		t.Fatalf("scope: %+v (%v)", page, err)
	}
	page, err = engine.TeamNotifyUnroutable(now.Add(time.Nanosecond), nil, nil, 100)
	if err != nil || page.Count != 0 || !page.Exhausted {
		t.Fatalf("floor: %+v (%v)", page, err)
	}
	state.endRegisteredPR(prEnded{PR: "acme/app#2", State: "merged"}, now)
	page, err = engine.TeamNotifyUnroutable(now, nil, nil, 100)
	if err != nil || page.Count != 23 || page.PRs[0].PR != "acme/app#3" {
		t.Fatalf("merged: %+v (%v)", page, err)
	}
	for _, value := range []any{page, preview} {
		body, err := json.Marshal(value)
		if err != nil || len(body) > NotifyRecordBudget {
			t.Fatalf("budget: %d (%v)", len(body), err)
		}
	}
}

func TestTeamCandidatesOrderAndBudget(t *testing.T) {
	state := NewState()
	now := time.Now().UTC()
	add := func(repo string, number int, at time.Time, title string) string {
		key := prKey(repo, number)
		state.prRegistry[key] = RegisteredPR{Repo: repo, Number: number, FirstSeenAt: at, SliceTitle: title}
		return key
	}
	old := add("acme/app", 1, now.Add(-time.Nanosecond), "Old")
	first := add("acme/app", 2, now, strings.Repeat("<", 80_000))
	second := add("acme/app", 10, now, strings.Repeat("<", 80_000))
	add("acme/app", 11, now, strings.Repeat("<", NotifyRecordBudget/6+1))
	carried := add("acme/app", 12, now, "Carry")
	ended := add("acme/app", 13, now, "Ended")
	state.endRegisteredPR(prEnded{PR: ended, State: "closed"}, now)
	noticed := add("acme/app", 14, now, "Noticed")
	applyNotifyEvent(t, state, EvPRNoticesRecorded, now, prNoticesRecorded{Notices: []TeamNotice{{PR: noticed, Team: "example"}}})
	unmapped := add("acme/unmapped", 1, now, "No route")
	routes := map[string]TeamRoute{"acme/app": {Since: now}}
	page := state.teamNotifyCandidates(routes, nil, []string{carried, old, ended, noticed, unmapped, carried, "acme/app#99"}, nil, 10, TeamStagesPolicy{})
	assert := func(page TeamCandidates, want []string, next int, exhausted bool) {
		t.Helper()
		var keys []string
		for _, pr := range page.Candidates {
			keys = append(keys, pr.PR)
			if pr.ID != TeamNoticeID(pr.PR) {
				t.Fatal("incorrect stable notice id", pr.ID)
			}
		}
		body, err := json.Marshal(page)
		if err != nil || len(body) > NotifyRecordBudget || !slices.Equal(keys, want) || page.Exhausted != exhausted ||
			(next == 0 && page.Next != nil) || (next != 0 && (page.Next == nil || page.Next.Number != next)) {
			t.Fatalf("keys=%v next=%+v exhausted=%t bytes=%d err=%v", keys, page.Next, page.Exhausted, len(body), err)
		}
	}
	assert(page, []string{carried, first}, 2, false)
	assert(state.teamNotifyCandidates(routes, page.Next, []string{carried}, nil, 10, TeamStagesPolicy{}), []string{carried, second}, 11, true)
	assert(state.teamNotifyCandidates(routes, page.Next, []string{carried}, nil, 1, TeamStagesPolicy{}), []string{carried}, 0, false)
}

func TestTeamCandidateOwnersAndBudget(t *testing.T) {
	state := NewState()
	now := time.Now().UTC()
	owners := strings.Repeat("<", NotifyRecordBudget/12-1000)
	state.Items["I1"] = &Item{Owner: owners, SourceOwner: owners + "team"}
	state.Items["I2"] = &Item{Owner: owners, SourceOwner: owners + strings.Repeat("<", 3000)}
	state.Items["I3"] = &Item{Owner: "pat"}
	for number := 1; number <= 4; number++ {
		state.prRegistry[prKey("acme/app", number)] = RegisteredPR{Repo: "acme/app", Number: number, FirstSeenAt: now, ItemID: fmt.Sprintf("I%d", number)}
	}
	routes := map[string]TeamRoute{"acme/app": {Since: now}}
	first := state.teamNotifyCandidates(routes, nil, nil, nil, 1, TeamStagesPolicy{})
	if len(first.Candidates) != 1 || first.Candidates[0].ItemOwner != owners || first.Candidates[0].SourceOwner != owners+"team" || first.Next == nil || first.Next.Number != 2 {
		t.Fatalf("unexpected first page: count=%d next=%+v", len(first.Candidates), first.Next)
	}
	second := state.teamNotifyCandidates(routes, first.Next, nil, nil, 10, TeamStagesPolicy{})
	if len(second.Candidates) != 2 || second.Candidates[0].Number != 3 || second.Candidates[0].ItemOwner != "pat" || second.Candidates[0].SourceOwner != "" || second.Candidates[1].ItemOwner != "" || second.Candidates[1].SourceOwner != "" || !second.Exhausted {
		t.Fatal("incorrect remaining candidates")
	}
	for _, page := range []TeamCandidates{first, second} {
		body, err := json.Marshal(page)
		if err != nil || len(body) > NotifyRecordBudget {
			t.Fatalf("page size=%d err=%v", len(body), err)
		}
	}
}

func TestTeamNotifyWorkstreamScope(t *testing.T) {
	state := NewState()
	engine := &Engine{state: state}
	now := time.Now().UTC()
	add := func(repo string, number int, workstream string) string {
		key := prKey(repo, number)
		state.prRegistry[key] = RegisteredPR{Repo: repo, Number: number, FirstSeenAt: now, Workstream: workstream}
		return key
	}
	for index := range 200 {
		add(fmt.Sprintf("acme/r%03d", index), 1, "excluded")
	}
	outside := add("acme/z", 1, "excluded")
	inside := add("acme/z", 2, "default")
	older := add("acme/old", 1, "default")
	oldPR := state.prRegistry[older]
	oldPR.FirstSeenAt = now.Add(-time.Second)
	state.prRegistry[older] = oldPR
	ended := add("acme/ended", 1, "default")
	state.endRegisteredPR(prEnded{PR: ended, State: TeamStageClosed}, now)
	noticed := add("acme/noticed", 1, "default")
	applyNotifyEvent(t, state, EvPRNoticesRecorded, now, prNoticesRecorded{Notices: []TeamNotice{{PR: noticed, Team: "example"}}})
	carry := []string{inside, ended, outside, older, inside, noticed, "acme/unknown#1"}
	for _, test := range []struct {
		name                 string
		scope                []string
		after                string
		limit                int
		wantRepos, wantCarry []string
	}{
		{"no matches", []string{"other"}, "", 200, nil, nil},
		{"after 200 excluded repos", []string{"default"}, "", 200, []string{"acme/z"}, []string{inside, older}},
		{"before limit of one", []string{"default"}, "", 1, []string{"acme/z"}, []string{inside, older}},
		{"carry ignores cursor and cutoff without scope", nil, "acme/z", 1, nil, []string{inside, outside, older}},
	} {
		t.Run(test.name, func(t *testing.T) {
			page, err := engine.TeamNotifyRepos(now, test.after, carry, test.scope, test.limit, TeamStagesPolicy{})
			if err != nil || page.Repos == nil || !slices.Equal(page.Repos, test.wantRepos) || !page.Exhausted || page.Next != nil || !slices.Equal(page.Carry, test.wantCarry) {
				t.Fatalf("repos: %+v (%v)", page, err)
			}
		})
	}
	routes := []TeamRoute{{Repo: "acme/z", Since: now}, {Repo: "acme/r000", Since: now}}
	page, err := engine.TeamNotifyCandidates(routes, nil, []string{outside, "acme/r000#1"}, []string{"default"}, 1, TeamStagesPolicy{})
	if err != nil || !page.Exhausted || len(page.Candidates) != 1 || page.Candidates[0].PR != inside {
		t.Fatalf("candidates: %+v (%v)", page, err)
	}
	for _, invalid := range [][]string{{"Invalid Name"}, {"default", "default"}} {
		if _, err := engine.TeamNotifyRepos(now, "", nil, invalid, 1, TeamStagesPolicy{}); CodeOf(err) != CodeInvalid {
			t.Fatalf("repos accepted %v: %v", invalid, err)
		}
		if _, err := engine.TeamNotifyCandidates(routes, nil, nil, invalid, 1, TeamStagesPolicy{}); CodeOf(err) != CodeInvalid {
			t.Fatalf("candidates accepted %v: %v", invalid, err)
		}
	}
	if _, err := engine.TeamNotifyRepos(now, "", make([]string, 101), nil, 1, TeamStagesPolicy{}); CodeOf(err) != CodeInvalid {
		t.Fatalf("repos accepted oversized carry: %v", err)
	}
}

func TestTeamNotifyWorkstreamScopeStaged(t *testing.T) {
	state := NewState()
	engine := &Engine{state: state}
	now := time.Now().UTC()
	stages := []string{TeamStageReady, TeamStageClosed}
	policy := TeamStagesPolicy{Stages: stages}
	scope := []string{"default"}
	addClosed := func(repo string, workstream string) string {
		key := prKey(repo, 1)
		state.prRegistry[key] = RegisteredPR{Repo: repo, Number: 1, FirstSeenAt: now, Workstream: workstream}
		applyNotifyEvent(t, state, EvPRStageNoticesRecorded, now, prStageNoticesRecorded{Notices: []TeamStageNotice{{
			TeamNotice: TeamNotice{PR: key, Team: "example"}, TeamStageAck: TeamStageAck{Stage: TeamStageReady, Head: strings.Repeat("a", 40)},
		}}})
		state.endRegisteredPR(prEnded{PR: key, State: TeamStageClosed, Staged: true}, now)
		return key
	}
	inside := addClosed("acme/app", "default")
	outside := addClosed("acme/other", "excluded")
	carry := []string{outside, inside}
	repos, err := engine.TeamNotifyRepos(now, "", carry, scope, 10, policy)
	if err != nil || !slices.Equal(repos.Repos, []string{"acme/app"}) || !slices.Equal(repos.Carry, []string{inside}) {
		t.Fatalf("repos: %+v (%v)", repos, err)
	}
	routes := []TeamRoute{
		{Repo: "acme/app", Since: now, Team: "example", Stages: stages},
		{Repo: "acme/other", Since: now, Team: "example", Stages: stages},
	}
	page, err := engine.TeamNotifyCandidates(routes, &PRCursor{Repo: "acme/other", Number: 1}, carry, scope, 10, policy)
	if err != nil || len(page.Candidates) != 1 || page.Candidates[0].PR != inside || page.Candidates[0].Ended == nil || page.Candidates[0].Ended.State != TeamStageClosed {
		t.Fatalf("candidates: %+v (%v)", page, err)
	}
}

func TestTeamNotifyUnroutableByteBudget(t *testing.T) {
	state := NewState()
	now := time.Now().UTC()
	reason := strings.Repeat("<", 256) // JSON escaping must count toward the record budget.
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for number := 1; number <= 180; number++ {
		repo := fmt.Sprintf("acme/r%s%03d", strings.Repeat("x", 4000), number)
		key := prKey(repo, number)
		state.prRegistry[key] = RegisteredPR{Repo: repo, Number: number, FirstSeenAt: now, Workstream: "default", routed: &PRRouted{PR: key, Head: head, Base: base, Teams: []string{}, Unroutable: &PRUnroutable{Reason: reason}}}
	}
	var carry []string
	for _, pr := range state.prRegistry {
		if len(carry) == 10 {
			break
		}
		carry = append(carry, prKey(pr.Repo, pr.Number))
	}
	engine := &Engine{state: state}
	repos, err := engine.TeamNotifyRepos(now, "", carry, nil, 200, TeamStagesPolicy{RoutePaths: true, Stages: []string{"ready"}})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(repos)
	if len(data) > NotifyRecordBudget || repos.Unroutable == nil || repos.Unroutable.Count != 180 || len(repos.Unroutable.PRs) == 0 || len(repos.Unroutable.PRs) >= 20 || repos.Unroutable.Next == nil || repos.Unroutable.Exhausted {
		t.Fatalf("bounded preview: bytes=%d preview=%+v", len(data), repos.Unroutable)
	}
	// The continuation exposes every row, independently of the preview's envelope budget.
	total := len(repos.Unroutable.PRs)
	after := repos.Unroutable.Next
	for {
		page, err := engine.TeamNotifyUnroutable(now, nil, after, 100)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(page)
		if len(data) > NotifyRecordBudget || page.Count != 180 || len(page.PRs) == 0 {
			t.Fatalf("bounded page: bytes=%d count=%d rows=%d", len(data), page.Count, len(page.PRs))
		}
		for _, row := range page.PRs {
			if row.Reason != reason || row.Head != head || row.Base != base {
				t.Fatal("partial row")
			}
		}
		total += len(page.PRs)
		if page.Exhausted {
			if page.Next != nil {
				t.Fatal("exhausted cursor")
			}
			break
		}
		if page.Next == nil || comparePRCursor(*page.Next, *after) <= 0 {
			t.Fatal("page did not advance")
		}
		after = page.Next
	}
	if total != 180 {
		t.Fatalf("paged %d rows", total)
	}
}
