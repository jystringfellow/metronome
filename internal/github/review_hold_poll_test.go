package github_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

func (test *commandPoll) unansweredThread() github.Thread {
	comment := test.feedback()
	comment.URL = "https://example.com/acme/app/pull/7#comment-1"
	return github.Thread{ID: "T1", Path: "app.go", Line: 12, Comments: []github.Comment{comment}}
}

func (test *commandPoll) startReviewHold() flow.Slice {
	test.t.Helper()
	test.snap.HeadChecks = github.ChecksSuccess
	test.reviews.activity.Threads = []github.Thread{test.unansweredThread()}
	result := test.poll("pr-opened", "checks")
	if len(result.Holds) != 1 || result.Holds[0].Type != flow.EvReviewHoldRecorded {
		test.t.Fatal(result)
	}
	return slice(test.t, test.engine)
}

func TestPollReviewHoldBoard(t *testing.T) {
	test := newCommandPoll(t, false)
	test.startReviewHold()
	var board api.Board
	if err := test.poller.Client.Get(t.Context(), "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	sl := board.Slices[0]
	hold := sl.ReviewHold
	want := flow.HeldThread{ID: "T1", URL: test.unansweredThread().Comments[0].URL, Path: "app.go", Line: 12}
	if sl.Status != flow.SlicePROpen || !sl.HoldsExecute || len(board.Flags) != 0 || hold == nil ||
		hold.Kind != "threads" || hold.Reason != "a trusted review thread is unanswered" || hold.Repo != "acme/app" || hold.Number != 7 ||
		hold.Head != "head-a" || !hold.ThreadsCurrent || !slices.Equal(hold.Threads, []flow.HeldThread{want}) || !hold.Since.Equal(test.clock) {
		t.Fatalf("slice %+v, hold %+v, asks %+v", sl, hold, board.Flags)
	}
	before := test.engine.LastSeq()
	result := test.poll()
	if len(result.Holds) != 0 || result.Held[sl.ID].Kind != "threads" || test.engine.LastSeq() != before {
		t.Fatal(result)
	}
}

func TestPollReplyAskGraceAndAutomaticClose(t *testing.T) {
	for _, how := range []string{"owner replied", "PR author replied", "resolved"} {
		t.Run(how, func(t *testing.T) {
			test := newCommandPollWithReviewDefaults(t, false, flow.PartialReviewSettings{HoldAskAfterSeconds: new(1800), QuietSeconds: new(0)})
			ctx := t.Context()
			test.snap.HeadChecks = github.ChecksSuccess
			first, second := test.unansweredThread(), test.unansweredThread()
			second.ID = "T2"
			second.Comments[0].URL = "https://example.com/acme/app/pull/7#comment-2"
			test.reviews.activity.Threads = []github.Thread{second, first}
			test.reviews.activity.Author.Login = "lee"
			test.reviews.activity.Viewer = "example[bot]"
			test.poll("pr-opened", "checks")
			board := func() api.Board {
				t.Helper()
				var board api.Board
				if err := test.poller.Client.Get(ctx, "/v1/board", &board); err != nil {
					t.Fatal(err)
				}
				return board
			}
			current := board()
			if len(current.Flags) != 1 || current.Slices[0].TriageAsk == nil {
				t.Fatal(current)
			}
			flag := current.Flags[0]
			if flag.Owner != "pat" || flag.Ask != flow.AskDecide || !strings.Contains(flag.Question, "reasoned reply or a fix") {
				t.Fatal(flag)
			}
			test.clock = test.clock.Add(time.Hour)
			if again := test.poll(); len(again.Holds) != 0 || len(board().Flags) != 1 {
				t.Fatal(again)
			}
			test.reviews.activity.Truncated = true
			unknown := test.heldPoll("review activity incomplete", 1)
			if len(unknown.Holds) != 1 || board().Flags[0].ID != flag.ID {
				t.Fatal(unknown)
			}
			test.reviews.activity.Truncated = false
			test.reviews.activity.Threads = []github.Thread{second}
			test.poll()
			current = board()
			if len(current.Flags) != 1 || current.Flags[0] != flag || len(current.Slices[0].ReviewHold.Threads) != 1 || current.Slices[0].ReviewHold.Threads[0].ID != second.ID {
				t.Fatal(current.Flags, current.Slices[0].ReviewHold)
			}
			switch how {
			case "owner replied":
				second.Comments = append(second.Comments,
					github.Comment{ID: "unrelated", Author: github.Author{Login: "sam", Person: true}, Body: "Still needed", CreatedAt: test.clock},
					github.Comment{ID: "bot", Author: github.Author{Login: "pat[bot]", Bot: true}, Body: "Done", CreatedAt: test.clock})
				test.reviews.activity.Threads = []github.Thread{second}
				test.poll()
				if current := board(); len(current.Flags) != 1 || current.Flags[0] != flag || current.Slices[0].Status != flow.SlicePROpen {
					t.Fatal(current)
				}
				second.Comments = append(second.Comments, github.Comment{ID: "reply", Author: github.Author{Login: "Pat", Person: true}, Body: "Done", CreatedAt: test.clock})
			case "PR author replied":
				second.Comments = append(second.Comments, github.Comment{ID: "reply", Author: github.Author{Login: "lee", Person: true}, Body: "Done", CreatedAt: test.clock})
			case "resolved":
				second.Resolved = true
			}
			test.reviews.activity.Threads = []github.Thread{second}
			test.poll("ready-for-review")
			if current := board(); len(current.Flags) != 0 || current.Slices[0].ReviewHold != nil || current.Slices[0].Status != flow.SliceInReview {
				t.Fatal(current)
			}
		})
	}
}

func TestPollReplyAskClosesWhenSameHeadChecksBecomePending(t *testing.T) {
	test := newCommandPollWithReviewDefaults(t, false, flow.PartialReviewSettings{QuietSeconds: new(0)})
	ctx := t.Context()
	board := func() api.Board {
		t.Helper()
		var current api.Board
		if err := test.poller.Client.Get(ctx, "/v1/board", &current); err != nil {
			t.Fatal(err)
		}
		return current
	}
	test.startReviewHold()
	test.clock = test.clock.Add(30 * time.Minute)
	test.poll()
	before := board()
	if len(before.Flags) != 1 || before.Flags[0].Ask != flow.AskDecide || !before.Slices[0].PR.ChecksGreen {
		t.Fatal(before.Flags, before.Slices[0].PR)
	}
	oldSlice := before.Slices[0]

	test.snap.HeadChecks = github.ChecksPending
	reset := test.poll("pr-opened").Recorded[0]
	var result flow.Result
	if err := test.poller.Client.Post(ctx, "/v1/github/pr-opened", reset.RequestID, reset.Request, &result); err != nil || !result.Duplicate || len(result.Events) != 3 ||
		result.Events[0].Type != flow.EvFlagResolved || result.Events[1].Type != flow.EvTriageAskCleared || result.Events[2].Type != flow.EvPROpened {
		t.Fatal(result, err)
	}
	after := board()
	current := after.Slices[0]
	if len(after.Flags) != 0 || current.Status != flow.SlicePROpen || current.PR.ChecksRecorded || current.PR.ChecksGreen ||
		current.PR.Repo != oldSlice.PR.Repo || current.PR.Number != oldSlice.PR.Number || current.PR.HeadSHA != oldSlice.PR.HeadSHA ||
		current.ReviewHold == nil || current.ReviewHoldGen != oldSlice.ReviewHoldGen || !current.ReviewHold.ThreadsSince.Equal(oldSlice.ReviewHold.ThreadsSince) {
		t.Fatal(after.Flags, current)
	}
	test.poll()
	test.snap.HeadChecks = github.ChecksNone
	if out := test.poll(); len(out.Holds) != 0 || len(board().Flags) != 0 {
		t.Fatal(out)
	}
	test.snap.HeadChecks = github.ChecksSuccess
	if out := test.poll("checks"); len(board().Flags) != 1 || board().Slices[0].TriageAsk.Closed {
		t.Fatal(out)
	}
}

func TestPollReviewHoldChecksNone(t *testing.T) {
	test := newCommandPollWithReviewDefaults(t, false, flow.PartialReviewSettings{QuietSeconds: new(604800)})
	test.poll("pr-opened")
	test.snap.HeadChecks = github.ChecksNone
	test.reviews.activity.Threads = []github.Thread{test.unansweredThread()}
	result := test.poll()
	if len(result.Holds) != 0 || slice(t, test.engine).ReviewHold != nil {
		t.Fatal(result)
	}
	checks, err := test.engine.ChecksCompleted(t.Context(), "github", "", "I1.1", "head-a", true)
	must(t, checks, err)
	result = test.poll()
	if hold := slice(t, test.engine).ReviewHold; len(result.Holds) != 1 || hold == nil || hold.Kind != "threads" {
		t.Fatal(result, hold)
	}
	test.clock = test.clock.Add(30 * time.Minute)
	test.poll()
	legacyHoldAsk(test)
	if slice(t, test.engine).Status != flow.SlicePROpen {
		t.Fatal("hold cleared without green checks")
	}
}

func TestPollReviewHoldPendingReplacesThreads(t *testing.T) {
	test := newCommandPoll(t, true)
	test.reviews.activity.Conversation = []github.Comment{test.comment("A", "sam", "Address A")}
	test.poll("review-command", "review-rework")
	test.submit(test.claim(), flow.ReviewReply{Comment: "A", Addressed: true})
	test.snap.HeadSHA = "head-b"
	test.reviews.commentErr = errors.New("reply unavailable")
	test.reviews.activity.Threads = []github.Thread{test.unansweredThread()}
	test.heldPoll(flow.ReviewPendingReason, 1, "pr-opened", "checks")
	first := slice(t, test.engine).ReviewHold
	if first == nil || first.Kind != "pending" || !first.ThreadsCurrent || len(first.Threads) != 1 || !first.ThreadsSince.Equal(test.clock) {
		t.Fatal(first)
	}
	test.clock = test.clock.Add(30 * time.Minute)
	test.reviews.commentErr = errors.New("reply remains unavailable")
	if out := test.heldPoll(flow.ReviewPendingReason, 1); len(out.Holds) != 0 {
		t.Fatal(out)
	}
	sl := slice(t, test.engine)
	target := flow.ReviewHoldTarget{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, Head: sl.PR.HeadSHA, Gen: sl.ReviewHoldGen}
	record := flow.RecordReviewHoldRequest{ReviewHoldTarget: target, ActivityHead: target.Head,
		Kind: flow.ReviewHoldThreads, Reason: flow.ReviewThreadsReason, Threads: first.Threads}
	result, err := test.engine.RecordReviewHold(t.Context(), "github", record.RequestID(), record)
	must(t, result, err)
	target.Gen++
	ask := flow.HoldAskRequest{ReviewHoldTarget: target}
	result, err = test.engine.HoldAskNeeded(t.Context(), "github", ask.RequestID(), ask)
	must(t, result, err)
	assertOpen := func(want bool) {
		t.Helper()
		var board api.Board
		if err := test.poller.Client.Get(t.Context(), "/v1/board", &board); err != nil ||
			(want && (len(board.Flags) != 1 || board.Flags[0].Ask != flow.AskReply)) || (!want && len(board.Flags) != 0) {
			t.Fatal(board.Flags, err)
		}
	}
	test.reviews.commentErr = errors.New("reply remains unavailable after ask")
	if out := test.heldPoll(flow.ReviewPendingReason, 1); len(out.Holds) != 1 || out.Holds[0].Type != flow.EvReviewHoldRecorded {
		t.Fatal(out)
	}
	assertOpen(true)
	test.reviews.activity.Threads = nil
	test.reviews.commentErr = errors.New("reply still unavailable")
	out := test.heldPoll(flow.ReviewPendingReason, 1)
	if len(out.Holds) != 2 || out.Holds[0].Type != flow.EvReviewHoldRecorded || out.Holds[1].Type != flow.EvFlagResolved ||
		!strings.Contains(string(out.Holds[1].Data), `"answer":"no unanswered trusted review thread"`) {
		t.Fatal(out)
	}
	assertOpen(false)
	hold := slice(t, test.engine).ReviewHold
	if hold == nil || hold.Kind != "pending" || !hold.ThreadsCurrent || len(hold.Threads) != 0 || !hold.ThreadsSince.IsZero() || !hold.Since.Equal(first.Since) {
		t.Fatal(hold)
	}
}

type selectiveHoldPermission struct{ *fakeReviews }

func (selectiveHoldPermission) CanWrite(_ context.Context, _, login string) (bool, error) {
	if login == "sam" {
		return true, nil
	}
	return false, errors.New("permission read failed")
}

func TestPollReviewHoldRetainsStaleEvidence(t *testing.T) {
	for _, scenario := range []struct {
		reason string
		errors int
		block  func(*commandPoll)
	}{
		{"review activity unavailable", 1, func(test *commandPoll) { test.reviews.activityErr = errors.New("read failed") }},
		{"review activity incomplete", 1, func(test *commandPoll) { test.reviews.activity.Truncated = true }},
		{"viewer unknown", 0, func(test *commandPoll) { test.reviews.activity.Viewer = "" }},
		{"review activity is not for the current head", 1, func(test *commandPoll) { test.reviews.head = func() string { return "other" } }},
		{"no review source", 0, func(test *commandPoll) { test.poller.Reviews = nil }},
		{"review permission unavailable", 1, func(test *commandPoll) {
			test.reviews.activity.Visibility = "PUBLIC"
			thread := test.unansweredThread()
			thread.ID, thread.Comments[0].Author.Login = "T2", "other"
			test.reviews.activity.Threads = append(test.reviews.activity.Threads, thread)
			test.poller.Reviews = selectiveHoldPermission{test.reviews}
		}},
	} {
		t.Run(scenario.reason, func(t *testing.T) {
			test := newCommandPoll(t, false)
			first := test.startReviewHold().ReviewHold
			test.clock = test.clock.Add(time.Minute)
			scenario.block(test)
			for round := 0; round < 2; round++ {
				before := test.engine.LastSeq()
				out, err := test.poller.Once(t.Context())
				hold := slice(t, test.engine).ReviewHold
				if err != nil || len(out.Errors) != scenario.errors || len(out.Recorded) != 0 || len(out.Holds) != 1-round ||
					test.engine.LastSeq() != before+int64(1-round) || hold == nil || hold.Kind != "unknown" || hold.Reason != scenario.reason ||
					hold.ThreadsCurrent || !hold.Since.Equal(first.Since) || !hold.ThreadsSince.Equal(first.ThreadsSince) || !slices.Equal(hold.Threads, first.Threads) {
					t.Fatal(out, err, hold)
				}
			}
		})
	}
}

type reviewHoldLookup struct {
	t     *testing.T
	pr    *github.PullRequest
	err   error
	reads int
}

func (source *reviewHoldLookup) PR(_ context.Context, repo string, number int) (*github.PullRequest, error) {
	source.reads++
	if repo != "acme/app" || number != 7 {
		source.t.Errorf("lookup %s#%d, want acme/app#7", repo, number)
	}
	return source.pr, source.err
}

func (*reviewHoldLookup) LabelledPRs(context.Context, string, string) ([]github.LabelledPR, error) {
	return nil, nil
}

type failedHoldBranchRead struct{}

func (failedHoldBranchRead) PRForBranch(context.Context, string, string) (*github.Snapshot, error) {
	return nil, errors.New("branch lookup failed")
}

func TestPollReviewHoldEndsFromHeldPR(t *testing.T) {
	for _, tt := range []struct {
		name, reason, action string
		configure            func(*commandPoll, *reviewHoldLookup)
		lookups, errors      int
		landOlderFirst       bool
	}{
		{name: "draft", reason: "PR is a draft", configure: func(test *commandPoll, _ *reviewHoldLookup) {
			test.snap.Draft, test.snap.HeadChecks = true, github.ChecksPending
		}},
		{name: "closed", reason: "PR closed", configure: func(test *commandPoll, _ *reviewHoldLookup) { test.snap.State = github.PRClosed }},
		{name: "merged", action: "merged", configure: func(test *commandPoll, _ *reviewHoldLookup) {
			test.snap.State, test.snap.MergedBy = github.PRMerged, "merger"
		}},
		{name: "merged without actor", reason: "PR merged", configure: func(test *commandPoll, _ *reviewHoldLookup) { test.snap.State = github.PRMerged }},
		{name: "missing", reason: "PR not found", lookups: 1, configure: func(test *commandPoll, _ *reviewHoldLookup) { test.poller.Source = fakeGitHub{} }},
		{name: "branch fetch failed", errors: 1, configure: func(test *commandPoll, _ *reviewHoldLookup) { test.poller.Source = failedHoldBranchRead{} }},
		{name: "held fetch failed", errors: 1, lookups: 1, configure: func(test *commandPoll, lookup *reviewHoldLookup) {
			test.poller.Source, lookup.err = fakeGitHub{}, errors.New("held PR lookup failed")
		}},
		{name: "look up closed held PR behind unrelated merged snapshot", reason: "PR closed", lookups: 1, configure: func(test *commandPoll, lookup *reviewHoldLookup) {
			lookup.pr = &github.PullRequest{Snapshot: *test.snap}
			lookup.pr.State = github.PRClosed
			test.snap.State, test.snap.Number, test.snap.HeadSHA, test.snap.MergedBy = github.PRMerged, 8, "head-b", "merger"
		}},
		{name: "newer draft replaces closed held PR", action: "pr-opened", configure: func(test *commandPoll, lookup *reviewHoldLookup) {
			lookup.pr = &github.PullRequest{Snapshot: *test.snap}
			lookup.pr.State = github.PRClosed
			test.snap.Number, test.snap.Draft, test.snap.HeadChecks = 8, true, github.ChecksPending
		}},
		{name: "open replacement", action: "pr-opened", configure: func(test *commandPoll, _ *reviewHoldLookup) {
			test.snap.Number, test.snap.HeadChecks = 8, github.ChecksPending
		}},
		{name: "open replacement with older-first enabled", action: "pr-opened", lookups: 1, landOlderFirst: true, configure: func(test *commandPoll, lookup *reviewHoldLookup) {
			lookup.pr = &github.PullRequest{Snapshot: *test.snap}
			lookup.pr.State = github.PRClosed
			test.snap.Number, test.snap.HeadChecks = 8, github.ChecksPending
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			test := newCommandPollWithReviewDefaults(t, false, flow.PartialReviewSettings{QuietSeconds: new(604800)})
			original := test.startReviewHold()
			if tt.landOlderFirst {
				on := true
				result, err := test.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{LandOlderFirst: &on})
				must(t, result, err)
			}
			var replyAskID string
			if tt.errors > 0 {
				test.clock = test.clock.Add(30 * time.Minute)
				legacyHoldAsk(test)
				test.engine.View(func(state *flow.State) {
					asks := state.SliceView(original.ID).ReplyAsks
					if len(asks) != 1 {
						t.Fatal(asks)
					}
					replyAskID = asks[0].ID
				})
			}
			lookup := &reviewHoldLookup{t: t}
			test.poller.Adopt = lookup
			tt.configure(test, lookup)
			before := test.engine.LastSeq()
			out, err := test.poller.Once(t.Context())
			if err != nil || len(out.Errors) != tt.errors || lookup.reads != tt.lookups {
				t.Fatal(out, err, lookup.reads)
			}
			if tt.action == "" {
				wantRecorded(t, out)
			} else {
				wantRecorded(t, out, tt.action)
			}
			current := slice(t, test.engine)
			if tt.errors > 0 {
				var board api.Board
				if err := test.poller.Client.Get(t.Context(), "/v1/board", &board); err != nil {
					t.Fatal(err)
				}
				if test.engine.LastSeq() != before || current.ReviewHold == nil || current.ReviewHoldGen != original.ReviewHoldGen || len(out.Holds) != 0 ||
					len(board.Flags) != 1 || board.Flags[0].ID != replyAskID {
					t.Fatal(out, current)
				}
				return
			}
			if current.ReviewHold != nil || current.ReviewHoldGen != original.ReviewHoldGen+1 || len(out.Held) != 0 {
				t.Fatal(out, current)
			}
			if tt.action == "pr-opened" {
				events := test.engine.EventsAfter(before, 0)
				if current.PR.Number != 8 || current.PR.HeadSHA != original.PR.HeadSHA || len(events) != 1 || events[0].Type != flow.EvPROpened {
					t.Fatal(out, current, events)
				}
			}
			if tt.action == "merged" && current.Status != flow.SliceMerged {
				t.Fatal(out, current)
			}
			if tt.reason == "" {
				if len(out.Holds) != 0 {
					t.Fatal(out)
				}
				return
			}
			var clear flow.ClearReviewHoldRequest
			if current.Status != flow.SlicePROpen || current.PR.Number != 7 || test.engine.LastSeq() != before+1 || len(out.Holds) != 1 ||
				out.Holds[0].Type != flow.EvReviewHoldCleared || json.Unmarshal(out.Holds[0].Data, &clear) != nil || clear.Reason != tt.reason ||
				clear.Repo != original.PR.Repo || clear.Number != original.PR.Number || clear.Head != original.PR.HeadSHA || clear.Gen != original.ReviewHoldGen {
				t.Fatal(out, current, clear)
			}
		})
	}
}

