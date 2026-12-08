package github

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func commandGapFixture() (time.Time, flow.Slice, *Snapshot) {
	submitted := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	recorded := submitted.Add(36 * time.Second)
	return submitted, flow.Slice{ID: "I1.1", PR: &flow.PR{HeadSHA: "abc", FirstSeenAt: recorded, HeadSeenAt: recorded, CommandsFrom: submitted}},
		&Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc"}
}

func gapFixtureComment(id, body string, at time.Time) Comment {
	return Comment{ID: id, Body: body, Author: Author{Login: "pat", Person: true}, CreatedAt: at, URL: "https://example.com/" + id}
}

func TestCommandsToRecord(t *testing.T) {
	_, sl, snap := commandGapFixture()
	sl.PR.Repo, sl.PR.Number = snap.Repo, snap.Number
	floor := sl.PR.FirstSeenAt.Add(time.Minute)
	sl.CommandTracking = &flow.CommandTracking{Repo: snap.Repo, Number: snap.Number, Since: floor, Seen: []string{"seen"}}
	sl.ReviewHandled = []string{"handled"}
	post := func(id string, offset time.Duration) Comment {
		return gapFixtureComment(id, "\n /METRONOME FIX\nAddress "+id, floor.Add(offset))
	}
	bot := post("untrusted", time.Second)
	bot.Author = Author{Login: "example[bot]", Bot: true}
	activity := &Activity{Visibility: "PUBLIC", Truncated: true,
		Threads: []Thread{
			{ID: "T1", Path: "app.go", Line: 7, Comments: []Comment{post("B", 2*time.Second), post("A", time.Second)}},
			{ID: "resolved", Resolved: true, Comments: []Comment{post("resolved-command", time.Second)}},
		},
		Conversation: []Comment{post("floor", 0), post("seen", time.Second), post("handled", time.Second), bot,
			gapFixtureComment("quoted", "Feedback\n/metronome fix", floor.Add(time.Second))},
	}
	settings := flow.DefaultReviewSettings()
	commands, err := commandsToRecord(sl, settings, activity, false, func(string) (bool, error) { return true, nil })
	if err != nil || len(commands) != 2 || commands[0].CommandID != "A" || commands[1].CommandID != "B" {
		t.Fatal(commands, err)
	}
	for _, cmd := range commands {
		if cmd.EntryID != "T1" || cmd.Text != "Address "+cmd.CommandID || cmd.Path != "app.go" || cmd.Line != 7 || cmd.Kind != "thread" {
			t.Fatal(cmd)
		}
	}
	sl.CommandTracking.Since = sl.PR.FirstSeenAt.Add(-time.Second)
	activity.Conversation = []Comment{gapFixtureComment("first-seen", "/metronome fix", sl.PR.FirstSeenAt)}
	commands, err = commandsToRecord(sl, settings, activity, false, func(string) (bool, error) { return true, nil })
	if err != nil || len(commands) != 2 {
		t.Fatal(commands, err)
	}
	activity.Conversation = append(activity.Conversation, post("permission-error", time.Second))
	activity.Conversation[1].Author.Login = "sam"
	denied := errors.New("permission unavailable")
	commands, err = commandsToRecord(sl, settings, activity, false, func(login string) (bool, error) {
		if login == "sam" {
			return false, denied
		}
		return true, nil
	})
	if !errors.Is(err, denied) || len(commands) != 0 {
		t.Fatal(commands, err)
	}
}

func TestRecordedCommandTriggerOwnership(t *testing.T) {
	_, sl, snap := commandGapFixture()
	sl.PR.Repo, sl.PR.Number = snap.Repo, snap.Number
	sl.Version = 4
	now := sl.PR.HeadSeenAt.Add(time.Minute)
	owned := gapFixtureComment("owned", "/metronome fix\nOnly for R1", now)
	sl.ReviewCommands = []flow.RecordedCommand{
		{Repo: snap.Repo, Number: snap.Number, CarriedBy: "R1", HistoryCommand: flow.HistoryCommand{CommandID: owned.ID, EntryID: owned.ID, Kind: "conversation", CreatedAt: now}},
		{Repo: snap.Repo, Number: snap.Number, HistoryCommand: flow.HistoryCommand{CommandID: "B", EntryID: "B", Kind: "conversation", Author: "pat", CreatedAt: now.Add(-3 * time.Minute), Text: "Earlier command"}},
		{Repo: snap.Repo, Number: snap.Number, Bare: true, HistoryCommand: flow.HistoryCommand{CommandID: "C", EntryID: "C", Kind: "review", Author: "sam", CreatedAt: now.Add(-2 * time.Minute)}},
	}
	activity := &Activity{Visibility: "PRIVATE", Conversation: []Comment{owned}}
	settings := flow.DefaultReviewSettings()
	trigger := func(wantEntry, wantID, wantAuthor string) {
		t.Helper()
		action, _, _, err := ReviewTrigger(sl, settings, activity, snap, now, nil)
		if err != nil || action == nil || action.Request.Trigger != "command" || action.Request.By != wantAuthor ||
			action.RequestID != "github:I1.1:pr:command:"+wantID+":v4" || len(action.Request.Comments) != 1 || action.Request.Comments[0].ID != wantEntry {
			t.Fatal(action, err)
		}
	}
	trigger("C", "C", "sam")
	activity.Conversation = append(activity.Conversation, gapFixtureComment("plain", "More context", now))
	trigger("plain", "C", "sam")
	sl.ReviewCommands = sl.ReviewCommands[:1]
	activity.Conversation = activity.Conversation[:1]
	action, _, _, err := ReviewTrigger(sl, settings, activity, snap, now, nil)
	if err != nil || action != nil {
		t.Fatal(action, err)
	}
}

