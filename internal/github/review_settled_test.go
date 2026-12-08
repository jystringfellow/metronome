package github

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestUnansweredThreadsScansBeyondAdmissionBlocker(t *testing.T) {
	snap := &Snapshot{Repo: "acme/app", Number: 7, State: PROpen, HeadSHA: "head-a"}
	settings := flow.DefaultReviewSettings()
	opener := Comment{Author: Author{Login: "sam", Person: true}, URL: "https://example.com/1", CreatedAt: time.Now()}
	later := opener
	later.Author.Login, later.URL = "pat", "https://example.com/2"
	later.CreatedAt = opener.CreatedAt.Add(time.Second)
	readonly := opener
	readonly.Author.Login = "other"
	read := &ActivityRead{stage: readFull, Activity: &Activity{HeadSHA: snap.HeadSHA, Viewer: "viewer", Author: Author{Login: "pat"}, Visibility: "PUBLIC", Threads: []Thread{
		{ID: "unanswered", Path: "app.go", Line: 12, Comments: []Comment{opener}},
		{ID: "answered", Comments: []Comment{later, opener}},
		{ID: "resolved", Resolved: true, Comments: []Comment{opener}},
		{ID: "unknown", Comments: []Comment{readonly}},
	}}}
	failure := errors.New("permission unavailable")
	canWrite := func(login string) (bool, error) {
		if login == "other" {
			return false, failure
		}
		return true, nil
	}
	if verdict, err := ReviewSettled(settings, flow.Slice{}, "", snap, read, canWrite); verdict.Reason != flow.ReviewThreadsReason || err != nil {
		t.Fatal(verdict, err)
	}
	if threads, err := UnansweredThreads(settings, flow.Slice{}, "", snap, read, canWrite); threads != nil || !errors.Is(err, failure) {
		t.Fatal(threads, err)
	}
	read.Activity.Threads = read.Activity.Threads[:3]
	want := []flow.HeldThread{{ID: "unanswered", URL: opener.URL, Path: "app.go", Line: 12}}
	if threads, err := UnansweredThreads(settings, flow.Slice{}, "", snap, read, canWrite); !slices.Equal(threads, want) || err != nil {
		t.Fatal(threads, err)
	}
}

