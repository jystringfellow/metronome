package flow

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestRunWindowsReplayLegacyAndNewEvents(t *testing.T) {
	start := time.Date(2026, 12, 2, 9, 0, 0, 123000000, time.UTC)
	for _, reason := range []string{CloseSubmitted, CloseReleased, CloseLeaseExpired, CloseFlagged, CloseSuperseded, CloseSliceDropped} {
		for _, head := range []string{"abc", "next"} {
			events := []Event{
				{Type: EvSliceClaimed, Actor: "actor", At: start, Data: json.RawMessage(`{"run_id":"R1","slice_id":"I1.1","runner_id":"agent","run_as":"PAT[bot]"}`)},
				{Type: EvRunClosed, At: start.Add(time.Second)},
				{Type: EvSliceClaimed, Actor: "pat", At: start.Add(2 * time.Second), Data: json.RawMessage(`{"run_id":"R2","slice_id":"I1.1","runner_id":"agent","run_as":"pat@example.com","github_login":"SAM"}`)},
				{Type: EvPROpened, At: start.Add(3 * time.Second)},
			}
			events[1].Data, _ = json.Marshal(runClosed{RunID: "R1", Reason: reason, Branch: "topic"})
			events[3].Data, _ = json.Marshal(prOpened{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: head})
			replay := func() *State {
				s := NewState()
				s.Items["I1"] = &Item{ID: "I1", Workstream: DefaultWorkstream, Slices: []string{"I1.1"}}
				s.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: "I1", Workstream: DefaultWorkstream, Repo: "acme/app",
					PR: &PR{Repo: "acme/app", Number: 7, HeadSHA: "abc", FirstSeenAt: start.Add(-time.Minute), HeadSeenAt: start.Add(-time.Minute)}}
				for i, event := range events {
					if err := s.apply(event); err != nil {
						t.Fatal(err)
					}
					if i == 1 {
						win := s.Slices["I1.1"].RunWindows[0]
						if win.AwaitingHead != (reason == CloseSubmitted) || (win.End.IsZero()) != (reason == CloseSubmitted) {
							t.Fatal(reason, win)
						}
					}
				}
				return s
			}
			s := replay()
			again := replay()
			windows := s.Slices["I1.1"].RunWindows
			end := events[1].At
			if reason == CloseSubmitted {
				end = events[3].At
			}
			if len(windows) != 2 || windows[0].Login != "pat" || windows[0].End != end || windows[0].AwaitingHead || windows[1].Login != "sam" || !windows[1].End.IsZero() ||
				s.Runs["R1"].ClosedAt != events[1].At || !reflect.DeepEqual(s, again) {
				t.Fatal(reason, windows)
			}
		}
	}
}

func TestLegacyClaimNeverUsesActorOrEmailDomain(t *testing.T) {
	for _, runAs := range []string{"", "pat@example.com"} {
		s := NewState()
		s.Items["I1"] = &Item{ID: "I1", Workstream: DefaultWorkstream}
		s.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: "I1", Workstream: DefaultWorkstream}
		data, _ := json.Marshal(sliceClaimed{RunID: "R1", SliceID: "I1.1", RunnerID: "agent", RunAs: runAs})
		if err := s.apply(Event{Type: EvSliceClaimed, Actor: "pat", Data: data}); err != nil {
			t.Fatal(err)
		}
		if s.Runs["R1"].GitHubLogin != "" || s.Slices["I1.1"].RunWindows[0].Login != "" {
			t.Fatal("inferred identity")
		}
	}
}

func TestAssignedClaimReplayIdentity(t *testing.T) {
	for _, login := range []string{"", "SAM[bot]"} {
		s := NewState()
		s.Items["I1"] = &Item{ID: "I1", Workstream: DefaultWorkstream}
		s.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: "I1", Workstream: DefaultWorkstream}
		data, _ := json.Marshal(sliceClaimed{RunID: "R1", SliceID: "I1.1", RunnerID: "agent", RunAs: "pat", AssignedBy: "pat", GitHubLogin: login})
		event := Event{Type: EvSliceClaimed, Actor: "actor", Data: data}
		if err := s.apply(event); err != nil {
			t.Fatal(err)
		}
		want := ""
		if login != "" {
			want = "sam"
		}
		if s.Runs["R1"].GitHubLogin != want || s.Slices["I1.1"].RunWindows[0].Login != want {
			t.Fatal("assigned claim inferred person identity", s.Runs["R1"], s.Slices["I1.1"].RunWindows)
		}
	}
}