func TestReviewCommandBetweenSubmitAndRecording(t *testing.T) {
	submitted, sl, snap := commandGapFixture()
	command := gapFixtureComment("C1", "/metronome fix\nPlease rename", submitted.Add(10*time.Second))
	activity := &Activity{Visibility: "PRIVATE", Conversation: []Comment{command}}
	settings := flow.DefaultReviewSettings()
	action, notes, skipped, err := ReviewTrigger(sl, settings, activity, snap, sl.PR.HeadSeenAt, nil)
	wantComments := []flow.ReviewComment{{Kind: "conversation", ID: "C1", Author: "pat", URL: command.URL, CreatedAt: command.CreatedAt, Text: "Please rename"}}
	if err != nil || len(notes)+len(skipped) != 0 || action == nil || action.Event != "review-rework" || action.Request.Trigger != "command" ||
		action.Request.By != "pat" || !reflect.DeepEqual(action.Request.Comments, wantComments) {
		t.Fatal(action, notes, skipped, err)
	}
	sl.PR.CommandsFrom = time.Time{}
	action, notes, skipped, err = ReviewTrigger(sl, settings, activity, snap, sl.PR.HeadSeenAt, nil)
	wantSkipped := []SkippedCommand{{SliceID: "I1.1", Kind: "conversation", ID: "C1", URL: command.URL, Author: "pat", CreatedAt: command.CreatedAt, Cutoff: "head recording", CutoffAt: sl.PR.HeadSeenAt}}
	if err != nil || action != nil || len(notes) != 0 || !reflect.DeepEqual(skipped, wantSkipped) {
		t.Fatal(action, notes, skipped, err)
	}
}

func TestPlainCommentInCommandGapHasNoEffect(t *testing.T) {
	submitted, sl, snap := commandGapFixture()
	plain := gapFixtureComment("C1", "Plain feedback", sl.PR.FirstSeenAt.Add(time.Minute))
	gap := gapFixtureComment("C2", "Gap feedback", submitted.Add(time.Second))
	command := gapFixtureComment("C3", "/metronome fix\nPlease rename", plain.CreatedAt.Add(time.Second))
	settings := flow.DefaultReviewSettings()
	deadline := plain.CreatedAt.Add(time.Duration(settings.QuietSeconds) * time.Second)
	for _, test := range []struct {
		name, trigger string
		now           time.Time
		comments      []Comment
		wantNotes     []string
	}{
		{name: "quiet note", now: deadline.Add(-time.Second), comments: []Comment{plain}, wantNotes: []string{"1 new comments; rework at 09:11 unless more arrive"}},
		{name: "quiet action", now: deadline, trigger: "comments", comments: []Comment{plain}},
		{name: "command action", now: command.CreatedAt, trigger: "command", comments: []Comment{plain, command}},
	} {
		t.Run(test.name, func(t *testing.T) {
			activity := &Activity{Visibility: "PRIVATE", Conversation: test.comments}
			baseline, notes, skipped, err := ReviewTrigger(sl, settings, activity, snap, test.now, nil)
			if err != nil || len(skipped) != 0 || !reflect.DeepEqual(notes, test.wantNotes) ||
				(test.trigger == "" && baseline != nil) || (test.trigger != "" && (baseline == nil || baseline.Request.Trigger != test.trigger)) {
				t.Fatal(baseline, notes, skipped, err)
			}
			activity.Conversation = append([]Comment{gap}, test.comments...)
			action, notes, skipped, err := ReviewTrigger(sl, settings, activity, snap, test.now, nil)
			if err != nil || len(skipped) != 0 || !reflect.DeepEqual(notes, test.wantNotes) || !reflect.DeepEqual(action, baseline) {
				t.Fatal(action, notes, skipped, err)
			}
		})
	}
}

func TestReviewCommandFloorBoundaries(t *testing.T) {
	submitted, sl, snap := commandGapFixture()
	previousRework := submitted.Add(-time.Minute)
	for _, test := range []struct {
		name                         string
		at                           time.Time
		handled, resubmit, act, skip bool
	}{
		{name: "at floor", at: submitted, skip: true},
		{name: "just after floor", at: submitted.Add(time.Nanosecond), act: true},
		{name: "at rework", at: previousRework},
		{name: "before rework", at: previousRework.Add(-time.Nanosecond)},
		{name: "handled before floor", at: submitted, handled: true},
		{name: "handled after floor", at: submitted.Add(time.Nanosecond), handled: true},
		{name: "same-head resubmit", at: submitted, resubmit: true, act: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			slice := sl
			pr := *sl.PR
			slice.PR, slice.ReworkAt = &pr, previousRework
			if test.resubmit {
				pr.HeadSeenAt = previousRework.Add(-time.Minute)
				pr.FirstSeenAt = pr.HeadSeenAt
				slice.SubmittedAt = submitted
			}
			command := gapFixtureComment("C1", "/metronome fix", test.at)
			if test.handled {
				slice.ReviewHandled = []string{command.ID}
			}
			activity := &Activity{Visibility: "PRIVATE", Conversation: []Comment{command}}
			action, notes, skipped, err := ReviewTrigger(slice, flow.DefaultReviewSettings(), activity, snap, sl.PR.HeadSeenAt, nil)
			if err != nil || len(notes) != 0 || (action != nil) != test.act {
				t.Fatal(action, notes, skipped, err)
			}
			var wantSkipped []SkippedCommand
			if test.skip {
				wantSkipped = []SkippedCommand{{SliceID: "I1.1", Kind: "conversation", ID: "C1", URL: command.URL, Author: "pat", CreatedAt: test.at, Cutoff: "submit", CutoffAt: submitted}}
			}
			if !reflect.DeepEqual(skipped, wantSkipped) {
				t.Fatalf("skipped = %+v, want %+v", skipped, wantSkipped)
			}
			if test.act {
				want := []flow.ReviewComment{{Kind: "conversation", ID: "C1", Author: "pat", URL: command.URL, CreatedAt: test.at}}
				if action.Request.Trigger != "command" || !reflect.DeepEqual(action.Request.Comments, want) {
					t.Fatal(action)
				}
			}
		})
	}
}