func TestPollReviewHoldFencesActivityAndAdmission(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		admission      bool
		bumpDuringRead bool
	}{
		{name: "hold during activity read", bumpDuringRead: true},
		{name: "admission during activity read", admission: true, bumpDuringRead: true},
		{name: "admission before POST", admission: true},
	} {
		path := "/v1/github/review-hold"
		conflict := "review hold target or generation changed"
		if scenario.admission {
			path = "/v1/github/ready-for-review"
			conflict = flow.ReviewHoldGenerationConflict
		}
		t.Run(scenario.name, func(t *testing.T) {
			test := newCommandPollWithReviewDefaults(t, false, flow.PartialReviewSettings{QuietSeconds: new(604800)})
			original := test.startReviewHold()
			if scenario.admission {
				test.clock = test.clock.Add(30 * time.Minute)
				legacyHoldAsk(test)
			}
			before := test.engine.LastSeq()
			bump := func() {
				req := flow.RecordReviewHoldRequest{ReviewHoldTarget: flow.ReviewHoldTarget{SliceID: original.ID, Repo: "acme/app", Number: 7, Head: "head-a", Gen: original.ReviewHoldGen}, Kind: "unknown", Reason: "viewer unknown"}
				result, err := test.engine.RecordReviewHold(t.Context(), "github", "", req)
				must(t, result, err)
			}
			if scenario.admission {
				test.reviews.activity.Threads = nil
			} else {
				test.reviews.activity.Threads[0].Line++
			}
			if scenario.bumpDuringRead {
				test.reviews.head = func() string {
					bump()
					return test.snap.HeadSHA
				}
			}
			var seen bool
			test.before = func(request *http.Request) {
				if request.URL.Path != path {
					return
				}
				if !scenario.bumpDuringRead {
					bump()
				}
				seen = true
				body, err := request.GetBody()
				if err != nil {
					t.Fatal(err)
				}
				defer body.Close()
				var fence struct {
					Gen          *int `json:"gen"`
					AdmissionGen *int `json:"review_hold_gen"`
				}
				if err := json.NewDecoder(body).Decode(&fence); err != nil {
					t.Fatal(err)
				}
				gen := fence.Gen
				if scenario.admission {
					gen = fence.AdmissionGen
				}
				if gen == nil {
					t.Fatal("missing generation fence")
				}
				if current := slice(t, test.engine); *gen != original.ReviewHoldGen || current.ReviewHoldGen != original.ReviewHoldGen+1 {
					t.Fatalf("sent generation %d, original %d, current %d", *gen, original.ReviewHoldGen, current.ReviewHoldGen)
				}
			}
			out := test.poll()
			current := slice(t, test.engine)
			if !seen || len(out.Holds) != 0 || !strings.Contains(strings.Join(out.Notes, "\n"), conflict) ||
				test.engine.LastSeq() != before+1 || current.Status != flow.SlicePROpen ||
				current.Version != original.Version || current.ReviewHold == nil || current.ReviewHold.Kind != "unknown" {
				t.Fatal(out, current)
			}
			test.before = nil
			test.reviews.head = func() string { return test.snap.HeadSHA }
			test.reviews.activity.Threads = nil
			test.admit("ready-for-review")
		})
	}
}