func TestReviewSettled(t *testing.T) {
	failure := errors.New("unavailable")
	start := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	trusted := Comment{Author: Author{Login: "sam", Person: true}, Body: "Please add a test", CreatedAt: start}
	command := trusted
	command.Body = "/metronome fix\nAddress it"
	commandReply := command
	commandReply.CreatedAt = start.Add(time.Second)
	author := Comment{Author: Author{Login: "PAT[bot]", Bot: true}, CreatedAt: start.Add(time.Second)}
	viewer := Comment{Author: Author{Login: "EXAMPLE", Bot: true}, CreatedAt: start.Add(time.Second)}
	pending := flow.PendingReplies{Repo: "acme/app", Number: 7, Head: "earlier"}
	type fixture struct {
		snap     *Snapshot
		read     *ActivityRead
		sl       flow.Slice
		settings flow.ReviewSettings
		canWrite func(string) (bool, error)
	}
	thread := func(f *fixture, comments ...Comment) {
		f.read.Activity.Threads = []Thread{{ID: "T1", Comments: comments}}
	}
	recorded := func(f *fixture, kind, entry, repo string, number int, carriedBy string) {
		thread(f, trusted)
		f.sl.ReviewCommands = []flow.RecordedCommand{{HistoryCommand: flow.HistoryCommand{CommandID: "X", Kind: kind, EntryID: entry},
			Repo: repo, Number: number, CarriedBy: carriedBy}}
	}
	for _, test := range []struct {
		name   string
		change func(*fixture)
		want   Readiness
		reason string
		err    error
	}{
		{"complete", func(*fixture) {}, ReadinessReady, "", nil},
		{"nil snapshot", func(f *fixture) { f.snap = nil }, ReadinessUnknown, "", nil},
		{"closed snapshot", func(f *fixture) { f.snap.State = PRClosed }, ReadinessUnknown, "", nil},
		{"nil read", func(f *fixture) { f.read = nil }, ReadinessUnknown, "", nil},
		{"nil activity", func(f *fixture) { f.read.Activity = nil }, ReadinessUnknown, "", nil},
		{"read error", func(f *fixture) { f.read.Err = failure }, ReadinessUnknown, "", failure},
		{"truncated read", func(f *fixture) { f.read.Truncated = true }, ReadinessUnknown, "", nil},
		{"truncated activity", func(f *fixture) { f.read.Activity.Truncated = true }, ReadinessUnknown, "", nil},
		{"failed capture", func(f *fixture) { f.read.capturedStage = readFull }, ReadinessUnknown, "", nil},
		{"empty viewer", func(f *fixture) { f.read.Activity.Viewer = "" }, ReadinessUnknown, "", nil},
		{"empty head", func(f *fixture) { f.read.Activity.HeadSHA = "" }, ReadinessUnknown, "", nil},
		{"wrong head", func(f *fixture) { f.read.Activity.HeadSHA = "other" }, ReadinessUnknown, "", nil},
		{"eligible pending", func(f *fixture) { f.sl.PendingReplies = []flow.PendingReplies{pending} }, ReadinessNotReady, "review replies are pending", nil},
		{"ineligible pending", func(f *fixture) {
			f.sl.PendingReplies = []flow.PendingReplies{{Repo: pending.Repo, Number: pending.Number},
				{Repo: "acme/other", Number: pending.Number, Head: pending.Head}, {Repo: pending.Repo, Number: 8, Head: pending.Head}}
		}, ReadinessReady, "", nil},
		{"plain feedback thread", func(f *fixture) { thread(f, trusted) }, ReadinessNotReady, "a trusted review thread is unanswered", nil},
		{"top-level conversation command", func(f *fixture) {
			thread(f, trusted)
			f.read.Activity.Conversation = []Comment{commandReply}
		}, ReadinessNotReady, flow.ReviewThreadsReason, nil},
		{"top-level review command", func(f *fixture) {
			thread(f, trusted)
			f.read.Activity.ReviewBodies = []ReviewBody{{Comment: commandReply}}
		}, ReadinessNotReady, flow.ReviewThreadsReason, nil},
		{"command thread", func(f *fixture) { thread(f, command) }, ReadinessReady, "", nil},
		{"command reply in a feedback thread", func(f *fixture) { thread(f, trusted, commandReply) }, ReadinessReady, "", nil},
		{"untrusted command does not exempt", func(f *fixture) {
			untrusted := commandReply
			untrusted.Author = Author{Login: "checker[bot]", Bot: true}
			thread(f, trusted, untrusted)
		}, ReadinessNotReady, "a trusted review thread is unanswered", nil},
		{"recorded command thread", func(f *fixture) { recorded(f, "thread", "T1", "acme/app", 7, "") }, ReadinessReady, "", nil},
		{"recorded command carried", func(f *fixture) { recorded(f, "thread", "T1", "acme/app", 7, "R1") }, ReadinessNotReady, "", nil},
		{"recorded command other thread", func(f *fixture) { recorded(f, "thread", "T2", "acme/app", 7, "") }, ReadinessNotReady, "", nil},
		{"recorded command other PR", func(f *fixture) { recorded(f, "thread", "T1", "acme/app", 8, "") }, ReadinessNotReady, "", nil},
		{"recorded command other repo", func(f *fixture) { recorded(f, "thread", "T1", "acme/other", 7, "") }, ReadinessNotReady, "", nil},
		{"recorded command other kind", func(f *fixture) { recorded(f, "review", "T1", "acme/app", 7, "") }, ReadinessNotReady, "", nil},
		{"command disabled", func(f *fixture) {
			f.settings.Command = ""
			thread(f, command)
		}, ReadinessNotReady, "a trusted review thread is unanswered", nil},
		{"command permission error", func(f *fixture) {
			f.read.Activity.Visibility = "PUBLIC"
			f.settings.TrustedBots = []string{"checker"}
			f.canWrite = func(string) (bool, error) { return false, failure }
			opener := trusted
			opener.Author = Author{Login: "checker[bot]", Bot: true}
			thread(f, opener, commandReply)
		}, ReadinessUnknown, "review permission unavailable", failure},
		{"truncated with pending", func(f *fixture) {
			f.read.Truncated = true
			f.sl.PendingReplies = []flow.PendingReplies{pending}
		}, ReadinessUnknown, "", nil},
		{"wrong head with unanswered", func(f *fixture) {
			f.read.Activity.HeadSHA = "other"
			thread(f, trusted)
		}, ReadinessUnknown, "", nil},
		{"pending with unanswered", func(f *fixture) {
			f.sl.PendingReplies = []flow.PendingReplies{pending}
			thread(f, trusted)
		}, ReadinessNotReady, "review replies are pending", nil},
		{"resolved", func(f *fixture) {
			thread(f, trusted)
			f.read.Activity.Threads[0].Resolved = true
		}, ReadinessReady, "", nil},
		{"empty thread", func(f *fixture) { thread(f) }, ReadinessReady, "", nil},
		{"author opener", func(f *fixture) { thread(f, author) }, ReadinessReady, "", nil},
		{"viewer opener", func(f *fixture) { thread(f, viewer) }, ReadinessReady, "", nil},
		{"author answer out of order", func(f *fixture) { thread(f, author, trusted) }, ReadinessReady, "", nil},
		{"viewer answer", func(f *fixture) { thread(f, trusted, viewer) }, ReadinessReady, "", nil},
		{"tied opener is not an answer", func(f *fixture) {
			author := author
			author.CreatedAt = start
			thread(f, author, trusted)
		}, ReadinessNotReady, "", nil},
		{"only another reviewer answers", func(f *fixture) {
			thread(f, trusted, Comment{Author: Author{Login: "rev", Person: true}, CreatedAt: start.Add(time.Second)})
		}, ReadinessNotReady, "", nil},
		{"empty and ghost openers", func(f *fixture) {
			thread(f, Comment{Author: Author{Person: true}, CreatedAt: start}, Comment{Author: Author{Login: "GhOsT", Person: true}, CreatedAt: start})
		}, ReadinessReady, "", nil},
		{"empty author is not an answer", func(f *fixture) {
			f.read.Activity.Author = Author{}
			thread(f, trusted, Comment{CreatedAt: start.Add(time.Second)})
		}, ReadinessNotReady, "", nil},
		{"ghost author is not an answer", func(f *fixture) {
			f.read.Activity.Author = Author{Login: "Ghost"}
			thread(f, trusted, Comment{Author: Author{Login: "ghost"}, CreatedAt: start.Add(time.Second)})
		}, ReadinessNotReady, "", nil},
		{"trusted bot suffix and case", func(f *fixture) {
			f.settings.TrustedBots = []string{"checker"}
			thread(f, Comment{Author: Author{Login: "CHECKER[Bot]"}, CreatedAt: start})
		}, ReadinessNotReady, "", nil},
		{"permission lookup fails", func(f *fixture) {
			f.read.Activity.Visibility = "PUBLIC"
			f.canWrite = func(string) (bool, error) { return false, failure }
			thread(f, trusted)
		}, ReadinessUnknown, "review permission unavailable", failure},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := fixture{snap: &Snapshot{Repo: "acme/app", Number: 7, State: PROpen, HeadSHA: "head"}, settings: flow.DefaultReviewSettings(),
				read: &ActivityRead{Activity: &Activity{Visibility: "PRIVATE", Viewer: "example[bot]", HeadSHA: "head", Author: Author{Login: "pat"}}}}
			test.change(&f)
			got, err := ReviewSettled(f.settings, f.sl, "", f.snap, f.read, f.canWrite)
			if got.Readiness != test.want || got.Reason == "" || (test.reason != "" && got.Reason != test.reason) || !errors.Is(err, test.err) {
				t.Fatalf("result = %+v, %v; want readiness %v, reason %q, error %v", got, err, test.want, test.reason, test.err)
			}
		})
	}
}