func TestReviewBriefRanking(t *testing.T) {
	_, sl, snap := commandGapFixture()
	feedback := func(id string, seconds int) Comment {
		return gapFixtureComment(id, "Please add tests", sl.PR.HeadSeenAt.Add(time.Duration(seconds)*time.Second))
	}
	botFeedback := func(id, login string, seconds int) Comment {
		comment := feedback(id, seconds)
		comment.Author = Author{Login: login, Bot: true}
		return comment
	}
	activity := &Activity{
		Threads: []Thread{
			{ID: "T-old", Outdated: true, Comments: []Comment{feedback("C1", 50)}},
			{ID: "T-reply", Outdated: true, Comments: []Comment{feedback("C2", 5), botFeedback("C3", "trusted-reviewer[bot]", 60)}},
			{ID: "T-tie", Outdated: true, Comments: []Comment{feedback("C4", 10), botFeedback("C5", "reviewer[bot]", 10), botFeedback("C6", "reviewer[bot]", 90)}},
			{ID: "T-ai", Outdated: true, Comments: []Comment{feedback("C7", 15), botFeedback("C8", "Reviewer[bot]", 1)}},
			{ID: "T-current", Comments: []Comment{feedback("C9", 2), feedback("C10", 30)}},
		},
		Conversation: []Comment{feedback("Z-conversation", 20)},
		ReviewBodies: []ReviewBody{
			{Comment: feedback("R-old", 70), CommitSHA: "old"},
			{Comment: feedback("R-head", 20), CommitSHA: snap.HeadSHA},
		},
	}
	settings := flow.ReviewSettings{Trust: "all", QuietSeconds: 1, TrustedBots: []string{"trusted-reviewer"}, RequiredAIReviewers: []string{"reviewer", "trusted-reviewer"}}
	action, notes, _, err := ReviewTrigger(sl, settings, activity, snap, sl.PR.HeadSeenAt.Add(2*time.Minute), nil)
	if err != nil || action == nil || action.Request.Trigger != "comments" || len(notes) != 0 {
		t.Fatal(action, notes, err)
	}
	comments := action.Request.Comments
	want := []string{"T-current", "R-head", "Z-conversation", "T-ai", "T-tie", "R-old", "T-reply", "T-old"}
	if got := reviewBriefIDs(comments); !slices.Equal(got, want) {
		t.Fatalf("got IDs %v; want %v", got, want)
	}
	if entry := comments[3]; entry.Author != "pat" || entry.URL != "https://example.com/C7" || !entry.CreatedAt.Equal(feedback("C7", 15).CreatedAt) || entry.Text != "pat: Please add tests" {
		t.Fatalf("required reviewer classification changed the counted entry: %+v", entry)
	}
}

func TestReviewBriefKeepsLateCollectedCurrentHeadEntries(t *testing.T) {
	_, sl, snap := commandGapFixture()
	activity := &Activity{}
	for index := range 130 {
		id := fmt.Sprintf("T%d", index)
		comment := gapFixtureComment("C"+id, "Outdated feedback", sl.PR.HeadSeenAt.Add(time.Duration(index+1)*time.Second))
		activity.Threads = append(activity.Threads, Thread{ID: id, Outdated: true, Comments: []Comment{comment}})
	}
	var want []string
	for index := range 20 {
		id := fmt.Sprintf("C%d", index)
		activity.Conversation = append(activity.Conversation, gapFixtureComment(id, "Current feedback", sl.PR.HeadSeenAt.Add(time.Duration(index+131)*time.Second)))
		want = append(want, id)
	}
	slices.Reverse(want)
	for index := 129; index >= 50; index-- {
		want = append(want, fmt.Sprintf("T%d", index))
	}
	settings := flow.ReviewSettings{Trust: "all", QuietSeconds: 1}
	action, notes, _, err := ReviewTrigger(sl, settings, activity, snap, sl.PR.HeadSeenAt.Add(3*time.Minute), nil)
	if err != nil || action == nil || action.Request.Trigger != "comments" || !slices.Equal(notes, []string{"50 additional review comments omitted"}) {
		t.Fatal(action, notes, err)
	}
	if got := reviewBriefIDs(action.Request.Comments); !slices.Equal(got, want) {
		t.Fatalf("got IDs %v; want %v", got, want)
	}
}

func TestRequestChangesBodyKeepsLastSlot(t *testing.T) {
	for _, test := range []struct {
		name         string
		candidates   int
		verdictDelay time.Duration
		notes        []string
	}{
		{name: "inside page one", candidates: 3, verdictDelay: 3 * time.Minute},
		{name: "in the tail", candidates: 150, verdictDelay: time.Second, notes: []string{"51 additional review comments omitted"}},
		{name: "absent from candidates", candidates: 120, verdictDelay: -time.Second, notes: []string{"21 additional review comments omitted"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, sl, snap := commandGapFixture()
			verdict := gapFixtureComment("R1", "Please add tests", sl.PR.FirstSeenAt.Add(test.verdictDelay))
			snap.Reviews = []Review{{ID: verdict.ID, Author: verdict.Author.Login, State: ReviewChangesRequested, CommitSHA: snap.HeadSHA, SubmittedAt: verdict.CreatedAt}}
			activity := &Activity{Visibility: "PRIVATE", ReviewBodies: []ReviewBody{{Comment: verdict, State: ReviewChangesRequested, CommitSHA: snap.HeadSHA}}}
			for index := range test.candidates {
				id := fmt.Sprintf("C%d", index)
				at := sl.PR.FirstSeenAt.Add(time.Duration(index+2) * time.Second)
				activity.Conversation = append(activity.Conversation, gapFixtureComment(id, "Plain feedback", at))
			}
			var want []string
			for offset := range min(test.candidates, 99) {
				want = append(want, fmt.Sprintf("C%d", test.candidates-1-offset))
			}
			want = append(want, verdict.ID)
			action, notes, _, err := ReviewTrigger(sl, flow.DefaultReviewSettings(), activity, snap, sl.PR.HeadSeenAt.Add(4*time.Minute), nil)
			if err != nil || action == nil || action.Event != "changes-requested" || !slices.Equal(notes, test.notes) {
				t.Fatal(action, notes, err)
			}
			if got := reviewBriefIDs(action.Request.Comments); !slices.Equal(got, want) {
				t.Fatalf("got IDs %v; want %v", got, want)
			}
		})
	}
}

