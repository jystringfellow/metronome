package github_test

import (
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func anyTimeSlice(anyTime bool) flow.Slice {
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	return flow.Slice{ID: "I1.1", Status: flow.SliceInReview, ReworkAt: base,
		PR: &flow.PR{Repo: "acme/app", Number: 7, HeadSHA: "head", HeadSeenAt: base.Add(time.Hour), FirstSeenAt: base.Add(-time.Hour), FeedbackAnyTime: anyTime}}
}

func anyTimeSettings() flow.ReviewSettings {
	settings := flow.DefaultReviewSettings()
	settings.Trust, settings.Logins, settings.Command, settings.QuietSeconds = "logins", []string{"sam"}, "/metronome fix", 60
	return settings
}

func person(login string) github.Author { return github.Author{Login: login, Person: true} }

func trigger(t *testing.T, sl flow.Slice, activity *github.Activity) *github.Action {
	t.Helper()
	snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head"}
	action, _, _, err := github.ReviewTrigger(sl, anyTimeSettings(), activity, snap, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), func(string) (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	return action
}

func TestReviewTriggerFixBeforeFloorCountsOnce(t *testing.T) {
	early := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	activity := &github.Activity{Conversation: []github.Comment{{ID: "C1", Author: person("sam"), Body: "/metronome fix\nPlease rename", CreatedAt: early}}}
	action := trigger(t, anyTimeSlice(true), activity)
	if action == nil || action.Request.Trigger != "command" || action.Request.CommandID != "C1" {
		t.Fatalf("fix command before the head and last rework was not carried: %+v", action)
	}
	carried := anyTimeSlice(true)
	carried.CarriedCommands = []string{"C1"}
	if got := trigger(t, carried, activity); got != nil {
		t.Fatalf("a carried fix command triggered again: %+v", got)
	}
	if got := trigger(t, anyTimeSlice(false), activity); got != nil {
		t.Fatalf("a log written before this change kept no time floor: %+v", got)
	}
}

func TestReviewTriggerEarlyThreadCountsByState(t *testing.T) {
	early := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	thread := github.Thread{ID: "T1", Comments: []github.Comment{{ID: "c1", Author: person("sam"), Body: "Handle the error", CreatedAt: early}}}
	activity := &github.Activity{Viewer: "metronome-bot", Threads: []github.Thread{thread}}
	if action := trigger(t, anyTimeSlice(true), activity); action == nil || action.Request.Trigger != "comments" {
		t.Fatalf("unresolved trusted thread started before the floor did not count: %+v", action)
	}
	resolved := thread
	resolved.Resolved = true
	if got := trigger(t, anyTimeSlice(true), &github.Activity{Viewer: "metronome-bot", Threads: []github.Thread{resolved}}); got != nil {
		t.Fatalf("resolved thread counted: %+v", got)
	}
	answered := thread
	answered.Comments = append(slicesClone(thread.Comments), github.Comment{ID: "c2", Author: person("metronome-bot"), Body: "Done", CreatedAt: early.Add(time.Minute)})
	if got := trigger(t, anyTimeSlice(true), &github.Activity{Viewer: "metronome-bot", Threads: []github.Thread{answered}}); got != nil {
		t.Fatalf("answered thread counted: %+v", got)
	}
	if got := trigger(t, anyTimeSlice(false), activity); got != nil {
		t.Fatalf("legacy slice counted a thread before its floor: %+v", got)
	}
}

func slicesClone(c []github.Comment) []github.Comment { return append([]github.Comment(nil), c...) }

func TestReviewTriggerStillIgnoresUntrustedAndPlainComments(t *testing.T) {
	early := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	activity := &github.Activity{
		Viewer: "metronome-bot",
		Conversation: []github.Comment{
			{ID: "C1", Author: person("outsider"), Body: "/metronome fix", CreatedAt: early},
			{ID: "C2", Author: person("sam"), Body: "looks fine overall", CreatedAt: early},
		},
		Threads: []github.Thread{{ID: "T1", Comments: []github.Comment{{ID: "c1", Author: person("outsider"), Body: "nit", CreatedAt: early}}}},
	}
	if got := trigger(t, anyTimeSlice(true), activity); got != nil {
		t.Fatalf("untrusted or plain feedback triggered rework: %+v", got)
	}
}
