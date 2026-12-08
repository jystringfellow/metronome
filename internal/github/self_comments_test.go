package github

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

type selfReviewSource struct{ activity *Activity }

func (s selfReviewSource) Activity(context.Context, string, int) (*Activity, error) {
	return s.activity, nil
}
func (s selfReviewSource) CanWrite(context.Context, string, string) (bool, error) {
	return false, fmt.Errorf("unexpected permission read")
}
func (s selfReviewSource) ReplyToThread(context.Context, string, int, string, string) (string, error) {
	panic("write")
}
func (s selfReviewSource) ResolveThread(context.Context, string, string) error { panic("write") }
func (s selfReviewSource) CommentOnPR(context.Context, string, int, string) (string, error) {
	panic("write")
}

func TestSelfCommentsAcrossReviewConsumers(t *testing.T) {
	start := time.Date(2026, 12, 2, 9, 0, 0, 123000000, time.UTC)
	end := start.Add(2 * time.Minute)
	for _, test := range []struct {
		name, login string
		at          time.Time
		self        bool
		approvers   []string
	}{
		{"start rounded", "pat", start.Truncate(time.Second), true, nil},
		{"during run", "PAT", start.Add(time.Second), true, nil},
		{"after submit before head", "pat", end.Add(-time.Second), true, nil},
		{"exact end", "pat", end, true, nil},
		{"after end", "pat", end.Add(time.Nanosecond), false, nil},
		{"other reviewer", "sam", start.Add(time.Second), false, nil},
		{"before start", "pat", start.Truncate(time.Second).Add(-time.Nanosecond), false, nil},
		{"approver during run", "pat", start.Add(time.Second), false, []string{"PAT[bot]"}},
	} {
		for _, kind := range []string{"thread", "conversation", "review"} {
			for _, body := range []string{"Question about this code", "/metronome fix\nPlease clarify"} {
				t.Run(test.name+"/"+kind+"/"+body, func(t *testing.T) {
					sl := flow.Slice{ID: "I1.1", Approvers: test.approvers, RunWindows: []flow.RunWindow{{RunID: "R1", Login: "pat", Start: start, End: end}},
						PR:              &flow.PR{Repo: "acme/app", Number: 7, FirstSeenAt: start.Add(-time.Minute), HeadSeenAt: start.Add(-time.Minute), HeadSHA: "abc"},
						CommandTracking: &flow.CommandTracking{Repo: "acme/app", Number: 7, Since: start.Add(-time.Minute)}}
					settings := flow.DefaultReviewSettings()
					settings.Trust = "all"
					settings.QuietSeconds = 1
					comment := Comment{ID: "C1", Body: body, Author: Author{Login: test.login, Person: true}, CreatedAt: test.at}
					activity := &Activity{HeadSHA: "abc", Viewer: "poller", Author: Author{Login: "author", Person: true}}
					switch kind {
					case "thread":
						activity.Threads = []Thread{{ID: "T1", Comments: []Comment{comment}}}
					case "conversation":
						activity.Conversation = []Comment{comment}
					case "review":
						activity.ReviewBodies = []ReviewBody{{Comment: comment, CommitSHA: "abc"}}
					}
					permission := func(string) (bool, error) { t.Fatal("unexpected permission read"); return false, nil }
					counted, err := Counted(comment, settings, sl, activity, permission)
					if err != nil || counted == test.self || IsSelfComment(comment, sl) != test.self {
						t.Fatal(counted, err)
					}
					commands, err := commandsToRecord(sl, settings, activity, false, permission)
					wantCommand := !test.self && strings.HasPrefix(body, "/metronome fix")
					if err != nil || (len(commands) > 0) != wantCommand {
						t.Fatal(commands, err)
					}
					snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: PROpen}
					action, _, _, err := ReviewTrigger(sl, settings, activity, snap, end.Add(time.Hour), permission)
					if err != nil || (action == nil) != test.self {
						t.Fatal(action, err)
					}
					if action != nil && len(action.Request.RunnerNotes) != 0 {
						t.Fatal(action)
					}
					if test.approvers != nil && len(collectRunnerNotes(sl, activity)) != 0 {
						t.Fatal("approver became runner notes")
					}
					read := &ActivityRead{Activity: activity, stage: readFull}
					settled, err := ReviewSettled(settings, sl, "owner", snap, read, permission)
					if err != nil || (settled.Readiness == ReadinessReady) != (test.self || kind != "thread" || wantCommand) {
						t.Fatal(settled, err)
					}
					entries, err := (LiveReviews{Source: selfReviewSource{activity}}).LiveReviewEntries(context.Background(), flow.ReviewScope{
						Repo: "acme/app", Number: 7, SliceID: sl.ID, HeadSHA: "abc", FirstSeenAt: sl.PR.FirstSeenAt, Cutoff: end.Add(time.Hour), Settings: settings, RunWindows: sl.RunWindows, Approvers: sl.Approvers})
					if err != nil || (len(entries) == 0) != test.self {
						t.Fatal(entries, err)
					}
				})
			}
		}
	}
}