func reviewBriefIDs(comments []flow.ReviewComment) []string {
	ids := make([]string, 0, len(comments))
	for _, comment := range comments {
		ids = append(ids, comment.ID)
	}
	return ids
}

func TestRequestChangesUnaffectedByCommandFloor(t *testing.T) {
	submitted, sl, snap := commandGapFixture()
	gapTime := submitted.Add(time.Second)
	snap.Reviews = []Review{{ID: "R1", Author: "pat", State: ReviewChangesRequested, CommitSHA: "abc", SubmittedAt: gapTime}}
	const reviewCommand = "/metronome fix\nPlease add tests"
	var eligible []Comment
	var eligibleEntries []flow.ReviewComment
	for index := range 101 {
		comment := gapFixtureComment(fmt.Sprintf("C%d", index), "Please rename", sl.PR.FirstSeenAt.Add(time.Minute))
		eligible = append(eligible, comment)
		eligibleEntries = append(eligibleEntries, flow.ReviewComment{Kind: "conversation", ID: comment.ID, Author: "pat", URL: comment.URL, CreatedAt: comment.CreatedAt, Text: "Please rename"})
	}
	slices.SortFunc(eligibleEntries, func(left, right flow.ReviewComment) int { return strings.Compare(left.ID, right.ID) })
	for _, test := range []struct {
		name, body   string
		conversation []Comment
		entries      []flow.ReviewComment
		notes        []string
	}{
		{name: "plain review", body: "Please add tests"},
		{name: "review command", body: reviewCommand},
		{name: "separate gap command", body: reviewCommand, conversation: []Comment{gapFixtureComment("C1", reviewCommand, gapTime)}},
		{name: "verdict keeps last slot", body: reviewCommand, conversation: eligible, entries: eligibleEntries[:99], notes: []string{"2 additional review comments omitted"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			verdict := gapFixtureComment("R1", test.body, gapTime)
			activity := &Activity{Visibility: "PRIVATE", Conversation: test.conversation, ReviewBodies: []ReviewBody{{Comment: verdict, State: ReviewChangesRequested, CommitSHA: "abc"}}}
			wantComments := append(slices.Clone(test.entries), flow.ReviewComment{Kind: "review", ID: "R1", Author: "pat", URL: "https://example.com/R1", CreatedAt: gapTime, Text: test.body})
			want := &Action{Event: "changes-requested", RequestID: "github:I1.1:acme/app#7:review:R1", Request: api.GitHubRequest{SliceID: "I1.1", HeadSHA: "abc", By: "pat", Comments: wantComments}}
			if len(test.entries) == 99 {
				want.Request.Overflow = eligibleEntries[99:]
			}
			for _, floor := range []time.Time{{}, submitted} {
				sl.PR.CommandsFrom = floor
				action, notes, _, err := ReviewTrigger(sl, flow.DefaultReviewSettings(), activity, snap, sl.PR.HeadSeenAt, nil)
				if err != nil || !reflect.DeepEqual(action, want) || !reflect.DeepEqual(notes, test.notes) {
					t.Fatalf("floor %s: got %#v, notes %v, err %v; want %#v, notes %v", floor, action, notes, err, want, test.notes)
				}
			}
		})
	}
}

func TestReviewCommandBriefCapsMergedEntriesInRankedOrder(t *testing.T) {
	submitted, sl, snap := commandGapFixture()
	command := gapFixtureComment("G1", "/metronome fix\nPlease add tests", submitted.Add(time.Second))
	activity := &Activity{Visibility: "PRIVATE"}
	var want []string
	for index := range 101 {
		id := fmt.Sprintf("C%d", index)
		want = append(want, id)
		activity.Conversation = append(activity.Conversation, gapFixtureComment(id, "Plain feedback", sl.PR.FirstSeenAt.Add(time.Second)))
		if index == 0 {
			activity.Conversation = append(activity.Conversation, command)
		}
	}
	action, notes, skipped, err := ReviewTrigger(sl, flow.DefaultReviewSettings(), activity, snap, sl.PR.HeadSeenAt.Add(time.Second), nil)
	if err != nil || action == nil || action.Request.Trigger != "command" || len(skipped) != 0 ||
		!reflect.DeepEqual(notes, []string{"2 additional review comments omitted"}) {
		t.Fatal(action, notes, skipped, err)
	}
	slices.Sort(want)
	if got := reviewBriefIDs(action.Request.Comments); !slices.Equal(got, want[:100]) {
		t.Fatalf("got IDs %v; want %v", got, want[:100])
	}
}

