package github

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

var statusStart = time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)

func statusFixture(status flow.SliceStatus) (flow.Slice, flow.ReviewSettings, *Snapshot, *Activity) {
	sl := flow.Slice{ID: "I1.1", Status: status, PR: &flow.PR{Repo: "acme/app", Number: 7, HeadSHA: "abc1234567", FirstSeenAt: statusStart, HeadSeenAt: statusStart, FeedbackAnyTime: true},
		RunWindows: []flow.RunWindow{{RunID: "R1", Login: "runner-bot", Start: statusStart.Add(-time.Hour)}}}
	settings := flow.DefaultReviewSettings()
	settings.TrustedBots = []string{"ci"}
	snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc1234567", State: PROpen, HeadChecks: ChecksSuccess}
	activity := &Activity{Viewer: "example[bot]", Visibility: "PRIVATE", HeadSHA: snap.HeadSHA}
	return sl, settings, snap, activity
}

func explainFixture(t *testing.T, sl flow.Slice, settings flow.ReviewSettings, snap *Snapshot, activity *Activity, cover approvalCover, canWrite func(string) (bool, error)) string {
	t.Helper()
	if canWrite == nil {
		canWrite = func(string) (bool, error) { return true, nil }
	}
	status, err := explainReview(sl, settings, "pat", snap, &ActivityRead{Activity: activity, stage: readFull}, statusStart.Add(30*time.Minute), canWrite, cover)
	if err != nil {
		t.Fatal(err)
	}
	return renderReviewStatus(status, settings.Command)
}

func TestReviewStatusReasons(t *testing.T) {
	pat := Author{Login: "pat", Person: true}
	at := statusStart.Add(20 * time.Minute)
	for _, test := range []struct {
		name    string
		status  flow.SliceStatus
		comment Comment
		review  bool
		prepare func(*flow.Slice, *approvalCover)
		want    string
	}{
		{name: "quiet period", status: flow.SliceInReview, comment: Comment{ID: "C1", URL: "https://example.com/c1", Body: "Rename this", Author: pat, CreatedAt: at},
			want: "**Not acting on, and why**\n- [comment from `pat`](https://example.com/c1): waiting for the quiet period, which ends at 09:30 UTC\n"},
		{name: "approval cover", status: flow.SliceInReview, comment: Comment{ID: "C1", URL: "https://example.com/c1", Body: "Summary of the change", Author: Author{Login: "ci[bot]", Bot: true}, CreatedAt: at},
			prepare: func(_ *flow.Slice, cover *approvalCover) { cover.at = at.Add(time.Minute) },
			want:    "- [comment from `ci[bot]`](https://example.com/c1): covered by an approval at this head (`abc1234`)\n"},
		{name: "untrusted author", status: flow.SliceInReview, comment: Comment{ID: "C1", URL: "https://example.com/c1", Body: "Looks odd", Author: Author{Login: "helper[bot]", Bot: true}, CreatedAt: at},
			want: "- [comment from `helper[bot]`](https://example.com/c1): author is not a trusted reviewer on this workstream\n"},
		{name: "run's own comment", status: flow.SliceInReview, comment: Comment{ID: "C1", URL: "https://example.com/c1", Body: "Progress notes", Author: Author{Login: "runner-bot", Person: true}, CreatedAt: at},
			want: "- [comment from `runner-bot`](https://example.com/c1): comment by a run on this slice: a run's own notes never start rework\n"},
		{name: "plain comment from before this head", status: flow.SliceInReview, comment: Comment{ID: "C1", URL: "https://example.com/c1", Body: "Nit", Author: pat, CreatedAt: at},
			prepare: func(sl *flow.Slice, _ *approvalCover) { sl.PR.HeadSeenAt = at.Add(time.Minute) },
			want:    "- [comment from `pat`](https://example.com/c1): needs a `/metronome fix` command to start rework\n"},
		{name: "command carried", status: flow.SliceInReview, comment: Comment{ID: "K1", URL: "https://example.com/k1", Body: "/metronome fix", Author: pat, CreatedAt: at},
			prepare: func(sl *flow.Slice, _ *approvalCover) {
				sl.ReviewCommands = []flow.RecordedCommand{{HistoryCommand: flow.HistoryCommand{CommandID: "K1", Kind: "conversation", EntryID: "K1"}, Repo: "acme/app", Number: 7, CarriedBy: "R385"}}
			},
			want: "- [`/metronome fix` from `pat`](https://example.com/k1): already carried into rework by run R385\n"},
		{name: "command deduplicated", status: flow.SliceInReview, comment: Comment{ID: "K2", URL: "https://example.com/k2", Body: "/metronome fix", Author: pat, CreatedAt: at},
			prepare: func(sl *flow.Slice, _ *approvalCover) { sl.ReviewHandled = []string{"K2"} },
			want:    "- [`/metronome fix` from `pat`](https://example.com/k2): already acted on; the same command does not start rework twice\n"},
		{name: "queued rework", status: flow.SliceQueued, comment: Comment{ID: "C1", URL: "https://example.com/c1", Body: "Rename this", Author: pat, CreatedAt: at},
			prepare: func(sl *flow.Slice, _ *approvalCover) {
				sl.Rework = true
				sl.ReviewComments = []flow.ReviewComment{{Kind: "conversation", ID: "C1"}}
			},
			want: "**Acting on**\n- [comment from `pat`](https://example.com/c1): queued for rework\n"},
		{name: "approved feedback in quiet period", status: flow.SliceApproved, comment: Comment{ID: "C1", URL: "https://example.com/c1", Body: "One more thing", Author: pat, CreatedAt: at},
			prepare: func(sl *flow.Slice, _ *approvalCover) { sl.PR.ApprovedAt = at.Add(-time.Minute) },
			want:    "- [comment from `pat`](https://example.com/c1): waiting for the quiet period, which ends at 09:30 UTC\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			sl, settings, snap, activity := statusFixture(test.status)
			var cover approvalCover
			if test.prepare != nil {
				test.prepare(&sl, &cover)
			}
			activity.Conversation = []Comment{test.comment}
			body := explainFixture(t, sl, settings, snap, activity, cover, nil)
			if !strings.Contains(body, test.want) || strings.Count(body, "\n- ") != 1 || strings.Contains(body, test.comment.Body+"\n") {
				t.Fatalf("got\n%s\nwant line %q", body, test.want)
			}
		})
	}
}

