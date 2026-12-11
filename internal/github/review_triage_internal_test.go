package github

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestPartialReviewFeedbackRequiresCompleteCommentEvidence(t *testing.T) {
	for _, scenario := range []string{"reviews only", "snapshot reviews", "comments gap", "threads gap", "thread comments gap", "unknown truncation", "missing viewer", "wrong head", "unknown decision", "decision disagreement", "read failure", "first page", "untrusted", "permission failure"} {
		t.Run(scenario, func(t *testing.T) {
			start := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
			sl := flow.Slice{Status: flow.SliceApproved, Approvers: []string{"rev"}, PR: &flow.PR{Repo: "acme/app", Number: 7, HeadSHA: "head-a", HeadSeenAt: start}}
			snap := &Snapshot{Repo: "acme/app", Number: 7, State: PROpen, HeadSHA: "head-a", ReviewsIncomplete: true}
			activity := &Activity{HeadSHA: "head-a", Viewer: "viewer", Visibility: "PUBLIC", Truncated: true, Gaps: []Gap{{Part: "reviews", Read: 100, Total: 101, Reason: "page budget"}}, Conversation: []Comment{{ID: "C1", Author: Author{Login: "rev", Person: true}, Body: "Please explain", CreatedAt: start.Add(time.Minute)}}}
			read := &ActivityRead{stage: readFull, Truncated: true, Activity: activity}
			settings := flow.DefaultReviewSettings()
			settings.Trust = "approvers"
			var permissionErr error
			switch scenario {
			case "snapshot reviews":
				activity.Truncated, activity.Gaps, read.Truncated = false, nil, false
			case "comments gap":
				activity.Gaps = append(activity.Gaps, Gap{Part: "comments"})
			case "threads gap":
				activity.Gaps = append(activity.Gaps, Gap{Part: "reviewThreads"})
			case "thread comments gap":
				activity.Gaps = append(activity.Gaps, Gap{Part: "thread T1"})
			case "unknown truncation":
				activity.Gaps = nil
			case "missing viewer":
				activity.Viewer = ""
			case "wrong head":
				activity.HeadSHA = "head-b"
			case "unknown decision":
				activity.ReviewDecisionUnknown = true
			case "decision disagreement":
				activity.ReviewDecision = "REVIEW_REQUIRED"
			case "read failure":
				read.Err = errors.New("read unavailable")
			case "first page":
				read.stage = readFirst
			case "untrusted":
				activity.Conversation[0].Author.Login = "other"
			case "permission failure":
				settings.Trust = "auto"
				permissionErr = errors.New("permission unavailable")
			}
			gaps := append([]Gap(nil), activity.Gaps...)
			f, _ := assessFeedback(sl, settings, "pat", snap, read, start.Add(2*time.Minute), func(string) (bool, error) { return false, permissionErr }, approvalCover{})
			pending := scenario == "reviews only" || scenario == "snapshot reviews"
			if f.Known || f.pending() != pending {
				t.Fatalf("partial review evidence: known=%t pending=%t want pending=%t", f.Known, f.pending(), pending)
			}
			if !reflect.DeepEqual(gaps, activity.Gaps) || !snap.ReviewsIncomplete || activity.Truncated != (scenario != "snapshot reviews") || read.Truncated != (scenario != "snapshot reviews") {
				t.Fatal("feedback assessment altered completeness evidence")
			}
		})
	}
}

func TestPartialReviewFixCommandsRemainDefinite(t *testing.T) {
	for _, gap := range []string{"reviews", "snapshot reviews"} {
		for _, kind := range []string{"thread", "thread text", "answered thread", "conversation", "review", "recorded"} {
			t.Run(gap+"/"+kind, func(t *testing.T) {
				start := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
				sl := flow.Slice{Status: flow.SliceApproved, Approvers: []string{"rev"}, PR: &flow.PR{Repo: "acme/app", Number: 7, HeadSHA: "head-a", HeadSeenAt: start}}
				snap := &Snapshot{Repo: "acme/app", Number: 7, State: PROpen, HeadSHA: "head-a", ReviewsIncomplete: gap == "snapshot reviews"}
				activity := &Activity{HeadSHA: "head-a", Viewer: "viewer", Visibility: "PUBLIC"}
				if gap == "reviews" {
					activity.Truncated = true
					activity.Gaps = []Gap{{Part: "reviews", Read: 100, Total: 101, Reason: "page budget"}}
				}
				command := Comment{ID: "fix", Author: Author{Login: "rev", Person: true}, Body: "/metronome fix", CreatedAt: start.Add(time.Minute)}
				switch kind {
				case "thread", "thread text", "answered thread":
					if kind == "thread text" {
						command.Body += "\nPlease explain the edge case"
					}
					activity.Threads = []Thread{{ID: "T1", Comments: []Comment{command}}}
					if kind == "answered thread" {
						activity.Threads[0].Comments = append(activity.Threads[0].Comments, Comment{ID: "reply", Author: Author{Login: "pat", Person: true}, Body: "Acknowledged", CreatedAt: start.Add(2 * time.Minute)})
					}
				case "conversation":
					activity.Conversation = []Comment{command}
				case "review":
					activity.ReviewBodies = []ReviewBody{{Comment: command, State: ReviewApproved, CommitSHA: snap.HeadSHA}}
				case "recorded":
					sl.ReviewCommands = []flow.RecordedCommand{{HistoryCommand: flow.HistoryCommand{CommandID: command.ID, EntryID: command.ID, Kind: "conversation", Author: "rev", CreatedAt: command.CreatedAt}, Repo: snap.Repo, Number: snap.Number, Bare: true}}
				}
				read := &ActivityRead{stage: readFull, Truncated: activity.Truncated, Activity: activity}
				gaps := append([]Gap(nil), activity.Gaps...)
				settings := flow.DefaultReviewSettings()
				settings.Trust = "approvers"
				f, err := assessFeedback(sl, settings, "pat", snap, read, start.Add(3*time.Minute), func(string) (bool, error) { return false, nil }, approvalCover{})
				if err != nil || f.Known || f.Command == nil || f.Command.Request.Trigger != "command" {
					t.Fatalf("partial reviews must retain a definite command: %+v, %v", f, err)
				}
				if !reflect.DeepEqual(gaps, activity.Gaps) || activity.Truncated != (gap == "reviews") || read.Truncated != (gap == "reviews") || snap.ReviewsIncomplete != (gap == "snapshot reviews") {
					t.Fatal("command assessment altered completeness evidence")
				}
			})
		}
	}
}