func TestReviewVerdictOnlyReportedSkippedWhenNotActedOn(t *testing.T) {
	submitted, sl, snap := commandGapFixture()
	verdict := gapFixtureComment("R1", "/metronome fix\nPlease add tests", submitted)
	snap.Reviews = []Review{{ID: "R1", Author: "pat", State: ReviewChangesRequested, CommitSHA: "abc", SubmittedAt: submitted}}
	activity := &Activity{Visibility: "PRIVATE", ReviewBodies: []ReviewBody{{Comment: verdict, State: ReviewChangesRequested, CommitSHA: "abc"}}}
	settings := flow.DefaultReviewSettings()
	action, notes, skipped, err := ReviewTrigger(sl, settings, activity, snap, sl.PR.HeadSeenAt, nil)
	if err != nil || action == nil || action.Event != "changes-requested" || len(notes)+len(skipped) != 0 {
		t.Fatal(action, notes, skipped, err)
	}
	settings.ChangesRequested = false
	action, notes, skipped, err = ReviewTrigger(sl, settings, activity, snap, sl.PR.HeadSeenAt, nil)
	want := []SkippedCommand{{SliceID: "I1.1", Kind: "review", ID: "R1", URL: verdict.URL, Author: "pat", CreatedAt: submitted, Cutoff: "submit", CutoffAt: submitted}}
	if err != nil || action != nil || !reflect.DeepEqual(notes, []string{"Request changes rework disabled; waiting for a person"}) || !reflect.DeepEqual(skipped, want) {
		t.Fatal(action, notes, skipped, err)
	}
}

func TestReviewTrust(t *testing.T) {
	for _, test := range []struct {
		name, visibility, trust, login string
		person, bot, write, want       bool
		approvers, logins, bots        []string
	}{
		{name: "private auto", visibility: "PRIVATE", trust: "auto", login: "pat", person: true, want: true},
		{name: "internal auto", visibility: "INTERNAL", trust: "auto", login: "pat", person: true, want: true},
		{name: "public auto reader", visibility: "PUBLIC", trust: "auto", login: "pat", person: true},
		{name: "public auto writer", visibility: "PUBLIC", trust: "auto", login: "pat", person: true, write: true, want: true},
		{name: "unknown visibility", trust: "auto", login: "pat", person: true},
		{name: "all", visibility: "PUBLIC", trust: "all", login: "pat", person: true, want: true},
		{name: "write on private", visibility: "PRIVATE", trust: "write", login: "pat", person: true},
		{name: "writer on private", visibility: "PRIVATE", trust: "write", login: "pat", person: true, write: true, want: true},
		{name: "approvers", trust: "approvers", login: "PAT", person: true, approvers: []string{"pat"}, want: true},
		{name: "not approver", trust: "approvers", login: "sam", person: true, approvers: []string{"pat"}, write: true},
		{name: "unnamed approvers", trust: "approvers", login: "pat", person: true, write: true, want: true},
		{name: "named login", trust: "logins", login: "PAT", person: true, logins: []string{"pat"}, want: true},
		{name: "unlisted login", trust: "logins", login: "sam", person: true, logins: []string{"pat"}},
		{name: "bot", visibility: "PRIVATE", trust: "auto", login: "example[bot]", bot: true},
		{name: "public bot", visibility: "PUBLIC", trust: "all", login: "example[bot]", bot: true, write: true},
		{name: "trusted bot case", visibility: "PUBLIC", trust: "write", login: "EXAMPLE[bot]", bot: true, bots: []string{"example"}, want: true},
		{name: "trusted bot", visibility: "PUBLIC", trust: "write", login: "example[bot]", bot: true, bots: []string{"example"}, want: true},
		{name: "ghost", visibility: "PRIVATE", trust: "all", login: "ghost"},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings := flow.DefaultReviewSettings()
			settings.Trust, settings.Logins, settings.TrustedBots = test.trust, test.logins, test.bots
			got, err := Counted(Comment{Author: Author{Login: test.login, Person: test.person, Bot: test.bot}}, settings, flow.Slice{Approvers: test.approvers}, &Activity{Visibility: test.visibility}, func(string) (bool, error) { return test.write, nil })
			if err != nil || got != test.want {
				t.Fatalf("counted=%v err=%v want %v", got, err, test.want)
			}
		})
	}
}

func TestReviewTriggers(t *testing.T) {
	start := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	now := start.Add(20 * time.Minute)
	sl := flow.Slice{ID: "I1.1", Status: flow.SliceInReview, PR: &flow.PR{HeadSHA: "abc", FirstSeenAt: start, HeadSeenAt: start}}
	snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc"}
	settings := flow.DefaultReviewSettings()
	comment := Comment{ID: "C1", Author: Author{Login: "pat", Person: true}, Body: "Please add a test", CreatedAt: start.Add(time.Minute)}
	activity := &Activity{Visibility: "PRIVATE", Viewer: "example[bot]", Threads: []Thread{{ID: "T1", Path: "app.go", Line: 5, Comments: []Comment{comment}}}}
	trigger := func(at time.Time, want string) {
		t.Helper()
		action, _, _, err := ReviewTrigger(sl, settings, activity, snap, at, func(string) (bool, error) { return false, nil })
		if err != nil {
			t.Fatal(err)
		}
		if want == "" {
			if action != nil {
				t.Fatalf("unexpected trigger %#v", action)
			}
			return
		}
		if action == nil || action.Request.Trigger != want {
			t.Fatalf("trigger %#v want %s", action, want)
		}
	}
	trigger(start.Add(10*time.Minute), "")
	trigger(start.Add(11*time.Minute), "comments")
	sl.ReworkAt = now
	trigger(now.Add(time.Hour), "")
	sl.ReworkAt = time.Time{}
	settings.QuietSeconds = 0
	trigger(now, "")
	activity.Threads[0].Comments[0].Body = " > /metronome fix"
	trigger(now, "")
	activity.Threads[0].Comments[0].Body = "\n /METRONOME FIX\nPlease add a test"
	trigger(now, "command")
	settings.Command = ""
	trigger(now, "")
	settings.Command = "/metronome fix"
	activity.Truncated = true
	trigger(now, "")
	activity.Truncated = false
	settings.QuietSeconds = 600
	activity.Threads = nil
	activity.Conversation = []Comment{comment}
	trigger(now, "comments")
	sl.ReviewHandled = []string{comment.ID}
	trigger(now, "")
	sl.ReviewHandled = nil
	sl.PR.HeadSeenAt = now
	trigger(now.Add(time.Hour), "")
	activity.Conversation = append(activity.Conversation, Comment{ID: "C2", Author: Author{Login: "example", Bot: true}, Body: replyMarker + " R1 C1 -->", CreatedAt: now.Add(time.Minute)})
	settings.TrustedBots = []string{"example"}
	trigger(now.Add(time.Hour), "")
	activity.Conversation[1].Author = Author{Login: "example", Person: true}
	trigger(now.Add(time.Hour), "comments")
}