func TestItemOwnerReply(t *testing.T) {
	start := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	opener := Comment{Author: Author{Login: "sam", Person: true}, CreatedAt: start}
	ownerReply := Comment{Author: Author{Login: "Lee", Person: true}, CreatedAt: start.Add(time.Second)}
	tied := ownerReply
	tied.CreatedAt = start
	bot := ownerReply
	bot.Author = Author{Login: "Lee", Bot: true}
	ghost := ownerReply
	ghost.Author.Login = "Ghost"
	settings := flow.DefaultReviewSettings()
	snap := &Snapshot{State: PROpen, HeadSHA: "head"}
	for _, test := range []struct {
		name     string
		owner    string
		comments []Comment
		answered bool
	}{
		{"later reply", "lee", []Comment{opener, ownerReply}, true},
		{"former owner", "pat", []Comment{opener, ownerReply}, false},
		{"owner opens thread", "lee", []Comment{tied}, false},
		{"same timestamp", "lee", []Comment{opener, tied}, false},
		{"bot with matching login", "lee", []Comment{opener, bot}, false},
		{"ghost", "ghost", []Comment{opener, ghost}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			read := &ActivityRead{Activity: &Activity{Visibility: "PRIVATE", HeadSHA: snap.HeadSHA, Viewer: "example[bot]",
				Threads: []Thread{{ID: "T1", Comments: test.comments}}}}
			verdict, err := ReviewSettled(settings, flow.Slice{}, test.owner, snap, read, nil)
			want := ReadinessNotReady
			if test.answered {
				want = ReadinessReady
			}
			if err != nil || verdict.Readiness != want {
				t.Fatalf("settled = %+v, %v; want %v", verdict, err, want)
			}
			threads, err := UnansweredThreads(settings, flow.Slice{}, test.owner, snap, read, nil)
			if err != nil || (len(threads) == 0) != test.answered {
				t.Fatalf("unanswered = %+v, %v; want answered %v", threads, err, test.answered)
			}
		})
	}
}

