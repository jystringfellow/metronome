package flow

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestTeamNotifyInReviewReplayLifecycle(t *testing.T) {
	const id, key, head = "I1.1", "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	first := time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)
	for _, transition := range []struct {
		name, kind string
		payload    any
		want       bool
	}{
		{"approval", EvPRApproved, prApproved{SliceID: id, HeadSHA: head}, true},
		{"review rework", EvReviewReworkRequested, ReviewReworkRequest{SliceID: id, HeadSHA: head, Trigger: "command"}, true},
		{"changes requested", EvPRChangesRequested, prChangesRequested{SliceID: id, By: "reviewer"}, true},
		{"merge rework", EvPRReworkRequested, mergeRequest{SliceID: id, HeadSHA: head, Reason: ResumeConflictsWithBase}, true},
		{"red checks", EvChecksCompleted, checksCompleted{SliceID: id, HeadSHA: head}, true},
		{"unfenced clears", EvPRReadyForReview, sliceRef{SliceID: id}, false},
		{"replacement PR", EvPROpened, prOpened{SliceID: id, Repo: "acme/app", Number: 2, HeadSHA: head}, false},
		{"replacement head", EvPROpened, prOpened{SliceID: id, Repo: "acme/app", Number: 1, HeadSHA: strings.Repeat("b", 40)}, false},
		{"merged", EvPRMerged, prMerged{SliceID: id}, false},
	} {
		t.Run(transition.name, func(t *testing.T) {
			state := NewState()
			var events []Event
			apply := func(kind string, p any) {
				t.Helper()
				events = append(events, applyNotifyEvent(t, state, kind, first.Add(time.Duration(len(events))*time.Minute), p))
			}
			apply(EvPRAdopted, prAdopted{ItemID: "I1", Workstream: "default", SliceID: id, Repo: "acme/app", Number: 1, HeadSHA: head})
			if got := state.teamStageEvidence(state.prRegistry[key]); got.InReviewSHA != "" || !got.InReviewAt.IsZero() {
				t.Fatalf("fresh adoption inherited admission: %+v", got)
			}
			apply(EvPRReadyForReview, prReadyForReview{SliceID: id, AfterHold: true})
			admission := events[1].At
			apply(transition.kind, transition.payload)
			if transition.kind == EvChecksCompleted {
				if got := state.teamStageEvidence(state.prRegistry[key]); got.InReviewSHA != head || !got.InReviewAt.Equal(admission) {
					t.Fatalf("red checks lost admission: %+v", got)
				}
				apply(EvReworkFixed, reworkFixed{SliceID: id, HeadSHA: head})
			}
			replay := NewState()
			for _, e := range events {
				if err := replay.Apply(e); err != nil {
					t.Fatal(err)
				}
			}
			for _, s := range []*State{state, replay} {
				got := s.teamStageEvidence(s.prRegistry[key])
				if (got.InReviewSHA == head) != transition.want || (transition.want && !got.InReviewAt.Equal(admission)) {
					t.Fatalf("evidence=%+v", got)
				}
				if transition.kind == EvPROpened && (s.Slices[id].PR.inReviewSHA != "" || !s.Slices[id].PR.inReviewAt.IsZero()) {
					t.Fatal("replacement retained private admission")
				}
				data, err := json.Marshal(s.Slices[id].PR)
				if err != nil || strings.Contains(string(data), "in_review") {
					t.Fatalf("public PR JSON: %s (%v)", data, err)
				}
			}
			if !reflect.DeepEqual(state.teamStageEvidence(state.prRegistry[key]), replay.teamStageEvidence(replay.prRegistry[key])) {
				t.Fatal("replay changed evidence")
			}
		})
	}
	for _, kind := range []string{EvReworkFixed, EvReworkMerged, EvPRReadyForReview} {
		t.Run("unheld "+kind, func(t *testing.T) {
			state := NewState()
			opened := applyNotifyEvent(t, state, EvPRAdopted, first, prAdopted{ItemID: "I1", Workstream: "default", SliceID: id, Repo: "acme/app", Number: 1, HeadSHA: head})
			// This is the pre-upgrade payload too: absent after_hold is false.
			unheld := applyNotifyEvent(t, state, kind, first.Add(time.Minute), reworkFixed{SliceID: id, HeadSHA: head})
			replay := NewState()
			for _, e := range []Event{opened, unheld} {
				if err := replay.Apply(e); err != nil {
					t.Fatal(err)
				}
			}
			for _, s := range []*State{state, replay} {
				if got := s.teamStageEvidence(s.prRegistry[key]); got.InReviewSHA != "" || !got.InReviewAt.IsZero() {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestTeamNotifyInReviewCandidacyAndFloors(t *testing.T) {
	const id, key, head = "I1.1", "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	first := time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)
	admitted := first.Add(time.Hour)
	for _, paths := range []bool{false, true} {
		for _, floor := range []string{"", "in_review", "review_ready", "approved"} {
			for _, perHead := range []bool{false, true} {
				t.Run(strings.Join([]string{map[bool]string{false: "repo", true: "paths"}[paths], floor, map[bool]string{false: "once", true: "per head"}[perHead]}, "/"), func(t *testing.T) {
					s := NewState()
					applyNotifyEvent(t, s, EvPRAdopted, first, prAdopted{ItemID: "I1", Workstream: "default", SliceID: id, Repo: "acme/app", Number: 1, HeadSHA: head})
					applyNotifyEvent(t, s, EvPRReadyForReview, admitted, prReadyForReview{SliceID: id, AfterHold: true})
					if floor != "" {
						keyHead := ""
						if TeamStagePerHead(floor) {
							keyHead = strings.Repeat("b", 40)
						}
						applyNotifyEvent(t, s, EvPRStageNoticesRecorded, first, prStageNoticesRecorded{Notices: []TeamStageNotice{{TeamNotice: TeamNotice{PR: key, Team: "example"}, TeamStageAck: TeamStageAck{Stage: floor, Head: strings.Repeat("b", 40), KeyHead: keyHead}}}})
					}
					stages := []string{"ready", "in_review"}
					policy := TeamStagesPolicy{RoutePaths: paths, Stages: stages, PerHead: perHead}
					route := TeamRoute{Team: "example", Since: first, Stages: stages}
					want := floor == "" || floor == "in_review" && perHead
					if got := s.owesTeamAck(s.prRegistry[key], route, policy); !paths && got != want {
						t.Fatalf("owes=%v, want %v", got, want)
					}
					applyNotifyEvent(t, s, EvPRRouted, admitted, PRRouted{PR: key, Head: head, Base: head, Teams: []string{"example"}})
					applyNotifyEvent(t, s, EvPREnded, admitted, prEnded{PR: key, State: "closed", Staged: true, Head: head, Base: head})
					if got := s.owesTeamAck(s.prRegistry[key], route, policy); got != want {
						t.Fatalf("closed watch=%v, want %v", got, want)
					}
				})
			}
		}
	}
	// InReviewAt overrides the older PR registration time, inclusively.
	for _, offset := range []time.Duration{-time.Nanosecond, 0, time.Nanosecond} {
		s := NewState()
		applyNotifyEvent(t, s, EvPRAdopted, first, prAdopted{ItemID: "I1", Workstream: "default", SliceID: id, Repo: "acme/app", Number: 1, HeadSHA: head})
		applyNotifyEvent(t, s, EvPRReadyForReview, admitted, prReadyForReview{SliceID: id, AfterHold: true})
		stages := []string{"in_review"}
		policy := TeamStagesPolicy{Stages: stages, StagesSince: admitted.Add(offset)}
		if got := s.owesTeamAck(s.prRegistry[key], TeamRoute{Team: "example", Since: first, Stages: stages}, policy); got != (offset <= 0) {
			t.Fatalf("cutoff %v: owes=%v", offset, got)
		}
		if s.prRegistry[key].teamStageFloor("example") != 0 {
			t.Fatal("cutoff raised floor")
		}
	}
}

func TestTeamNotifyInReviewStageValidation(t *testing.T) {
	for _, test := range []struct {
		stages []string
		want   bool
	}{
		{[]string{"ready", "checks_green", "in_review", "review_ready", "approved", "merge_ready", "merged", "closed"}, true},
		{[]string{"in_review"}, true},
		{[]string{"in_review", "in_review"}, false},
		{[]string{"in_review", "checks_green"}, false},
		{[]string{"review_ready", "in_review"}, false},
	} {
		if got := ValidTeamStages(test.stages); got != test.want {
			t.Fatalf("%v: %v", test.stages, got)
		}
	}
	if !TeamStagePerHead("in_review") {
		t.Fatal("missing per-head stage")
	}
}