func TestCommentTriggerBoundaries(t *testing.T) {
	start := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	sl := flow.Slice{ID: "I1.1", PR: &flow.PR{HeadSHA: "abc", FirstSeenAt: start, HeadSeenAt: start}}
	snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc"}
	settings := flow.DefaultReviewSettings()
	person := Author{Login: "pat", Person: true}
	command := Comment{ID: "C1", Author: person, Body: settings.Command, CreatedAt: start.Add(time.Minute)}
	activity := &Activity{Visibility: "PUBLIC"}
	write := false
	check := func(now time.Time, want string, count int) *Action {
		t.Helper()
		action, _, _, err := ReviewTrigger(sl, settings, activity, snap, now, func(string) (bool, error) { return write, nil })
		if err != nil || (want == "" && action != nil) || (want != "" && (action == nil || action.Request.Trigger != want || len(action.Request.Comments) != count)) {
			t.Fatalf("action=%+v err=%v want %s/%d", action, err, want, count)
		}
		return action
	}
	now := start.Add(2 * time.Minute)
	activity.Conversation = []Comment{command}
	check(now, "", 0)
	write = true
	activity.Conversation[0].Author = Author{Login: "example", Bot: true}
	check(now, "", 0)
	activity.Conversation[0] = command
	activity.Conversation[0].CreatedAt = start.Add(-time.Minute)
	check(now, "", 0)
	activity.Conversation[0] = command
	activity.Conversation[0].Body = "Please /metronome fix"
	check(now, "", 0)
	activity.Conversation[0] = command
	check(now, "command", 1)
	feedback := Comment{ID: "C2", Author: person, Body: "Add tests", CreatedAt: now}
	activity.Threads = []Thread{{ID: "T1", Outdated: true, Comments: []Comment{feedback}}, {ID: "T2", Resolved: true, Comments: []Comment{feedback}}}
	action := check(now, "command", 1)
	if action.Request.Comments[0].ID != "T1" || !action.Request.Comments[0].Outdated {
		t.Fatal(action)
	}
	activity.Conversation = []Comment{{ID: "old", Author: person, Body: "Older feedback", CreatedAt: start.Add(-time.Minute)}}
	activity.Threads[0].Comments = append(activity.Threads[0].Comments, Comment{ID: "C3", Author: person, Body: "More feedback", CreatedAt: start.Add(9 * time.Minute)})
	check(start.Add(12*time.Minute), "", 0)
	check(start.Add(19*time.Minute), "comments", 1)
	activity.Threads = nil
	activity.Conversation = []Comment{command}
	for index := range 101 {
		activity.Conversation = append(activity.Conversation, Comment{ID: fmt.Sprintf("entry-%d", index), Author: person, Body: strings.Repeat("é", 5000), CreatedAt: now})
	}
	action = check(now, "command", 100)
	if len(action.Request.Comments[0].Text) > 8192 || !strings.HasSuffix(action.Request.Comments[0].Text, "[truncated]") {
		t.Fatal("missing text cap")
	}
}

func TestRequestChangesPrecedenceAndTrust(t *testing.T) {
	start := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	comment := Comment{ID: "R1", Author: Author{Login: "pat", Person: true}, Body: "/metronome fix\nPlease add tests", CreatedAt: start.Add(time.Minute)}
	activity := &Activity{Visibility: "PUBLIC", ReviewBodies: []ReviewBody{{Comment: comment, State: ReviewChangesRequested, CommitSHA: "abc"}}}
	sl := flow.Slice{ID: "I1.1", PR: &flow.PR{HeadSHA: "abc", FirstSeenAt: start, HeadSeenAt: start}}
	snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", Reviews: []Review{{ID: "R1", Author: "pat", State: ReviewChangesRequested, CommitSHA: "abc", SubmittedAt: comment.CreatedAt}}}
	settings := flow.DefaultReviewSettings()
	check := func(write bool, want string) {
		t.Helper()
		action, _, _, err := ReviewTrigger(sl, settings, activity, snap, start.Add(20*time.Minute), func(string) (bool, error) { return write, nil })
		if err != nil {
			t.Fatal(err)
		}
		if want == "" {
			if action != nil {
				t.Fatal(action)
			}
			return
		}
		if action == nil || action.Event != want || len(action.Request.Comments) != 1 {
			t.Fatalf("action=%#v want=%s", action, want)
		}
	}
	check(true, "changes-requested")
	sl.ReviewRequestIDs = []string{"github:I1.1:acme/app#7:review:R1/0"}
	sl.ReworkAt = start.Add(2 * time.Minute)
	sl.ReviewHandled = []string{"R1"}
	activity.Conversation = []Comment{{ID: "C1", Author: comment.Author, Body: "/metronome fix\nNew feedback", CreatedAt: start.Add(3 * time.Minute)}}
	check(true, "review-rework")
	sl.ReviewRequestIDs = nil
	sl.ReworkAt = time.Time{}
	sl.ReviewHandled = nil
	activity.Conversation = nil
	check(false, "")
	settings.ChangesRequested = false
	check(true, "review-rework")
	if _, _, _, err := ReviewTrigger(sl, settings, activity, snap, start.Add(time.Hour), func(string) (bool, error) { return false, errors.New("permission unavailable") }); err == nil {
		t.Fatal("permission failure ignored")
	}
}