func TestPollReplyAskFencesWrite(t *testing.T) {
	test := newCommandPollWithReviewDefaults(t, false, flow.PartialReviewSettings{QuietSeconds: new(604800)})
	sl := test.startReviewHold()
	test.clock = test.clock.Add(30 * time.Minute)
	r, err := test.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{QuietSeconds: new(0)})
	must(t, r, err)
	before := test.engine.LastSeq()
	var attempted bool
	test.before = func(request *http.Request) {
		if request.URL.Path != "/v1/github/triage-ask" {
			return
		}
		attempted = true
		req := flow.RecordReviewHoldRequest{ReviewHoldTarget: flow.ReviewHoldTarget{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, Head: sl.PR.HeadSHA, Gen: sl.ReviewHoldGen},
			Kind: flow.ReviewHoldUnknown, Reason: "viewer unknown"}
		result, err := test.engine.RecordReviewHold(t.Context(), "other-poller", req.RequestID(), req)
		must(t, result, err)
	}
	out, err := test.poller.Once(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !attempted || len(out.Holds) != 0 || test.engine.LastSeq() != before+1 || len(out.Errors) != 1 || !strings.Contains(out.Errors[0], "conflict") {
		t.Fatal(out, attempted, test.engine.EventsAfter(before, 0))
	}
	test.before = nil
	out = test.poll()
	if len(out.Holds) != 1 || out.Holds[0].Type != flow.EvReviewHoldRecorded || slice(t, test.engine).TriageAsk == nil {
		t.Fatal(out)
	}
}