func TestRunnerNotesCollection(t *testing.T) {
	start := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	sl := flow.Slice{ID: "I1.1", PR: &flow.PR{Repo: "acme/app", Number: 7, FirstSeenAt: start.Add(-time.Hour), HeadSeenAt: start.Add(time.Minute), HeadSHA: "abc"},
		RunWindows: []flow.RunWindow{{RunID: "R1", Login: "pat", Start: start, End: start.Add(time.Minute)}}}
	self := Comment{ID: "self", Author: Author{Login: "pat", Person: true}, Body: "Earlier explanation", CreatedAt: start}
	reviewer := Comment{ID: "reviewer", Author: Author{Login: "sam", Person: true}, Body: "Please clarify", CreatedAt: start.Add(2 * time.Minute)}
	activity := &Activity{HeadSHA: "abc", Viewer: "poller", Threads: []Thread{{ID: "T1", Path: "app.go", Line: 7, Comments: []Comment{self, reviewer}}}}
	snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: PROpen}
	settings := flow.DefaultReviewSettings()
	settings.Trust = "all"
	settings.QuietSeconds = 1
	action, _, _, err := ReviewTrigger(sl, settings, activity, snap, start.Add(time.Hour), nil)
	if err != nil || action == nil || len(action.Request.RunnerNotes) != 1 || action.Request.RunnerNotes[0].ID != "self" ||
		len(action.Request.Comments) != 1 || strings.Contains(action.Request.Comments[0].Text, self.Body) {
		t.Fatal(action, err)
	}
	activity.Threads[0].Comments = []Comment{self}
	action, _, _, err = ReviewTrigger(sl, settings, activity, snap, start.Add(time.Hour), nil)
	if err != nil || action != nil {
		t.Fatal("self notes triggered rework", action, err)
	}
	for _, window := range []struct {
		name string
		end  time.Time
	}{
		{"open run", time.Time{}},
		{"same second as recorded head", start.Add(750 * time.Millisecond)},
	} {
		for _, kind := range []string{"thread", "conversation", "review"} {
			for _, excluded := range []struct{ name, id, body string }{
				{"recorded reply", "reply-by-id", "Automated reply"},
				{"reply marker", "reply-by-marker", "Automated reply\n" + replyMarker + " R1 T1 -->"},
				{"recorded criteria notice", "criteria-by-id", "Criteria updated"},
				{"criteria marker", "criteria-by-marker", "Criteria updated\n" + criteriaMarker + " -->"},
				{"empty body", "empty-body", ""},
				{"whitespace body", "blank-body", " \t\r\n "},
				{"empty ID", "", "Runner explanation without an ID"},
			} {
				t.Run(window.name+"/"+kind+"/"+excluded.name, func(t *testing.T) {
					shared := sl
					shared.RunWindows = []flow.RunWindow{{RunID: "R1", Login: "pat", Start: start, End: window.end}}
					shared.ReviewReplies = []string{"reply-by-id"}
					shared.CriteriaSyncComments = []string{"criteria-by-id"}
					activity := &Activity{HeadSHA: "abc", Viewer: "PAT", Threads: []Thread{{ID: "T1", Comments: []Comment{self}}},
						Conversation: []Comment{reviewer}}
					comment := self
					comment.ID, comment.Body = excluded.id, excluded.body
					if !IsSelfComment(comment, shared) {
						t.Fatal("fixture does not match the shared runner/poller window")
					}
					switch kind {
					case "thread":
						activity.Threads[0].Comments = append(activity.Threads[0].Comments, comment)
					case "conversation":
						activity.Conversation = append(activity.Conversation, comment)
					case "review":
						activity.ReviewBodies = []ReviewBody{{Comment: comment, CommitSHA: "abc"}}
					}
					notes := collectRunnerNotes(shared, activity)
					if len(notes) != 1 || notes[0].ID != self.ID || notes[0].Text != self.Body {
						t.Fatalf("runner notes include an owned or empty comment: %+v", notes)
					}
					action, _, _, err := ReviewTrigger(shared, settings, activity, snap, start.Add(time.Hour), nil)
					if err != nil || action == nil || len(action.Request.RunnerNotes) != 1 || action.Request.RunnerNotes[0].ID != self.ID {
						t.Fatal("rework did not retain only the runner explanation", action, err)
					}
				})
			}
		}
	}
	for i := 0; i < 105; i++ {
		c := self
		c.ID = fmt.Sprintf("note-%03d", i)
		c.Body = strings.Repeat("x", 9000)
		activity.Conversation = append(activity.Conversation, c)
	}
	notes := collectRunnerNotes(sl, activity)
	if len(notes) != flow.ReviewPageLimit || len(notes[0].Text) > 8192 {
		t.Fatal("notes not capped")
	}
}

func TestSelfCommentBotAndUnidentifiedWindows(t *testing.T) {
	now := time.Now()
	sl := flow.Slice{RunWindows: []flow.RunWindow{{Login: "example", Start: now}}}
	if !IsSelfComment(Comment{Author: Author{Login: "Example[bot]"}, CreatedAt: now}, sl) {
		t.Fatal("bot not normalized")
	}
	sl.RunWindows[0].Login = ""
	if IsSelfComment(Comment{Author: Author{Login: "example"}, CreatedAt: now}, sl) {
		t.Fatal("empty login excluded commenter")
	}
}