func TestParseActivity(t *testing.T) {
	activity, err := ParseActivity([]byte(`{"data":{"viewer":{"login":"example[bot]"},"repository":{"visibility":"INTERNAL","pullRequest":{"author":{"login":"pat","__typename":"User"},"reviewThreads":{"totalCount":2,"nodes":[{"id":"T1","path":"app.go","originalLine":12,"isOutdated":true,"comments":{"totalCount":3,"nodes":[{"id":"C1","author":{"login":"pat","__typename":"User"}},{"id":"C2","author":{"login":"example[bot]","__typename":"Bot"}},{"id":"C3","author":{"login":"sam","__typename":"Mannequin"}}]}}]},"comments":{"nodes":[]},"reviews":{"nodes":[]}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	thread := activity.Threads[0]
	if !activity.Truncated || activity.Visibility != "INTERNAL" || activity.Viewer != "example[bot]" || activity.Author != (Author{Login: "pat", Person: true}) || thread.Line != 12 || !thread.Outdated || !thread.Comments[0].Author.Person || !thread.Comments[1].Author.Bot || thread.Comments[2].Author.Person {
		t.Fatalf("activity=%+v", activity)
	}
	activity, err = ParseActivity([]byte(`{"data":{"repository":{"pullRequest":{"author":null}}}}`))
	if err != nil || activity.Author != (Author{}) {
		t.Fatal(activity, err)
	}
}

func TestGHActivityIncludesHead(t *testing.T) {
	source := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if !strings.Contains(strings.Join(args, " "), "headRefOid reviewThreads") {
			t.Fatal(args)
		}
		return []byte(`{"data":{"repository":{"pullRequest":{"headRefOid":"head","reviewThreads":{"totalCount":1}}}}}`), nil
	}}
	activity, err := source.Activity(t.Context(), "acme/app", 7)
	if err != nil || activity.HeadSHA != "head" || !activity.Truncated {
		t.Fatal(activity, err)
	}
}

func TestCanWritePermission(t *testing.T) {
	for _, test := range []struct {
		body string
		err  error
		want bool
	}{{body: `{"permission":"write"}`, want: true}, {body: `{"permission":"maintain"}`, want: true}, {body: `{"permission":"admin"}`, want: true}, {body: `{"permission":"read","user":{"permissions":{"push":true}}}`, want: true}, {body: `{"permission":"triage"}`}, {err: errors.New("gh: not found (HTTP 404)")}} {
		source := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) != 2 || args[1] != "repos/acme/app/collaborators/pat/permission" {
				t.Fatal(args)
			}
			return []byte(test.body), test.err
		}}
		got, err := source.CanWrite(t.Context(), "acme/app", "pat")
		if err != nil || got != test.want {
			t.Fatalf("permission=%v err=%v want %v", got, err, test.want)
		}
	}
}

func TestCanWritePermissionHint(t *testing.T) {
	denied := errors.New("HTTP 403")
	gh := GH{Run: func(context.Context, ...string) ([]byte, error) { return nil, denied }}
	allowed, err := gh.CanWrite(t.Context(), "acme/app", "pat")
	if allowed || !errors.Is(err, denied) || !strings.Contains(err.Error(), "review.trust") {
		t.Fatal(allowed, err)
	}
}

func TestRequestChangesAlreadyActedOnAfterRename(t *testing.T) {
	start := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	comment := Comment{ID: "R1", Author: Author{Login: "pat", Person: true}, Body: "Please add tests", CreatedAt: start.Add(time.Minute)}
	for _, repo := range []string{"Acme/NewApp", "acme/newapp"} {
		for _, test := range []struct {
			id      string
			handled bool
		}{
			{"github:I1.1:old/app#7:review:R1/0", true},
			{"github:I1.1:old/app#7:review:R1/1", true},
			{"github:I1.1:old/app#7:review:R1/12", true},
			{"github:I1.1:Acme/NewApp#7:review:R1/2", true},
			{"github:I1.1:old/app#7:review:R1/01", true},
			{"github:I1.1:old/app#7:review:R1", false},
			{"github:I1.1:old/app#7:review:R1/no-index", false},
			{"github:I2.1:old/app#7:review:R1/0", false},
			{"github:I1.1:old/app#7:review:R2/0", false},
			{"prefix:github:I1.1:old/app#7:review:R1/0", false},
		} {
			t.Run(repo+"/"+test.id, func(t *testing.T) {
				id, handled := test.id, test.handled
				sl := flow.Slice{ID: "I1.1", Status: flow.SliceInReview, PR: &flow.PR{HeadSHA: "abc", FirstSeenAt: start, HeadSeenAt: start}, ReviewRequestIDs: []string{id}}
				if handled {
					sl.ReworkAt = start.Add(2 * time.Minute)
					sl.ReviewHandled = []string{"R1"}
				}
				snap := &Snapshot{Repo: repo, Number: 7, HeadSHA: "abc", Reviews: []Review{{ID: "R1", Author: "pat", State: ReviewChangesRequested, CommitSHA: "abc", SubmittedAt: comment.CreatedAt}}}
				activity := &Activity{Visibility: "PRIVATE", ReviewBodies: []ReviewBody{{Comment: comment, State: ReviewChangesRequested, CommitSHA: "abc"}}}
				action, notes, _, err := ReviewTrigger(sl, flow.DefaultReviewSettings(), activity, snap, start.Add(time.Hour), nil)
				if err != nil {
					t.Fatal(err)
				}
				if handled {
					if action != nil || !strings.Contains(strings.Join(notes, " "), "already acted on") {
						t.Fatal(action, notes)
					}
					activity.Conversation = []Comment{{ID: "C1", Author: comment.Author, Body: "/metronome fix\nNew feedback", CreatedAt: start.Add(3 * time.Minute)}}
					action, _, _, err = ReviewTrigger(sl, flow.DefaultReviewSettings(), activity, snap, start.Add(time.Hour), nil)
					if err != nil || action == nil || action.Event != "review-rework" {
						t.Fatal(action, err)
					}
				} else if action == nil || action.Event != "changes-requested" {
					t.Fatal(action, notes)
				}
				if !slices.Equal(sl.ReviewRequestIDs, []string{id}) {
					t.Fatal("historical IDs changed")
				}
			})
		}
	}
}

func TestCoveredThreadsPriorityAndMixedCommandOverflow(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	settings := flow.DefaultReviewSettings()
	settings.Trust = "logins"
	settings.Logins = []string{"sam", "rev"}
	snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head"}
	sl := flow.Slice{ID: "I1.1", PR: &flow.PR{Repo: snap.Repo, Number: 7, HeadSeenAt: at.Add(-time.Hour), FirstSeenAt: at.Add(-time.Hour)}}
	sl.ReviewCommands = []flow.RecordedCommand{{HistoryCommand: flow.HistoryCommand{CommandID: "recorded", EntryID: "recorded", Kind: "conversation", Author: "sam", CreatedAt: at.Add(time.Minute)}, Repo: snap.Repo, Number: 7}}
	activity := &Activity{Viewer: "viewer", Author: Author{Login: "owner"}}
	for i := 0; i < 230; i++ {
		id := fmt.Sprintf("covered-%03d", i)
		opener := Comment{ID: id + "-open", URL: "https://example.com/" + id, Author: Author{Login: "sam", Person: true}, Body: "counted opener", CreatedAt: at}
		reply := opener
		reply.ID = id + "-reply"
		reply.Author.Login = "rev"
		reply.Body = "counted reply"
		reply.CreatedAt = at.Add(time.Second)
		untrusted := reply
		untrusted.Author.Login = "outsider"
		untrusted.Body = "untrusted reply must not enter brief"
		untrusted.CreatedAt = at.Add(2 * time.Second)
		activity.Threads = append(activity.Threads, Thread{ID: id, Path: "app.go", Line: 12, Outdated: true, Comments: []Comment{untrusted, reply, opener}})
	}
	for i := 0; i < flow.ReviewPageLimit; i++ {
		activity.Conversation = append(activity.Conversation, Comment{ID: fmt.Sprintf("ordinary-%03d", i), Author: Author{Login: "rev", Person: true}, Body: "ordinary feedback", CreatedAt: at.Add(90 * time.Second)})
	}
	live := Comment{ID: "live", Body: "/metronome fix\nnew in-thread command", Author: Author{Login: "rev", Person: true}, CreatedAt: at.Add(2 * time.Minute)}
	activity.Threads = append(activity.Threads, Thread{ID: "new-command-thread", Comments: []Comment{live}})
	action, notes, _, err := ReviewTrigger(sl, settings, activity, snap, at.Add(time.Hour), nil)
	if err != nil || action == nil || action.Request.By != "rev" || action.Request.Trigger != "command" {
		t.Fatal(action, err)
	}
	if len(action.Request.Comments) != 100 || len(action.Request.Overflow) != 100 || action.Request.OverflowOmitted != 131 || !strings.Contains(strings.Join(notes, "\n"), "231 additional review comments omitted") {
		t.Fatal(action.Request, notes)
	}
	for _, page := range [][]flow.ReviewComment{action.Request.Comments, action.Request.Overflow} {
		for _, entry := range page {
			if !strings.HasPrefix(entry.ID, "covered-") || entry.Author != "sam" || entry.Path != "app.go" || entry.Line != 12 || entry.URL != "https://example.com/"+entry.ID || !entry.CreatedAt.Equal(at) || entry.Text != "sam: counted opener\nrev: counted reply" {
				t.Fatal(entry)
			}
		}
	}
}

func TestCommandTriggersSkipConsumedCommands(t *testing.T) {
	for _, kind := range []string{"thread", "conversation", "review"} {
		for _, recorded := range []bool{false, true} {
			for _, state := range []string{"eligible", "seen", "handled", "acted on"} {
				t.Run(fmt.Sprintf("%s/recorded=%t/%s", kind, recorded, state), func(t *testing.T) {
					_, sl, snap := commandGapFixture()
					sl.PR.Repo, sl.PR.Number = snap.Repo, snap.Number
					command := gapFixtureComment("fix", "/metronome fix", sl.PR.HeadSeenAt.Add(time.Minute))
					activity := &Activity{Visibility: "PRIVATE"}
					if recorded {
						sl.ReviewCommands = []flow.RecordedCommand{{HistoryCommand: flow.HistoryCommand{CommandID: command.ID, EntryID: command.ID, Kind: kind, CreatedAt: command.CreatedAt}, Repo: snap.Repo, Number: snap.Number}}
					} else {
						switch kind {
						case "thread":
							activity.Threads = []Thread{{ID: "T1", Comments: []Comment{command}}}
						case "conversation":
							activity.Conversation = []Comment{command}
						case "review":
							activity.ReviewBodies = []ReviewBody{{Comment: command}}
						}
					}
					switch state {
					case "seen":
						sl.CommandTracking = &flow.CommandTracking{Seen: []string{command.ID}}
					case "handled":
						sl.ReviewHandled = []string{command.ID}
					case "acted on":
						sl.ReviewRequestIDs = []string{"github:I1.1:acme/app#7:review:fix/1"}
					}
					settings := flow.DefaultReviewSettings()
					settings.QuietSeconds = 0
					action, _, skipped, err := ReviewTrigger(sl, settings, activity, snap, command.CreatedAt, nil)
					want := state == "eligible" || (recorded && state == "seen")
					if err != nil || (action != nil) != want || len(skipped) != 0 {
						t.Fatal(action, skipped, err)
					}
					if action != nil && action.Request.Trigger != "command" {
						t.Fatal(action)
					}
				})
			}
		}
	}
}