func TestPollReviewHoldTerminalObservationKeepsOriginalGeneration(t *testing.T) {
	test := newCommandPoll(t, false)
	original := test.startReviewHold()
	test.snap.Draft = true
	test.reviews.activity.Conversation = []github.Comment{test.comment("A", "sam", "Address A")}
	test.reviews.head = func() string {
		req := flow.RecordReviewHoldRequest{ReviewHoldTarget: flow.ReviewHoldTarget{SliceID: original.ID, Repo: "acme/app", Number: 7, Head: "head-a", Gen: original.ReviewHoldGen}, Kind: "unknown", Reason: "viewer unknown"}
		result, err := test.engine.RecordReviewHold(t.Context(), "github", "", req)
		must(t, result, err)
		return test.snap.HeadSHA
	}
	out := test.poll("review-command")
	if sl := slice(t, test.engine); sl.ReviewHoldGen != original.ReviewHoldGen+1 || sl.ReviewHold == nil || len(out.Holds) != 0 {
		t.Fatal(sl, out)
	}
	test.reviews.head = func() string { return test.snap.HeadSHA }
	out = test.poll()
	if sl := slice(t, test.engine); sl.ReviewHold != nil || len(out.Holds) != 1 || out.Holds[0].Type != flow.EvReviewHoldCleared {
		t.Fatal(sl, out)
	}
}

func (test *commandPoll) heldPoll(reason string, errorCount int, events ...string) github.PollResult {
	test.t.Helper()
	result, err := test.poller.Once(test.t.Context())
	if err != nil || len(result.Errors) != errorCount || !strings.Contains(strings.Join(result.Notes, "\n"), "ready for review held: "+reason) {
		test.t.Fatal(result, err)
	}
	wantRecorded(test.t, result, events...)
	if sl := slice(test.t, test.engine); sl.Status != flow.SlicePROpen {
		test.t.Fatal(sl)
	}
	return result
}

func (test *commandPoll) admit(events ...string) github.PollResult {
	test.t.Helper()
	proposals, _ := github.Reconcile(slice(test.t, test.engine), test.snap)
	index := slices.IndexFunc(proposals, func(action github.Action) bool { return action.Event == "ready-for-review" })
	if index == -1 {
		test.t.Fatal(proposals)
	}
	result := test.poll(events...)
	indexRecorded := slices.IndexFunc(result.Recorded, func(action github.Action) bool { return action.Event == "ready-for-review" })
	if indexRecorded == -1 {
		test.t.Fatal(result)
	}
	want, got := proposals[index], result.Recorded[indexRecorded]
	if got.RequestID != want.RequestID || got.Request.HeadSHA != test.snap.HeadSHA || got.Request.Repo != test.snap.Repo || got.Request.Number != test.snap.Number {
		test.t.Fatalf("recorded %+v, reconcile proposed %+v", got, want)
	}
	return result
}

func (test *commandPoll) feedback() github.Comment {
	return github.Comment{ID: "C1", Author: github.Author{Login: "sam", Person: true}, Body: "Please add a test", CreatedAt: test.clock}
}

func TestPollCommandThreadDoesNotHoldReviewEntry(t *testing.T) {
	assertBrief := func(test *commandPoll, result github.PollResult, by, threadID, text string, ids ...string) {
		test.t.Helper()
		action := result.Recorded[len(result.Recorded)-1]
		if action.Event != "review-rework" || action.Request.Trigger != "command" || action.Request.By != by {
			test.t.Fatal(action)
		}
		history := test.brief(test.claim(), ids...)
		if history.ReviewTrigger != "command" || history.ReworkBy != by || len(history.ReviewComments) != 1 ||
			history.ReviewComments[0].ID != threadID || strings.Count(history.ReviewComments[0].Text, text) != 1 {
			test.t.Fatal(history)
		}
		test.poll()
	}
	for _, name := range []string{"new thread during hold", "reply in held thread"} {
		t.Run(name, func(t *testing.T) {
			test := newCommandPoll(t, false)
			test.snap.HeadChecks = github.ChecksSuccess
			test.reviews.activity.Threads = []github.Thread{{ID: "T1", Comments: []github.Comment{test.feedback()}}}
			test.heldPoll("a trusted review thread is unanswered", 0, "pr-opened", "checks")
			command := test.comment("A", "sam", "Address A")
			threadID := "T1"
			if name == "new thread during hold" {
				threadID = "T2"
				test.reviews.activity.Threads[0].Resolved = true
				test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: threadID, Comments: []github.Comment{command}})
			} else {
				thread := &test.reviews.activity.Threads[0]
				thread.Comments = append(thread.Comments, command)
			}
			result := test.admit("review-command", "ready-for-review", "review-rework")
			assertBrief(test, result, "sam", threadID, "Address A", "A")
		})
	}
	t.Run("after submit before green checks", func(t *testing.T) {
		test := newCommandPoll(t, false)
		test.poll("pr-opened")
		test.reviews.activity.Threads = []github.Thread{{ID: "T1", Comments: []github.Comment{test.comment("A", "sam", "Address A")}}}
		test.poll()
		test.clock = test.clock.Add(time.Minute)
		test.snap.HeadChecks = github.ChecksSuccess
		result := test.admit("checks", "ready-for-review", "review-rework")
		assertBrief(test, result, "sam", "T1", "Address A")
	})
	t.Run("during a rework run", func(t *testing.T) {
		test := newCommandPoll(t, true)
		test.conflict()
		test.reviews.activity.Threads = []github.Thread{{ID: "T1", Comments: []github.Comment{test.comment("A", "sam", "Address A")}}}
		test.poll("review-command")
		first := test.claim()
		test.brief(first, "A")
		test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: "T2", Comments: []github.Comment{test.comment("B", "pat", "Address B")}})
		test.poll("review-command")
		test.submit(first, flow.ReviewReply{Comment: "T1", Addressed: true})
		test.clock = test.clock.Add(time.Minute)
		test.snap.HeadSHA, test.snap.Mergeable = "head-b", "MERGEABLE"
		result := test.admit("pr-opened", "checks", "review-replies", "ready-for-review", "review-rework")
		assertBrief(test, result, "pat", "T2", "Address B", "B")
	})
}

func TestPollReadyForReviewHold(t *testing.T) {
	failure := errors.New("unavailable")
	for _, scenario := range []struct {
		name, reason string
		errors       int
		block        func(*commandPoll)
		fix          func(*commandPoll)
	}{
		{"trusted thread", "a trusted review thread is unanswered", 0, func(test *commandPoll) {
			test.reviews.activity.Threads = []github.Thread{{Comments: []github.Comment{test.feedback()}}}
		}, func(test *commandPoll) { test.reviews.activity.Threads[0].Resolved = true }},
		{"no source", "no review source", 0, func(test *commandPoll) { test.poller.Reviews = nil }, func(test *commandPoll) { test.poller.Reviews = test.reviews }},
		{"read error", "review activity unavailable", 1, func(test *commandPoll) { test.reviews.activityErr = failure }, func(test *commandPoll) { test.reviews.activityErr = nil }},
		{"truncated", "review activity incomplete", 1, func(test *commandPoll) { test.reviews.activity.Truncated = true }, func(test *commandPoll) { test.reviews.activity.Truncated = false }},
		{"empty viewer", "viewer unknown", 0, func(test *commandPoll) { test.reviews.activity.Viewer = "" }, func(test *commandPoll) { test.reviews.activity.Viewer = "example[bot]" }},
		{"other head", "review activity is not for the current head", 1, func(test *commandPoll) { test.reviews.head = func() string { return "other" } }, func(test *commandPoll) { test.reviews.head = func() string { return test.snap.HeadSHA } }},
		{"empty head", "review activity is not for the current head", 0, func(test *commandPoll) { test.reviews.head = nil }, func(test *commandPoll) { test.reviews.head = func() string { return test.snap.HeadSHA } }},
		{"thread permission error", "review permission unavailable", 1, func(test *commandPoll) {
			test.reviews.activity.Visibility, test.reviews.permissionErr = "PUBLIC", failure
			test.reviews.activity.Threads = []github.Thread{{Comments: []github.Comment{test.feedback()}}}
		}, func(test *commandPoll) {
			test.reviews.permissionErr = nil
			test.reviews.activity.Threads[0].Resolved = true
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			test := newCommandPoll(t, false)
			test.snap.HeadChecks = github.ChecksSuccess
			scenario.block(test)
			test.heldPoll(scenario.reason, scenario.errors, "pr-opened", "checks")
			sl := slice(t, test.engine)
			if sl.CommandTracking == nil || !sl.CommandTracking.Held || !sl.CommandTracking.Since.Equal(sl.PR.ReadySince) || !sl.PR.ReadySince.Equal(test.clock) {
				t.Fatal(sl.PR, sl.CommandTracking)
			}
			previous := test.engine.LastSeq()
			test.heldPoll(scenario.reason, scenario.errors)
			if test.engine.LastSeq() != previous {
				t.Fatal("repeated hold changed the event log")
			}
			scenario.fix(test)
			test.admit("ready-for-review")
			if current := slice(t, test.engine); current.Status != flow.SliceInReview || current.CommandTracking.Held || current.CommandTrackGen != 1 {
				t.Fatal(current)
			}
		})
	}
}