func TestItemOwnerReplyTrust(t *testing.T) {
	start := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	opener := Comment{Author: Author{Login: "sam", Person: true}, CreatedAt: start}
	reply := Comment{Author: Author{Login: "Lee", Person: true}, CreatedAt: start.Add(time.Second)}
	snap := &Snapshot{State: PROpen, HeadSHA: "head"}
	read := &ActivityRead{Activity: &Activity{Visibility: "PUBLIC", HeadSHA: snap.HeadSHA, Viewer: "example[bot]",
		Threads: []Thread{{ID: "T1", Comments: []Comment{opener, reply}}}}}
	failure := errors.New("permission unavailable")
	for _, test := range []struct {
		name       string
		ownerWrite bool
		lookupErr  error
		want       Readiness
		wantReason string
	}{
		{"no write access", false, nil, ReadinessNotReady, flow.ReviewThreadsReason},
		{"write access", true, nil, ReadinessReady, "review activity settled"},
		{"permission lookup fails", false, failure, ReadinessUnknown, "review permission unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			canWrite := func(login string) (bool, error) {
				switch login {
				case "sam":
					return true, nil
				case "lee":
					return test.ownerWrite, test.lookupErr
				default:
					t.Fatalf("unexpected permission lookup for %q", login)
					return false, nil
				}
			}
			settings := flow.DefaultReviewSettings()
			verdict, err := ReviewSettled(settings, flow.Slice{}, "lee", snap, read, canWrite)
			if verdict.Readiness != test.want || verdict.Reason != test.wantReason || !errors.Is(err, test.lookupErr) {
				t.Errorf("settled = %+v, %v; want %v, %q, %v", verdict, err, test.want, test.wantReason, test.lookupErr)
			}
			var wantThreads []flow.HeldThread
			if test.want == ReadinessNotReady {
				wantThreads = []flow.HeldThread{{ID: "T1"}}
			}
			threads, err := UnansweredThreads(settings, flow.Slice{}, "lee", snap, read, canWrite)
			if !slices.Equal(threads, wantThreads) || !errors.Is(err, test.lookupErr) {
				t.Errorf("unanswered = %+v, %v; want %+v, %v", threads, err, wantThreads, test.lookupErr)
			}
		})
	}
}