func TestReviewStatusMovesBetweenSections(t *testing.T) {
	at := statusStart.Add(20 * time.Minute)
	sl, settings, snap, activity := statusFixture(flow.SliceInReview)
	activity.Visibility = "PUBLIC"
	activity.Conversation = []Comment{{ID: "C1", URL: "https://example.com/c1", Body: "Rename this", Author: Author{Login: "sam", Person: true}, CreatedAt: at}}
	write := false
	canWrite := func(string) (bool, error) { return write, nil }
	if body := explainFixture(t, sl, settings, snap, activity, approvalCover{}, canWrite); !strings.Contains(body, "author is not a trusted reviewer") {
		t.Fatal(body)
	}
	write = true
	if body := explainFixture(t, sl, settings, snap, activity, approvalCover{}, canWrite); !strings.Contains(body, "waiting for the quiet period") {
		t.Fatal("an eligible comment did not move", body)
	}
	activity.Conversation[0].Author = Author{Login: "ci[bot]", Bot: true}
	if body := explainFixture(t, sl, settings, snap, activity, approvalCover{at: at.Add(time.Minute)}, canWrite); !strings.Contains(body, "covered by an approval") {
		t.Fatal("a covered comment did not move", body)
	}
	sl.ReviewHandled = []string{"C1"}
	if body := explainFixture(t, sl, settings, snap, activity, approvalCover{}, canWrite); body != clearedReviewStatus+"\n\n"+statusMarker {
		t.Fatal("a handled comment did not disappear", body)
	}
}

func TestReviewStatusLabelsAreSafe(t *testing.T) {
	status := reviewStatus{head: "abc1234567", lines: []statusLine{
		{label: "thread on `" + statusText("a`b<c>\nd.go") + "`", url: "javascript:alert(1)", why: "x"},
		{label: "comment", url: "https://example.com/a)b", why: "y"},
	}}
	body := renderReviewStatus(status, "/metronome fix")
	if !strings.Contains(body, "- thread on `abcd.go`: x\n") || !strings.Contains(body, "- comment: y\n") || strings.Contains(body, "javascript") ||
		!hasStatusMarker(body) || hasStatusMarker("quoted "+statusMarker+" text") {
		t.Fatal(body)
	}
	if escapeMarkers("note "+statusMarker) == "note "+statusMarker {
		t.Fatal("status marker not escaped in replies")
	}
}

func TestGHEditPRComment(t *testing.T) {
	var got []string
	response := `{"data":{"updateIssueComment":{"clientMutationId":null}}}`
	gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		got = args
		return []byte(response), nil
	}}
	if err := gh.EditPRComment(t.Context(), "acme/app", "IC_1", "body"); err != nil {
		t.Fatal(err)
	}
	want := []string{"api", "graphql", "-f", `query=mutation($id:ID!,$body:String!){updateIssueComment(input:{id:$id,body:$body}){clientMutationId}}`, "-f", "id=IC_1", "-f", "body=body"}
	if !slices.Equal(got, want) {
		t.Fatal(got)
	}
	for _, refused := range []string{`{"data":{"updateIssueComment":null}}`, `{"errors":[{"message":"Could not resolve to a node"}]}`, `{}`} {
		response = refused
		if err := gh.EditPRComment(t.Context(), "acme/app", "IC_1", "body"); err == nil {
			t.Fatal("accepted", refused)
		}
	}
}