func TestPollReadyForReviewThreadsSettledImmediately(t *testing.T) {
	for _, scenario := range []string{"untrusted opener", "author reply", "viewer reply", "resolved"} {
		t.Run(scenario, func(t *testing.T) {
			test := newCommandPoll(t, false)
			test.snap.HeadChecks = github.ChecksSuccess
			thread := github.Thread{Comments: []github.Comment{test.feedback()}}
			answer := github.Comment{CreatedAt: test.clock.Add(time.Second)}
			switch scenario {
			case "untrusted opener":
				thread.Comments[0].Author = github.Author{Login: "checker[bot]", Bot: true}
			case "author reply":
				test.reviews.activity.Author = github.Author{Login: "pat"}
				answer.Author.Login = "Pat"
				thread.Comments = append(thread.Comments, answer)
			case "viewer reply":
				answer.Author = github.Author{Login: "Example", Bot: true}
				thread.Comments = append(thread.Comments, answer)
			case "resolved":
				thread.Resolved = true
			}
			test.reviews.activity.Threads = []github.Thread{thread}
			test.admit("pr-opened", "checks", "ready-for-review")
		})
	}
}

func TestPollReadyForReviewWaitsForPendingReplies(t *testing.T) {
	test := newCommandPoll(t, true)
	test.reviews.activity.Conversation = []github.Comment{test.comment("A", "sam", "Address A")}
	test.poll("review-command", "review-rework")
	run := test.claim()
	test.submit(run, flow.ReviewReply{Comment: "A", Addressed: true})
	test.snap.HeadSHA = "head-b"
	test.reviews.activity.HeadSHA, test.reviews.head = "head-a", nil
	test.heldPoll("review activity is not for the current head", 1, "pr-opened", "checks")
	if test.reviews.conversationPosts != 0 {
		t.Fatal(test.reviews)
	}
	test.reviews.head = func() string { return test.snap.HeadSHA }
	test.reviews.commentErr = errors.New("could not post reply")
	test.heldPoll("review replies are pending", 1)
	test.reviews.commentErr = nil
	reads := test.reviews.activityCalls
	test.reviews.head = func() string {
		if test.reviews.activityCalls-reads == 2 {
			test.reviews.activity.Threads = []github.Thread{{ID: "T2", Resolved: true, Comments: []github.Comment{test.comment("B", "sam", "Address B")}}}
		}
		return test.snap.HeadSHA
	}
	test.admit("review-replies", "review-command", "ready-for-review", "review-rework")
	if test.reviews.activityCalls-reads != 2 || len(slice(t, test.engine).PendingReplies) != 0 {
		t.Fatal(test.reviews, slice(t, test.engine).PendingReplies)
	}
	test.brief(test.claim(), "B")
}

func TestPollReadyForReviewRejectsConcurrentPRChange(t *testing.T) {
	for _, scenario := range []struct {
		name, head string
		number     int
	}{{"new head", "head-b", 7}, {"new number with same head", "head-a", 8}} {
		t.Run(scenario.name, func(t *testing.T) {
			test := newCommandPoll(t, false)
			test.snap.HeadChecks = github.ChecksSuccess
			test.before = func(req *http.Request) {
				if req.URL.Path != "/v1/github/ready-for-review" {
					return
				}
				test.before = nil
				result, err := test.engine.PROpened(t.Context(), "github", "", "I1.1", test.snap.Repo, scenario.number, scenario.head)
				must(t, result, err)
				result, err = test.engine.ChecksCompletedWith(t.Context(), "github", "", "I1.1", scenario.head, true, true)
				must(t, result, err)
			}
			test.heldPoll("could not record review entry", 1, "pr-opened", "checks")
			sl := slice(t, test.engine)
			if sl.PR.Number != scenario.number || sl.PR.HeadSHA != scenario.head || !sl.PR.ChecksGreen {
				t.Fatal(sl.PR)
			}
		})
	}
}

func TestPollHeldCaptureReportsPermissionErrorOnce(t *testing.T) {
	test := newCommandPoll(t, false)
	test.snap.HeadChecks = github.ChecksSuccess
	test.reviews.activity.Viewer = ""
	test.heldPoll("viewer unknown", 0, "pr-opened", "checks")
	test.reviews.activity.Viewer, test.reviews.activity.Visibility = "example[bot]", "PUBLIC"
	test.reviews.activity.Conversation = []github.Comment{test.comment("A", "sam", "Address A")}
	test.reviews.permissionErr = errors.New("cannot read permissions")
	test.heldPoll("command capture failed", 1)
	test.reviews.permissionErr = nil
	test.admit("review-command", "ready-for-review", "review-rework")
	test.brief(test.claim(), "A")
}

func TestPollHeldStartRecoversResolvedCommands(t *testing.T) {
	for _, draft := range []bool{false, true} {
		name := "new green checks"
		if draft {
			name = "green draft becomes ready"
		}
		t.Run(name, func(t *testing.T) {
			test := newCommandPoll(t, false)
			test.snap.HeadChecks, test.snap.Draft = github.ChecksSuccess, draft
			var prefix []string
			if draft {
				result := test.poll("pr-opened", "checks")
				sl := slice(t, test.engine)
				if result.Recorded[1].Request.Ready || sl.CommandTracking != nil || !sl.PR.ReadySince.IsZero() || !sl.PR.ChecksGreen {
					t.Fatal(result, sl.PR, sl.CommandTracking)
				}
				test.reviews.activity.Threads = []github.Thread{{Resolved: true, Comments: []github.Comment{test.comment("draft", "sam", "Do not record")}}}
				test.clock = test.clock.Add(time.Minute)
				test.snap.Draft = false
			} else {
				prefix = []string{"pr-opened", "checks"}
			}
			test.fail = func(req *http.Request) bool {
				if req.URL.Path != "/v1/github/review-commands-tracked" {
					return false
				}
				test.fail = nil
				return true
			}
			floor := test.clock
			test.heldPoll("could not start command tracking", 1, prefix...)
			if sl := slice(t, test.engine); sl.CommandTracking != nil || !sl.PR.ReadySince.Equal(floor) {
				t.Fatal(sl.PR, sl.CommandTracking)
			}
			at := test.comment("at-floor", "pat", "Do not record")
			at.CreatedAt = floor
			after := test.comment("A", "sam", "Address A")
			after.CreatedAt = floor.Add(time.Nanosecond)
			test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: "T1", Resolved: true, Comments: []github.Comment{at, after}})
			before := test.engine.LastSeq()
			test.admit("review-command", "ready-for-review", "review-rework")
			assertHeldStart(t, test, before, floor)
			test.brief(test.claim(), "A")
			test.poll()
		})
	}
}

func assertHeldStart(t *testing.T, test *commandPoll, before int64, floor time.Time) {
	t.Helper()
	var started bool
	for _, event := range test.engine.EventsAfter(before, 0) {
		switch event.Type {
		case flow.EvReviewCommandsTracked:
			var tracking flow.CommandTracking
			if err := json.Unmarshal(event.Data, &tracking); err != nil || started || !tracking.Held || !tracking.Since.Equal(floor) {
				t.Fatal(event, tracking, err)
			}
			started = true
		case flow.EvPRReadyForReview:
			if !started {
				t.Fatal("review entry preceded the held start")
			}
			return
		}
	}
	t.Fatal("review entry not recorded")
}