func TestReviewSettledDoesNotTrustRequiredAIReviewer(t *testing.T) {
	settings := flow.DefaultReviewSettings()
	settings.RequiredAIReviewers = []string{"checker"}
	snap := &Snapshot{State: PROpen, HeadSHA: "head", HeadChecks: ChecksSuccess}
	read := &ActivityRead{Activity: &Activity{Viewer: "example[bot]", HeadSHA: snap.HeadSHA,
		Threads: []Thread{{Comments: []Comment{{Author: Author{Login: "Checker[bot]", Bot: true}, CreatedAt: time.Unix(1, 0)}}}}}}
	settled, err := ReviewSettled(settings, flow.Slice{}, "", snap, read, nil)
	if err != nil || settled.Readiness != ReadinessReady {
		t.Fatal(settled, err)
	}
	if human := HumanReviewReadiness(settings, flow.DefaultMergeSettings(), snap, read); human.Readiness != ReadinessNotReady || human.Reason != "a required reviewer's thread is unresolved" {
		t.Fatal(human)
	}
}

func TestTopLevelFixReviewEntryCoverage(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, kind := range []string{"conversation", "review"} {
		for _, recorded := range []bool{false, true} {
			for _, scenario := range []string{"covered", "equal", "later", "zero opener timestamp", "zero reply timestamp", "zero untrusted reply timestamp", "untrusted reply", "trusted non-answering reply", "author command", "untrusted command", "disabled", "zero command timestamp", "carried", "handled", "seen", "rework", "cutoff", "acted review", "pending", "incomplete", "permission"} {
				t.Run(kind+"/"+scenario+map[bool]string{true: "/recorded", false: "/live"}[recorded], func(t *testing.T) {
					settings := flow.DefaultReviewSettings()
					settings.Trust, settings.Logins = "logins", []string{"sam", "pat"}
					snap := &Snapshot{Repo: "acme/app", Number: 7, State: PROpen, HeadSHA: "head"}
					sl := flow.Slice{ID: "I1.1", PR: &flow.PR{Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA, HeadSeenAt: at.Add(-time.Hour)}}
					opener := Comment{ID: "open", URL: "https://example.com/thread", Body: "earliest feedback", Author: Author{Login: "sam", Person: true}, CreatedAt: at}
					command := Comment{ID: "fix", Body: "/metronome fix", Author: Author{Login: "sam", Person: true}, CreatedAt: at.Add(time.Minute)}
					activity := &Activity{HeadSHA: "head", Viewer: "viewer", Author: Author{Login: "pat", Person: true}, Threads: []Thread{{ID: "T1", Path: "app.go", Line: 12, Comments: []Comment{opener}}}}
					read := &ActivityRead{Activity: activity, stage: readFull}
					var canWrite func(string) (bool, error)
					covered := true
					switch scenario {
					case "equal":
						activity.Threads[0].Comments[0].CreatedAt = command.CreatedAt
						covered = false
					case "later":
						activity.Threads[0].Comments[0].CreatedAt = command.CreatedAt.Add(time.Second)
						covered = false
					case "zero opener timestamp":
						activity.Threads[0].Comments[0].CreatedAt = time.Time{}
						covered = false
					case "zero reply timestamp", "zero untrusted reply timestamp":
						reply := opener
						reply.ID, reply.CreatedAt = "missing-time", time.Time{}
						if scenario == "zero untrusted reply timestamp" {
							reply.Author.Login = "outsider"
						}
						activity.Threads[0].Comments = append(activity.Threads[0].Comments, reply)
						covered = false
					case "untrusted reply", "trusted non-answering reply":
						reply := opener
						reply.ID = "reply"
						if scenario == "untrusted reply" {
							reply.Author.Login = "outsider"
						}
						reply.CreatedAt = command.CreatedAt.Add(time.Second)
						activity.Threads[0].Comments = append([]Comment{reply}, opener)
						covered = false
					case "author command":
						command.Author.Login = "pat"
					case "untrusted command":
						command.Author.Login = "outsider"
						covered = false
					case "zero command timestamp":
						command.CreatedAt = time.Time{}
						covered = false
					case "disabled":
						settings.Command = ""
						covered = false
					case "carried", "handled", "seen", "rework", "cutoff", "acted review":
						covered = false
					case "pending":
						sl.PendingReplies = []flow.PendingReplies{{Repo: snap.Repo, Number: 7, Head: "head"}}
						covered = false
					case "incomplete":
						read.Truncated = true
						covered = false
					case "permission":
						settings.Trust = "auto"
						canWrite = func(login string) (bool, error) {
							if login == "command-author" {
								return false, errors.New("unavailable")
							}
							return true, nil
						}
						command.Author.Login = "command-author"
						covered = false
					}
					if kind == "conversation" {
						activity.Conversation = []Comment{command}
					} else {
						activity.ReviewBodies = []ReviewBody{{Comment: command}}
					}
					if recorded || scenario == "carried" {
						if scenario == "untrusted command" || scenario == "permission" {
							return
						}
						sl.ReviewCommands = []flow.RecordedCommand{{HistoryCommand: flow.HistoryCommand{CommandID: "fix", EntryID: "fix", Kind: kind, CreatedAt: command.CreatedAt}, Repo: snap.Repo, Number: 7}}
						if scenario == "carried" {
							sl.ReviewCommands[0].CarriedBy = "R1"
						}
					}
					switch scenario {
					case "handled":
						sl.ReviewHandled = []string{"fix"}
					case "seen":
						sl.CommandTracking = &flow.CommandTracking{Seen: []string{"fix"}}
						covered = recorded
					case "rework":
						sl.ReworkAt = command.CreatedAt
					case "cutoff":
						sl.PR.HeadSeenAt = command.CreatedAt
					case "acted review":
						sl.ReviewRequestIDs = []string{"github:I1.1:acme/app#7:review:fix/1"}
					}
					got, err := ReviewEntrySettled(settings, sl, "", snap, read, canWrite)
					missingTime := scenario == "zero opener timestamp" || scenario == "zero reply timestamp" || scenario == "zero untrusted reply timestamp"
					if (got.Readiness == ReadinessReady) != covered || (err != nil) != (scenario == "permission" || missingTime) {
						t.Fatalf("coverage=%t got=%+v err=%v", covered, got, err)
					}
					if missingTime {
						threads, threadErr := UnansweredThreads(settings, sl, "", snap, read, canWrite)
						strict, strictErr := ReviewSettled(settings, sl, "", snap, read, canWrite)
						if got.Readiness != ReadinessUnknown || !errors.Is(err, errThreadTimestamp) || threads != nil || !errors.Is(threadErr, errThreadTimestamp) || strict.Readiness != ReadinessUnknown || !errors.Is(strictErr, errThreadTimestamp) {
							t.Fatal(got, strict, threads, err, strictErr, threadErr)
						}
					}
					if scenario == "pending" && got.Reason != flow.ReviewPendingReason {
						t.Fatal(got)
					}
					if scenario == "covered" {
						strict, err := ReviewSettled(settings, sl, "", snap, read, canWrite)
						if err != nil || strict.Readiness != ReadinessNotReady || strict.Reason != flow.ReviewThreadsReason {
							t.Fatal(strict, err)
						}
					}
					if scenario == "equal" || scenario == "later" || scenario == "untrusted reply" || scenario == "trusted non-answering reply" {
						threads, err := UnansweredThreads(settings, sl, "", snap, read, canWrite)
						if err != nil || len(threads) != 1 || got.Reason != flow.ReviewThreadsAfterCommandReason(threads) {
							t.Fatal(got, threads, err)
						}
					}
				})
			}
		}
	}
}

