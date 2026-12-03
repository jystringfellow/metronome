package flow

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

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
		if got, ok := replayed.RegisteredPR(key); !ok || got != want {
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
		page := state.teamNotifyRepos(now, test.after, test.limit)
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
		if _, err := engine.TeamNotifyRepos(test.since, test.after, test.limit); CodeOf(err) != CodeInvalid {
			t.Fatalf("accepted invalid repos request: %+v (%v)", test, err)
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
	state.endRegisteredPR(ended, "closed", now)
	noticed := add("acme/app", 14, now, "Noticed")
	applyNotifyEvent(t, state, EvPRNoticesRecorded, now, prNoticesRecorded{Notices: []TeamNotice{{PR: noticed, Team: "example"}}})
	unmapped := add("acme/unmapped", 1, now, "No route")
	routes := map[string]time.Time{"acme/app": now}
	page := state.teamNotifyCandidates(routes, nil, []string{carried, old, ended, noticed, unmapped, carried, "acme/app#99"}, 10)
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
	assert(state.teamNotifyCandidates(routes, page.Next, []string{carried}, 10), []string{carried, second}, 11, true)
	assert(state.teamNotifyCandidates(routes, page.Next, []string{carried}, 1), []string{carried}, 0, false)
}