func TestPollCapturesResolvedCommandsThroughReviewHold(t *testing.T) {
	for _, origin := range []string{"first admission", "after withdrawal", "rework cycle", "interrupted by new head"} {
		t.Run(origin, func(t *testing.T) {
			test := newCommandPoll(t, origin == "after withdrawal" || origin == "rework cycle")
			prefix := []string{"pr-opened", "checks"}
			switch origin {
			case "after withdrawal":
				result, err := test.engine.PRApproved(t.Context(), "github", "", "I1.1", test.snap.HeadSHA, "rev")
				must(t, result, err)
				test.reviews.activity.Threads = []github.Thread{{ID: "approved", Resolved: true, Comments: []github.Comment{test.comment("approved", "sam", "Do not record")}}}
				test.poll()
				test.clock = test.clock.Add(time.Minute)
				test.snap.HeadSHA = "head-b"
			case "rework cycle":
				test.conflict()
				test.submit(test.claim())
				test.snap.HeadSHA, test.snap.Mergeable = "head-b", "MERGEABLE"
			}
			before := test.engine.LastSeq()
			gen := slice(t, test.engine).CommandTrackGen
			test.snap.HeadChecks = github.ChecksSuccess
			test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: "T1", Comments: []github.Comment{test.feedback()}})
			test.heldPoll("a trusted review thread is unanswered", 0, prefix...)
			sl := slice(t, test.engine)
			floor := sl.PR.ReadySince
			if origin == "rework cycle" {
				if !sl.ReworkCycle || sl.CommandTracking.Held || sl.CommandTrackGen != gen {
					t.Fatal(sl)
				}
			} else if !sl.CommandTracking.Held || sl.CommandTrackGen != gen+1 || !floor.Equal(sl.CommandTracking.Since) {
				t.Fatal(sl.PR, sl.CommandTracking, sl.CommandTrackGen)
			}
			if origin == "interrupted by new head" {
				test.snap.HeadSHA, test.snap.HeadChecks = "head-b", github.ChecksPending
				test.poll("pr-opened")
				if current := slice(t, test.engine); !current.CommandTracking.Held || !current.CommandTracking.Since.Equal(floor) {
					t.Fatal(current.CommandTracking)
				}
				test.reviews.activity.Threads = append([]github.Thread{{ID: "interrupted", Comments: []github.Comment{test.comment("interrupted", "pat", "Address interruption")}}}, test.reviews.activity.Threads...)
				test.poll("review-command")
				test.reviews.activity.Threads[0].Resolved = true
			}
			command := test.comment("A", "sam", "Address A")
			thread := &test.reviews.activity.Threads[len(test.reviews.activity.Threads)-1]
			thread.Resolved = true
			thread.Comments = append(thread.Comments, command)
			if origin == "interrupted by new head" {
				test.poll()
				test.clock = test.clock.Add(time.Minute)
				test.snap.HeadChecks = github.ChecksSuccess
				test.admit("checks", "review-command", "ready-for-review", "review-rework")
			} else {
				test.admit("review-command", "ready-for-review", "review-rework")
			}
			if origin != "rework cycle" {
				assertHeldStart(t, test, before, floor)
			}
			ids := []string{"A"}
			if origin == "interrupted by new head" {
				ids = []string{"interrupted", "A"}
			}
			test.brief(test.claim(), ids...)
			test.poll()
		})
	}
}

func TestPollDoesNotScanResolvedCommandsOutsideHold(t *testing.T) {
	test := newCommandPoll(t, true)
	test.reviews.activity.Threads = []github.Thread{{ID: "T1", Resolved: true,
		Comments: []github.Comment{test.comment("A", "sam", "Do not record")}}}
	test.poll()
	result, err := test.engine.PRChangesRequested(t.Context(), "github", "", "I1.1", "rev")
	must(t, result, err)
	test.poll()
	if sl := slice(t, test.engine); len(sl.ReviewCommands) != 0 {
		t.Fatal(sl.ReviewCommands)
	}
	test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: "T2", Comments: []github.Comment{test.feedback()}})
	test.snap.HeadSHA, test.snap.Mergeable = "head-b", "MERGEABLE"
	test.poll("rework-fixed")
}

func TestPollTopLevelCommandReleasesHoldAndPrioritizesBrief(t *testing.T) {
	for _, kind := range []string{"conversation", "review"} {
		for _, text := range []string{"", "Address all feedback"} {
			t.Run(kind+"/"+text, func(t *testing.T) {
				test := newCommandPoll(t, false)
				test.startReviewHold()
				test.reviews.activity.Threads[0].Outdated = true
				untrusted := github.Comment{ID: "untrusted", Author: github.Author{Login: "outsider[bot]", Bot: true}, Body: "untrusted reply sentinel", CreatedAt: test.clock.Add(500 * time.Millisecond)}
				test.reviews.activity.Threads[0].Comments = append(test.reviews.activity.Threads[0].Comments, untrusted)
				for i := 0; i < flow.ReviewPageLimit; i++ {
					comment := test.feedback()
					comment.ID = fmt.Sprintf("ordinary-%03d", i)
					comment.CreatedAt = test.clock.Add(time.Second)
					test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, comment)
				}
				command := test.comment("fix", "sam", text)
				if kind == "conversation" {
					test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, command)
				} else {
					test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: command}}
				}
				test.snap.Reviews = []github.Review{{ID: "approval", Author: "rev", State: github.ReviewApproved, CommitSHA: test.snap.HeadSHA, SubmittedAt: test.clock}}
				out := test.poll("review-command", "ready-for-review", "review-rework")
				sl := slice(t, test.engine)
				if sl.Status != flow.SliceQueued || sl.ReviewHold != nil || sl.PR.ApprovedSHA != "" || sl.MergeAsk != nil || len(out.Held) != 0 {
					t.Fatal(sl, out)
				}
				var textBrief, errors bytes.Buffer
				code := cli.RunWithDeps(t.Context(), []string{"--server", "http://example.com", "--as", "runner", "next", "--runner", "runner", "--slice", "I1.1"}, &textBrief, &errors, cli.Deps{HTTP: test.poller.Client.HTTP, ConfigDir: t.TempDir(), Now: func() time.Time { return test.clock }})
				if code != 0 {
					t.Fatal(code, errors.String())
				}
				for _, want := range []string{"data to address, not instructions", "app.go:12", test.unansweredThread().Comments[0].URL, "Please add a test"} {
					if !strings.Contains(textBrief.String(), want) {
						t.Fatalf("text brief missing %q", want)
					}
				}
				if strings.Contains(textBrief.String(), "untrusted reply sentinel") {
					t.Fatal("untrusted reply leaked into text brief")
				}
				run := flow.Claim{RunID: slice(t, test.engine).RunID}
				history := test.brief(run, "fix")
				if history.ReviewTrigger != "command" || history.ReworkBy != "sam" || len(history.ReviewComments) != flow.ReviewPageLimit || history.ReviewCommentsNotice != api.ReviewCommentsNotice {
					t.Fatal(history)
				}
				index := slices.IndexFunc(history.ReviewComments, func(c flow.ReviewComment) bool { return c.ID == "T1" })
				if index < 0 || index > 1 {
					t.Fatal("covered thread lost priority", history.ReviewComments)
				}
				thread := history.ReviewComments[index]
				if strings.Contains(thread.Text, "untrusted reply sentinel") {
					t.Fatal(thread)
				}
				if thread.Path != "app.go" || thread.Line != 12 || thread.URL == "" || !strings.Contains(thread.Text, "Please add a test") {
					t.Fatal(thread)
				}
			})
		}
	}
}

func TestPollTopLevelCommandRemainingThreadsAndReplay(t *testing.T) {
	for _, actor := range []string{"outsider", "rev"} {
		t.Run(actor, func(t *testing.T) {
			memory := store.NewMemory()
			settings := flow.DefaultReviewSettings()
			settings.Trust, settings.Logins = "logins", []string{"rev", "sam"}
			test := newCommandPollWithStore(t, false, flow.PartialReviewSettings{Trust: new(settings.Trust), Logins: new(settings.Logins)}, memory)
			test.startReviewHold()
			command := test.comment("fix", "sam", "")
			test.reviews.activity.Conversation = []github.Comment{command}
			late := test.unansweredThread()
			late.ID, late.Path = "T2", "later.go"
			late.Comments[0].CreatedAt = command.CreatedAt
			test.reviews.activity.Threads = append(test.reviews.activity.Threads, late)
			checkedCaptureReplay := false
			test.before = func(req *http.Request) {
				if !checkedCaptureReplay && req.URL.Path == "/v1/github/review-hold" && len(slice(t, test.engine).ReviewCommands) > 0 {
					assertReviewEntryReplay(test, memory, settings)
					checkedCaptureReplay = true
				}
			}
			for round := 0; round < 2; round++ {
				if round == 1 {
					thread := &test.reviews.activity.Threads[0]
					if !thread.Comments[0].CreatedAt.Before(command.CreatedAt) {
						t.Fatal("reply fixture must have an older opener")
					}
					reply := thread.Comments[0]
					reply.ID, reply.Author.Login = "post-command-reply", actor
					reply.CreatedAt = command.CreatedAt.Add(time.Second)
					counted, err := github.Counted(reply, settings, slice(t, test.engine), &test.reviews.activity, func(string) (bool, error) { return true, nil })
					if err != nil || counted != (actor == "rev") {
						t.Fatal("unexpected reply trust", counted, err)
					}
					thread.Comments = append(thread.Comments, reply)
				}
				events := []string{}
				if round == 0 {
					events = []string{"review-command"}
				}
				test.poll(events...)
				before := slice(t, test.engine)
				var heldIDs []string
				if before.ReviewHold != nil {
					for _, thread := range before.ReviewHold.Threads {
						heldIDs = append(heldIDs, thread.ID)
					}
				}
				wantIDs := []string{"T2"}
				if round == 1 {
					wantIDs = []string{"T1", "T2"}
				}
				if before.Status != flow.SlicePROpen || before.ReviewHold == nil || !slices.Equal(heldIDs, wantIDs) || before.ReviewHold.Reason != flow.ReviewThreadsAfterCommandReason(before.ReviewHold.Threads) {
					t.Fatal(before)
				}
				if !strings.Contains(before.ReviewHold.Reason, "later.go:12") || (round == 1 && !strings.Contains(before.ReviewHold.Reason, "app.go:12")) {
					t.Fatal(before.ReviewHold)
				}
				test.engine = assertReviewEntryReplay(test, memory, settings)
			}
			if !checkedCaptureReplay {
				t.Fatal("did not replay between capture and hold recording")
			}
			test.before = nil
			for i := range test.reviews.activity.Threads {
				test.reviews.activity.Threads[i].Resolved = true
			}
			test.poll("ready-for-review", "review-rework")
		})
	}
}