func TestReviewEntryCoverageIsLazyAndFailsClosed(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	snap := &Snapshot{Repo: "acme/app", Number: 7, State: PROpen, HeadSHA: "head"}
	settings := flow.DefaultReviewSettings()
	opener := Comment{ID: "open", Author: Author{Login: "sam", Person: true}, CreatedAt: at}
	activity := &Activity{HeadSHA: "head", Viewer: "viewer", Threads: []Thread{{ID: "first", Path: "first.go", Comments: []Comment{opener}}}, Conversation: []Comment{{ID: "unrelated", Body: "ordinary note", Author: Author{Login: "unknown", Person: true}, CreatedAt: at.Add(time.Minute)}}}
	read := &ActivityRead{Activity: activity, stage: readFull}
	permission := func(login string) (bool, error) {
		if login == "unknown" {
			return false, errors.New("permission unavailable")
		}
		return true, nil
	}
	got, err := ReviewEntrySettled(settings, flow.Slice{}, "", snap, read, permission)
	if err != nil || got.Reason != flow.ReviewThreadsReason {
		t.Fatal(got, err)
	}
	later := opener
	later.Author.Login = "unknown"
	activity.Threads = append(activity.Threads, Thread{ID: "second", Comments: []Comment{later}})
	got, err = ReviewEntrySettled(settings, flow.Slice{}, "", snap, read, permission)
	if err != nil || got.Reason != flow.ReviewThreadsReason {
		t.Fatal(got, err)
	}
	command := activity.Conversation[0]
	command.ID = "fix"
	command.Author.Login = "sam"
	command.Body = "/metronome fix"
	activity.Conversation = append(activity.Conversation, command)
	got, err = ReviewEntrySettled(settings, flow.Slice{}, "", snap, read, permission)
	if err == nil || got.Readiness != ReadinessUnknown {
		t.Fatal(got, err)
	}
}