func TestReviewStatusExplainsViewerComments(t *testing.T) {
	at := statusStart.Add(20 * time.Minute)
	pat := Author{Login: "pat", Person: true}
	for _, test := range []struct {
		name, body, want string
		acts             bool
	}{
		{name: "plain comment", body: "Rename this", want: "- [comment from `pat`](https://example.com/c1): waiting for the quiet period, which ends at 09:30 UTC\n"},
		{name: "fix command", body: "/metronome fix", want: "**Acting on**\n- [`/metronome fix` from `pat`](https://example.com/c1): starts a rework\n", acts: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			sl, settings, snap, activity := statusFixture(flow.SliceInReview)
			activity.Viewer = "pat"
			activity.Conversation = []Comment{
				{ID: "C1", URL: "https://example.com/c1", Body: test.body, Author: pat, CreatedAt: at},
				{ID: "S1", URL: "https://example.com/s1", Body: "Metronome review status\n\n" + statusMarker, Author: pat, CreatedAt: at.Add(time.Minute)},
			}
			body := explainFixture(t, sl, settings, snap, activity, approvalCover{}, nil)
			if !strings.Contains(body, test.want) || strings.Count(body, "\n- ") != 1 {
				t.Fatalf("got\n%s\nwant line %q", body, test.want)
			}
			action, _, _, err := reviewTrigger(sl, settings, activity, snap, statusStart.Add(30*time.Minute), func(string) (bool, error) { return true, nil }, "pat", approvalCover{})
			if err != nil {
				t.Fatal(err)
			}
			if (action != nil && action.Request.Trigger == "command") != test.acts {
				t.Fatalf("status line disagrees with reviewTrigger: %+v", action)
			}
		})
	}
}

func TestReviewStatusCommandAtOrBeforeFloor(t *testing.T) {
	at := statusStart.Add(20 * time.Minute)
	for _, test := range []struct {
		name    string
		prepare func(*flow.Slice)
		want    string
		acts    bool
	}{
		{name: "before head recording", prepare: func(sl *flow.Slice) { sl.PR.HeadSeenAt = at.Add(time.Minute) },
			want: "**Not acting on, and why**\n- [`/metronome fix` from `pat`](https://example.com/k1): posted at or before the head recording cutoff (09:21 UTC), so it does not start rework\n"},
		{name: "at head recording", prepare: func(sl *flow.Slice) { sl.PR.HeadSeenAt = at },
			want: "- [`/metronome fix` from `pat`](https://example.com/k1): posted at or before the head recording cutoff (09:20 UTC), so it does not start rework\n"},
		{name: "before approval", prepare: func(sl *flow.Slice) { sl.PR.ApprovedAt = at.Add(2 * time.Minute) },
			want: "- [`/metronome fix` from `pat`](https://example.com/k1): posted at or before the head recording cutoff (09:22 UTC), so it does not start rework\n"},
		{name: "before submit floor", prepare: func(sl *flow.Slice) {
			sl.PR.HeadSeenAt = at.Add(5 * time.Minute)
			sl.PR.CommandsFrom = at.Add(time.Minute)
		}, want: "- [`/metronome fix` from `pat`](https://example.com/k1): posted at or before the submit cutoff (09:21 UTC), so it does not start rework\n"},
		{name: "after the floor", prepare: func(*flow.Slice) {},
			want: "**Acting on**\n- [`/metronome fix` from `pat`](https://example.com/k1): starts a rework\n", acts: true},
		{name: "recorded before the floor", prepare: func(sl *flow.Slice) {
			sl.PR.HeadSeenAt = at.Add(time.Minute)
			sl.ReviewCommands = []flow.RecordedCommand{{HistoryCommand: flow.HistoryCommand{CommandID: "K1", Kind: "conversation", EntryID: "K1", Author: "pat", CreatedAt: at}, Repo: "acme/app", Number: 7}}
		}, want: "**Acting on**\n- [`/metronome fix` from `pat`](https://example.com/k1): starts a rework\n", acts: true},
		{name: "feedback any time", prepare: func(sl *flow.Slice) {
			sl.PR.FeedbackAnyTime = true
			sl.PR.HeadSeenAt = at.Add(time.Minute)
		}, want: "**Acting on**\n- [`/metronome fix` from `pat`](https://example.com/k1): starts a rework\n", acts: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			sl, settings, snap, activity := statusFixture(flow.SliceInReview)
			sl.PR.FeedbackAnyTime = false
			test.prepare(&sl)
			activity.Conversation = []Comment{{ID: "K1", URL: "https://example.com/k1", Body: "/metronome fix", Author: Author{Login: "pat", Person: true}, CreatedAt: at}}
			body := explainFixture(t, sl, settings, snap, activity, approvalCover{}, nil)
			if !strings.Contains(body, test.want) || strings.Count(body, "\n- ") != 1 {
				t.Fatalf("got\n%s\nwant line %q", body, test.want)
			}
			action, _, skipped, err := reviewTrigger(sl, settings, activity, snap, statusStart.Add(30*time.Minute), func(string) (bool, error) { return true, nil }, "pat", approvalCover{})
			if err != nil {
				t.Fatal(err)
			}
			if acted := action != nil && action.Request.CommandID == "K1"; acted != test.acts {
				t.Fatalf("status line disagrees with reviewTrigger: action %+v skipped %+v", action, skipped)
			}
		})
	}
}