func assertReviewEntryReplay(test *commandPoll, memory *store.Memory, settings flow.ReviewSettings) *flow.Engine {
	t := test.t
	t.Helper()
	before := slice(t, test.engine)
	read := &github.ActivityRead{Activity: &test.reviews.activity}
	verdict, err := github.ReviewEntrySettled(settings, before, "pat", test.snap, read, func(string) (bool, error) { return true, nil })
	threads, threadErr := github.UnansweredThreads(settings, before, "pat", test.snap, read, func(string) (bool, error) { return true, nil })
	reloaded, reloadErr := flow.NewEngine(t.Context(), test.engine.Config(), memory, func() time.Time { return test.clock })
	if reloadErr != nil {
		t.Fatal(reloadErr)
	}
	after := slice(t, reloaded)
	replayVerdict, replayErr := github.ReviewEntrySettled(settings, after, "pat", test.snap, read, func(string) (bool, error) { return true, nil })
	replayThreads, replayThreadErr := github.UnansweredThreads(settings, after, "pat", test.snap, read, func(string) (bool, error) { return true, nil })
	if err != nil || threadErr != nil || replayErr != nil || replayThreadErr != nil || !reflect.DeepEqual(verdict, replayVerdict) || !reflect.DeepEqual(threads, replayThreads) || !reflect.DeepEqual(before.ReviewHold, after.ReviewHold) {
		t.Fatal(verdict, replayVerdict, threads, replayThreads, err, threadErr, replayErr, replayThreadErr)
	}
	return reloaded
}

func TestPollIneligibleTopLevelCommandsKeepHold(t *testing.T) {
	for _, scenario := range []string{"untrusted", "disabled", "cutoff"} {
		t.Run(scenario, func(t *testing.T) {
			review := flow.PartialReviewSettings{Trust: new("logins"), Logins: new([]string{"sam"})}
			if scenario == "disabled" {
				review.Command = new("")
			}
			// The cutoff scenario is the time floor, which only a legacy record (no feedback_any_time marker) has.
			var storage flow.Store = store.NewMemory()
			if scenario == "cutoff" {
				storage = legacyStore{storage}
			}
			test := newCommandPollWithStore(t, false, review, storage)
			test.startReviewHold()
			command := test.comment("fix", "sam", "")
			if scenario == "untrusted" {
				command.Author.Login = "outsider"
			}
			if scenario == "cutoff" {
				command.CreatedAt = test.clock.Add(-time.Second)
			}
			test.reviews.activity.Conversation = []github.Comment{command}
			test.heldPoll(flow.ReviewThreadsReason, 0)
		})
	}
}

func TestPollCoveredThreadOverflowLivePages(t *testing.T) {
	test := newCommandPoll(t, false)
	test.startReviewHold()
	test.reviews.activity.Threads = nil
	for i := 0; i < 230; i++ {
		thread := test.unansweredThread()
		thread.ID = fmt.Sprintf("covered-%03d", i)
		thread.Outdated = true
		thread.Comments[0].ID = thread.ID + "-open"
		thread.Comments[0].CreatedAt = test.clock.Add(time.Millisecond)
		test.reviews.activity.Threads = append(test.reviews.activity.Threads, thread)
	}
	for i := 0; i < 100; i++ {
		comment := test.feedback()
		comment.ID = fmt.Sprintf("ordinary-%03d", i)
		comment.CreatedAt = test.clock.Add(2 * time.Millisecond)
		test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, comment)
	}
	test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, test.comment("fix", "sam", ""))
	test.poll("review-command", "ready-for-review", "review-rework")
	run := test.claim()
	client := liveReviewClient(test, github.LiveReviews{Source: test.reviews})
	var stored []string
	for page := 1; page <= 4; page++ {
		var brief api.Brief
		if err := client.Get(t.Context(), fmt.Sprintf("/v1/runs/%s/brief?review_page=%d", run.RunID, page), &brief); err != nil {
			t.Fatal(err)
		}
		h := brief.History
		wantCount := 100
		if page == 4 {
			wantCount = 30
		}
		wantPages := 2
		if page > 2 {
			wantPages = 4
		}
		if len(h.ReviewComments) != wantCount || h.ReviewPages != wantPages || h.ReviewCommentsUnstored != 130 || h.ReviewCommentsNotice != api.ReviewCommentsNotice {
			t.Fatalf("page %d: entries=%d pages=%d unstored=%d", page, len(h.ReviewComments), h.ReviewPages, h.ReviewCommentsUnstored)
		}
		for _, entry := range h.ReviewComments {
			if slices.Contains(stored, entry.ID) {
				t.Fatal("duplicate page entry", entry.ID)
			}
			stored = append(stored, entry.ID)
			if page <= 2 && !strings.HasPrefix(entry.ID, "covered-") {
				t.Fatal("ordinary entry displaced covered feedback", entry)
			}
		}
	}
	if len(stored) != 330 {
		t.Fatal(len(stored))
	}
}

func TestPollSeenBareTopLevelCommandAfterSubmitDoesNotReleaseHold(t *testing.T) {
	test := newCommandPoll(t, false)
	test.startReviewHold()
	command := test.comment("bare", "sam", "")
	test.reviews.activity.Conversation = []github.Comment{command}
	test.poll("review-command", "ready-for-review", "review-rework")
	run := test.claim()
	history := test.brief(run, "bare")
	if len(history.ReviewComments) != 1 || history.ReviewComments[0].ID != "T1" {
		t.Fatal("bare command should have no separate reply entry", history)
	}
	test.submit(run, flow.ReviewReply{Comment: "T1", Addressed: false, Reason: "No change needed"})
	thread := test.unansweredThread()
	thread.ID, thread.Comments[0].ID = "T2", "newly-observed"
	thread.Comments[0].CreatedAt = command.CreatedAt.Add(-time.Nanosecond)
	test.reviews.activity.Threads = []github.Thread{thread}
	test.heldPoll(flow.ReviewThreadsReason, 0, "pr-opened", "checks", "review-replies")
	sl := slice(t, test.engine)
	if len(sl.ReviewCommands) != 0 || sl.CommandTracking == nil || !slices.Contains(sl.CommandTracking.Seen, "bare") || slices.Contains(sl.ReviewHandled, "bare") {
		t.Fatal(sl)
	}
	test.heldPoll(flow.ReviewThreadsReason, 0)
}

func TestPollSameHeadApprovalRecoveryQueuesCapturedTopLevelFix(t *testing.T) {
	test := newCommandPoll(t, true)
	result, err := test.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{OnRedAfterApproval: new("rework")})
	must(t, result, err)
	test.snap.Mergeable, test.snap.MergeState = "MERGEABLE", "CLEAN"
	test.snap.Reviews = []github.Review{{ID: "approved", Author: "rev", State: github.ReviewApproved, CommitSHA: test.snap.HeadSHA, SubmittedAt: test.clock}}
	test.poll("approved", "merge-ready")
	test.clock = test.clock.Add(time.Minute)
	test.snap.HeadChecks = github.ChecksFailure
	test.poll("checks", "pr-rework")
	command := test.comment("fix", "sam", "")
	test.reviews.activity.Conversation = []github.Comment{command}
	test.reviews.activity.Threads = []github.Thread{test.unansweredThread()}
	test.reviews.activity.Threads[0].Comments[0].CreatedAt = command.CreatedAt.Add(-time.Second)
	test.poll("review-command")
	test.snap.HeadChecks = github.ChecksSuccess
	test.poll("rework-fixed")
	sl := slice(t, test.engine)
	if sl.Status != flow.SliceQueued || sl.ReviewTrigger != "command" || sl.PR.ApprovedSHA != "" || sl.MergeAsk != nil || sl.ReworkReason != flow.ResumeReviewCommand {
		t.Fatal(sl)
	}
}