func TestTopLevelFixLifecycleFloors(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, kind := range []string{"conversation", "review"} {
		for _, recorded := range []bool{false, true} {
			for _, boundary := range []string{"rework", "head", "submit", "submit after head", "other PR"} {
				for _, offset := range []time.Duration{-time.Second, 0, time.Second} {
					t.Run(fmt.Sprintf("%s/recorded=%t/%s/%s", kind, recorded, boundary, offset), func(t *testing.T) {
						snap := &Snapshot{Repo: "acme/app", Number: 7, State: PROpen, HeadSHA: "head"}
						sl := flow.Slice{PR: &flow.PR{Repo: snap.Repo, Number: snap.Number, HeadSeenAt: at}}
						switch boundary {
						case "rework":
							sl.ReworkAt = at
							sl.PR.HeadSeenAt = at.Add(-time.Minute)
						case "submit":
							sl.PR.CommandsFrom = at
							sl.PR.HeadSeenAt = at.Add(time.Minute)
						case "submit after head":
							sl.PR.CommandsFrom = at.Add(time.Minute)
						case "other PR":
							sl.PR.Number++
							sl.PR.HeadSeenAt = at.Add(time.Hour)
							sl.ReworkAt = at
						}
						command := gapFixtureComment("fix", "/metronome fix", at.Add(offset))
						activity := &Activity{Visibility: "PRIVATE", HeadSHA: "head", Viewer: "viewer", Threads: []Thread{{ID: "T1", Path: "app.go", Line: 12, Comments: []Comment{gapFixtureComment("opener", "Please add tests", at.Add(-time.Hour))}}}}
						if recorded {
							sl.ReviewCommands = []flow.RecordedCommand{{HistoryCommand: flow.HistoryCommand{CommandID: command.ID, EntryID: command.ID, Kind: kind, CreatedAt: command.CreatedAt}, Repo: snap.Repo, Number: snap.Number}}
							sl.CommandTracking = &flow.CommandTracking{Seen: []string{command.ID}}
						} else if kind == "conversation" {
							activity.Conversation = []Comment{command}
						} else {
							activity.ReviewBodies = []ReviewBody{{Comment: command}}
						}
						read := &ActivityRead{Activity: activity, stage: readFull}
						settings := flow.DefaultReviewSettings()
						got, err := ReviewEntrySettled(settings, sl, "", snap, read, nil)
						threads, threadErr := UnansweredThreads(settings, sl, "", snap, read, nil)
						if err != nil || threadErr != nil || (got.Readiness == ReadinessReady) != (offset > 0) || len(threads) != map[bool]int{true: 0, false: 1}[offset > 0] {
							t.Fatal(got, threads, err, threadErr)
						}
						if offset <= 0 && got.Reason != flow.ReviewThreadsReason {
							t.Fatal(got)
						}
					})
				}
			}
		}
	}
}