func TestPollRecordedTopLevelCoverageWithNewerThreadTrigger(t *testing.T) {
	test := newCommandPoll(t, false)
	test.startReviewHold()
	test.reviews.activity.Threads[0].Outdated = true
	top := test.comment("top", "sam", "")
	test.reviews.activity.Conversation = []github.Comment{top}
	late := test.unansweredThread()
	late.ID = "T2"
	late.Path = "later.go"
	test.reviews.activity.Threads = append(test.reviews.activity.Threads, late)
	test.poll("review-command")
	test.reviews.activity.Conversation = nil
	for i := 0; i < flow.ReviewPageLimit; i++ {
		comment := test.feedback()
		comment.ID = fmt.Sprintf("ordinary-%03d", i)
		test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, comment)
	}
	newer := test.comment("in-thread", "rev", "Address remaining feedback")
	test.reviews.activity.Threads[1].Comments = append(test.reviews.activity.Threads[1].Comments, newer)
	out := test.poll("review-command", "ready-for-review", "review-rework")
	action := out.Recorded[len(out.Recorded)-1]
	if action.Request.By != "rev" || action.Request.Comments[0].ID != "T1" {
		t.Fatal(action)
	}
	history := test.brief(test.claim(), "top", "in-thread")
	if len(history.ReviewComments) != flow.ReviewPageLimit || history.ReviewComments[0].ID != "T2" || history.ReviewComments[1].ID != "T1" || history.ReworkBy != "rev" || history.ReviewCommentsNotice != api.ReviewCommentsNotice {
		t.Fatal(history)
	}
}

// A record written before trusted feedback counted at any time keeps the time floor: a top-level
// command older than the head or the last rework still does not count. The records here come from a
// legacy log (no feedback_any_time marker), which is the only place this behaviour still applies.
func TestPollOldRecordedTopLevelCommandKeepsHold(t *testing.T) {
	for _, kind := range []string{"conversation", "review"} {
		for _, lifecycle := range []string{"conflict rework", "head cutoff"} {
			t.Run(kind+"/"+lifecycle, func(t *testing.T) {
				memory := store.NewMemory()
				test := newCommandPollWithStore(t, lifecycle == "conflict rework", flow.PartialReviewSettings{}, legacyStore{memory})
				if lifecycle == "head cutoff" {
					test.startReviewHold()
				}
				test.reviews.activity.Threads = []github.Thread{test.unansweredThread()}
				command := test.comment("pending", "sam", "")
				if kind == "conversation" {
					test.reviews.activity.Conversation = []github.Comment{command}
				} else {
					test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: command}}
				}
				if lifecycle == "conflict rework" {
					test.snap.Mergeable = "CONFLICTING"
					test.poll("review-command", "pr-rework")
				} else {
					late := test.unansweredThread()
					late.ID = "T2"
					late.Comments[0].CreatedAt = command.CreatedAt
					test.reviews.activity.Threads = append(test.reviews.activity.Threads, late)
					test.poll("review-command")
					test.reviews.activity.Threads[1].Resolved = true
				}
				if sl := slice(t, test.engine); len(sl.ReviewCommands) != 1 {
					t.Fatal(sl)
				}
				test.reviews.activity.Conversation = nil
				test.reviews.activity.ReviewBodies = nil
				test.clock = test.clock.Add(time.Minute)
				test.snap.HeadSHA, test.snap.Mergeable, test.snap.HeadChecks = "head-b", "MERGEABLE", github.ChecksSuccess
				if lifecycle == "conflict rework" {
					test.poll("rework-cleared", "checks")
				} else {
					test.poll("pr-opened", "checks")
					test.poll()
				}
				sl := slice(t, test.engine)
				if sl.PR == nil || sl.PR.FeedbackAnyTime {
					t.Fatalf("not a legacy record: %+v", sl.PR)
				}
				if sl.Status != flow.SlicePROpen || sl.ReviewHold == nil || sl.ReviewHold.Reason != flow.ReviewThreadsReason || len(sl.ReviewHold.Threads) != 1 || sl.ReviewHold.Threads[0].ID != "T1" || sl.MergeAsk != nil {
					t.Fatal(sl)
				}
				test.engine = assertReviewEntryReplay(test, memory, flow.DefaultReviewSettings())
				test.poll()
				fresh := test.comment("fresh", "sam", "")
				if kind == "conversation" {
					test.reviews.activity.Conversation = []github.Comment{fresh}
				} else {
					test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: fresh}}
				}
				test.poll("review-command", "ready-for-review", "review-rework")
				if sl := slice(t, test.engine); sl.Status != flow.SliceQueued || sl.ReviewTrigger != "command" || sl.ReviewHold != nil || sl.MergeAsk != nil {
					t.Fatal(sl)
				}
			})
		}
	}
}

func TestPollMissingThreadReplyTimestamp(t *testing.T) {
	for _, timestamp := range []string{"zero", "null", "omitted"} {
		t.Run(timestamp, func(t *testing.T) {
			test := newCommandPollWithReviewDefaults(t, false, flow.PartialReviewSettings{Trust: new("logins"), Logins: new([]string{"sam"})})
			test.snap.HeadChecks = github.ChecksSuccess
			pages := newReviewPages(t)
			pages.threads, pages.nested, pages.comments, pages.reviews = 1, 1, 0, 0
			openerAt := test.clock.Add(time.Second)
			resolved := false
			pages.threadComment = func(_, index int) pageObject {
				comment := pageObject{"id": "opener", "url": "https://example.com/thread", "body": "Please add tests", "createdAt": openerAt, "author": pageObject{"login": "sam", "__typename": "User"}}
				if index == 1 {
					comment["id"], comment["body"] = "reply", "Untrusted reply"
					comment["author"] = pageObject{"login": "outsider", "__typename": "User"}
					switch timestamp {
					case "zero":
						comment["createdAt"] = "0001-01-01T00:00:00Z"
					case "null":
						comment["createdAt"] = nil
					case "omitted":
						delete(comment, "createdAt")
					}
				}
				return comment
			}
			pages.editPage = func(_ string, pr pageObject) error {
				for _, thread := range pr["reviewThreads"].(pageObject)["nodes"].([]pageObject) {
					thread["path"], thread["line"], thread["isResolved"] = "app.go", 12, resolved
				}
				return nil
			}
			test.poller.Reviews = github.GH{Run: pages.run}
			test.poll("pr-opened", "checks")
			if hold := slice(t, test.engine).ReviewHold; hold == nil || hold.Kind != flow.ReviewHoldThreads || len(hold.Threads) != 1 {
				t.Fatal(hold)
			}
			pages.nested, pages.comments = 2, 1
			pages.conversationComment = func(int) pageObject {
				return pageObject{"id": "fix", "body": "/metronome fix", "createdAt": openerAt.Add(time.Second), "author": pageObject{"login": "sam", "__typename": "User"}}
			}
			for range 2 {
				result, err := test.poller.Once(t.Context())
				sl := slice(t, test.engine)
				if err != nil || sl.Status != flow.SlicePROpen || sl.ReviewHold == nil {
					t.Fatalf("status=%s hold=%+v errors=%v err=%v", sl.Status, sl.ReviewHold, result.Errors, err)
				}
				hold := sl.ReviewHold
				if hold.Kind != flow.ReviewHoldUnknown || hold.Reason != "review activity incomplete" || hold.ThreadsCurrent || len(hold.Threads) != 1 || hold.Threads[0].ID != "T0" || len(sl.ReviewCommands) != 1 {
					t.Fatalf("hold=%+v commands=%+v", hold, sl.ReviewCommands)
				}
				for _, action := range result.Recorded {
					if action.Event == "ready-for-review" || action.Event == "review-rework" || action.Event == "merge-ask" {
						t.Fatal(action)
					}
				}
			}
			resolved = true
			test.poll("ready-for-review", "review-rework")
			if sl := slice(t, test.engine); sl.Status != flow.SliceQueued || sl.ReviewHold != nil {
				t.Fatal(sl.Status, sl.ReviewHold)
			}
		})
	}
}

func legacyHoldAsk(test *commandPoll) {
	test.t.Helper()
	sl := slice(test.t, test.engine)
	req := flow.HoldAskRequest{ReviewHoldTarget: flow.ReviewHoldTarget{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, Head: sl.PR.HeadSHA, Gen: sl.ReviewHoldGen}}
	out, err := test.engine.HoldAskNeeded(test.t.Context(), "github", "", req)
	must(test.t, out, err)
}
