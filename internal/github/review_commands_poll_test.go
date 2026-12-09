package github_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

type commandPoll struct {
	handler http.Handler
	t       *testing.T
	clock   time.Time
	engine  *flow.Engine
	reviews *fakeReviews
	poller  github.Poller
	snap    *github.Snapshot
	before  func(*http.Request)
	fail    func(*http.Request) bool
}

func (test *commandPoll) RoundTrip(request *http.Request) (*http.Response, error) {
	if test.before != nil {
		test.before(request)
	}
	if test.fail != nil && test.fail(request) {
		return (handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})}).RoundTrip(request)
	}
	handler := test.handler
	if handler == nil {
		handler = api.Handler(test.engine)
	}
	return (handlerTransport{handler}).RoundTrip(request)
}

func newCommandPoll(t *testing.T, ready bool) *commandPoll {
	t.Helper()
	return newCommandPollWithReviewDefaults(t, ready, flow.PartialReviewSettings{})
}

func newCommandPollWithReviewDefaults(t *testing.T, ready bool, review flow.PartialReviewSettings) *commandPoll {
	return newCommandPollWithStore(t, ready, review, store.NewMemory())
}

func newCommandPollWithStore(t *testing.T, ready bool, review flow.PartialReviewSettings, storage *store.Memory) *commandPoll {
	t.Helper()
	return newCommandPollWithStoreAndVerifier(t, ready, review, storage, deniedApprovalVerifier{})
}

func newCommandPollWithStoreAndVerifier(t *testing.T, ready bool, review flow.PartialReviewSettings, storage *store.Memory, verifier flow.ApprovalVerifier) *commandPoll {
	t.Helper()
	test := &commandPoll{t: t, clock: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)}
	now := func() time.Time { return test.clock }
	cfg := operatedConfig()
	cfg.ApprovalVerifier = verifier
	cfg.WorkstreamDefaults.Review = review
	test.engine = discoveryEngineWithStore(t, cfg, storage, now, flow.SliceSpec{Title: "Example", Repo: "acme/app", Approvers: []string{"rev"}})
	test.snap = &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head-a", State: github.PROpen, HeadChecks: github.ChecksPending}
	test.reviews = settledReviews(test.snap)
	test.reviews.now = now
	test.poller = github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: test}}, Source: fakeGitHub{"acme/app metronome/I1.1": test.snap}, Reviews: test.reviews, Now: now}
	if ready {
		test.snap.HeadChecks = github.ChecksSuccess
		test.poll("pr-opened", "checks", "ready-for-review")
	}
	return test
}

func (test *commandPoll) poll(events ...string) github.PollResult {
	test.t.Helper()
	result, err := test.poller.Once(test.t.Context())
	if err != nil || len(result.Errors) != 0 {
		test.t.Fatal(result, err)
	}
	wantRecorded(test.t, result, events...)
	return result
}

func (test *commandPoll) conflict() {
	test.t.Helper()
	test.clock = test.clock.Add(time.Minute)
	test.snap.Mergeable = "CONFLICTING"
	test.poll("pr-rework")
}

func (test *commandPoll) comment(id, author, text string) github.Comment {
	test.clock = test.clock.Add(time.Second)
	return github.Comment{ID: id, Author: github.Author{Login: author, Person: true}, Body: "/metronome fix\n" + text,
		URL: "https://example.com/" + id, CreatedAt: test.clock}
}

func (test *commandPoll) claim() flow.Claim {
	test.t.Helper()
	result, err := test.engine.Claim(test.t.Context(), "runner", "", "runner", "", "I1.1")
	must(test.t, result, err)
	claim, ok := flow.ClaimFrom(result)
	if !ok {
		test.t.Fatal(result)
	}
	result, err = test.engine.Claim(test.t.Context(), "other", "", "other", "", "I1.1")
	if flow.CodeOf(err) != flow.CodeNoWork && flow.CodeOf(err) != flow.CodeConflict || len(result.Events) != 0 {
		test.t.Fatalf("second claim: %+v, %v", result, err)
	}
	return claim
}

func (test *commandPoll) brief(run flow.Claim, want ...string) api.BriefHistory {
	test.t.Helper()
	var brief api.Brief
	if err := test.poller.Client.Get(test.t.Context(), "/v1/runs/"+run.RunID+"/brief", &brief); err != nil {
		test.t.Fatal(err)
	}
	if brief.History.ReviewCommands == nil {
		test.t.Fatalf("missing brief history: %+v", brief.History)
	}
	var ids []string
	for _, cmd := range brief.History.ReviewCommands {
		ids = append(ids, cmd.CommandID)
	}
	if !slices.Equal(ids, want) {
		test.t.Fatalf("brief %s commands %v, want %v", run.RunID, ids, want)
	}
	return brief.History
}

func (test *commandPoll) submit(claim flow.Claim, replies ...flow.ReviewReply) {
	test.t.Helper()
	test.clock = test.clock.Add(time.Minute)
	result, err := test.engine.Submit(test.t.Context(), "runner", "", claim.RunID, "metronome/I1.1", replies)
	must(test.t, result, err)
}

func TestPollRankedReviewOverflow(t *testing.T) {
	for _, scenario := range []struct {
		eligible int
		verdict  bool
		sameHead bool
	}{{150, false, false}, {150, false, true}, {350, false, false}, {350, true, false}} {
		t.Run(fmt.Sprintf("%d/verdict=%t/same-head=%t", scenario.eligible, scenario.verdict, scenario.sameHead), func(t *testing.T) {
			test := newCommandPoll(t, true)
			test.clock = test.clock.Add(time.Minute)
			entryID := func(rank int) string { return fmt.Sprintf("entry-%03d", rank) }
			for rank := 1; rank <= scenario.eligible; rank++ {
				id := entryID(rank)
				comment := github.Comment{ID: id, Author: github.Author{Login: "rev", Person: true},
					URL: "https://example.com/" + id, Body: "Review note", CreatedAt: test.clock.Add(-time.Duration(rank) * time.Millisecond)}
				if rank == 1 || rank == 101 {
					comment.Body = strings.Repeat("界", 3000)
				}
				if rank == 101 || rank == 102 {
					test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: id, Path: "app.go", Line: rank, Comments: []github.Comment{comment}})
				} else {
					test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, comment)
				}
			}
			pageOneEntries, event := 100, "review-rework"
			if scenario.verdict {
				pageOneEntries, event = 99, "changes-requested"
				test.snap.Reviews = []github.Review{{ID: "verdict", Author: "rev", State: github.ReviewChangesRequested, CommitSHA: test.snap.HeadSHA, SubmittedAt: test.clock}}
				test.reviews.activity.ReviewBodies = []github.ReviewBody{{State: github.ReviewChangesRequested, CommitSHA: test.snap.HeadSHA,
					Comment: github.Comment{ID: "verdict", Author: github.Author{Login: "rev", Person: true}, CreatedAt: test.clock, Body: "Request changes"}}}
			}
			test.clock = test.clock.Add(11 * time.Minute)
			result := test.poll(event)
			request := result.Recorded[len(result.Recorded)-1].Request
			omitted := scenario.eligible - pageOneEntries
			if len(request.Comments) != 100 || len(request.Overflow) != min(100, omitted) || request.OverflowOmitted != max(0, omitted-100) ||
				!strings.Contains(strings.Join(result.Notes, "\n"), fmt.Sprintf("%d additional review comments omitted", omitted)) {
				t.Fatalf("page one %d, page two %d, unstored %d, notes %v", len(request.Comments), len(request.Overflow), request.OverflowOmitted, result.Notes)
			}
			if scenario.verdict && request.Comments[99].ID != "verdict" {
				t.Fatal("verdict did not reserve the last slot")
			}
			for index, entry := range request.Overflow {
				if entry.ID != entryID(pageOneEntries+index+1) {
					t.Fatalf("wrong overflow ID at index %d: %s", index, entry.ID)
				}
			}
			truncated := request.Overflow[100-pageOneEntries].Text
			if utf8.RuneCountInString(truncated) != 1000 || !strings.HasSuffix(truncated, "[truncated]") || len(request.Comments[0].Text) <= len(truncated) || len(request.Comments[0].Text) > 8192 {
				t.Fatal("wrong truncation budget")
			}
			claim := test.claim()
			if brief := test.brief(claim); brief.ReviewPages != 2 || brief.ReviewCommentsOmitted != omitted || brief.ReviewCommentsUnstored != request.OverflowOmitted {
				t.Fatal("server did not retain overflow counts")
			}
			if scenario.eligible != 150 {
				return
			}
			threadID, conversationID := entryID(101), entryID(103)
			test.submit(claim, flow.ReviewReply{Comment: threadID, Addressed: true}, flow.ReviewReply{Comment: conversationID, Addressed: true})
			submitted := slice(t, test.engine)
			if submitted.ReviewOverflowPR != nil || len(submitted.ReviewOverflow) != 0 || submitted.ReviewOverflowOmitted != 0 {
				t.Fatal("submit did not clear slice overflow")
			}
			pending := submitted.PendingReplies[0]
			if len(pending.Comments) != 102 || pending.Comments[100] != (flow.ReviewComment{ID: threadID, Kind: "thread", URL: "https://example.com/" + threadID, Path: "app.go", Line: 101}) ||
				pending.Comments[101] != (flow.ReviewComment{ID: conversationID, Kind: "conversation", URL: "https://example.com/" + conversationID}) {
				t.Fatal("pending overflow replies did not preserve only addressing metadata")
			}
			if !scenario.sameHead {
				test.snap.HeadSHA = "head-b"
			}
			test.poll("pr-opened", "checks", "review-replies", "review-rework")
			if sl := slice(t, test.engine); sl.Status != flow.SliceQueued || sl.ReworkReason != flow.ResumeReviewTriage ||
				!slices.ContainsFunc(sl.ReviewComments, func(c flow.ReviewComment) bool { return c.ID == entryID(102) }) {
				t.Fatal("unreported overflow thread must remain eligible for triage", sl)
			}
			bodies := strings.Join(test.reviews.conversationBodies, "\n")
			if test.reviews.threadPosts != 1 || test.reviews.activity.Threads[1].Resolved ||
				!strings.Contains(bodies, " "+conversationID+" -->") || strings.Contains(bodies, " "+entryID(104)+" -->") || len(slice(t, test.engine).PendingReplies) != 0 {
				t.Fatal("poller did not post only the reported overflow replies")
			}
			if scenario.sameHead {
				if test.reviews.resolutions != 0 || test.reviews.activity.Threads[0].Resolved ||
					!strings.Contains(test.reviews.threadBodies[0], "run pushed no new commit") ||
					!strings.Contains(bodies, "run pushed no new commit. Leaving this open for a person.\n\n<!-- metronome:reply "+claim.RunID+" "+conversationID+" -->") {
					t.Fatal("same-head submission must report the selected overflow entries as unaddressed without resolving")
				}
			} else if test.reviews.resolutions != 1 || !test.reviews.activity.Threads[0].Resolved {
				t.Fatal("new-head submission did not resolve the addressed overflow thread")
			}
		})
	}
}

func TestPollSuccessiveReviewCommands(t *testing.T) {
	test := newCommandPoll(t, true)
	test.conflict()
	first := test.comment("A", "pat", "Address A")
	test.reviews.activity.Threads = []github.Thread{{ID: "T1", Path: "app.go", Line: 7, Comments: []github.Comment{first}}}
	test.poll("review-command")
	run := test.claim()
	history := test.brief(run, "A")
	want := flow.HistoryCommand{CommandID: "A", Kind: "thread", EntryID: "T1", Author: "pat", URL: first.URL, CreatedAt: first.CreatedAt, Text: "Address A"}
	if history.ReviewCommands[0] != want || len(history.ReviewComments) != 1 || history.ReviewComments[0].Path != "app.go" || history.ReviewTrigger != "" {
		t.Fatal(history)
	}
	test.reviews.activity.Conversation = []github.Comment{test.comment("B", "pat", "Address B")}
	test.poll("review-command")
	if current := test.brief(run, "A"); !reflect.DeepEqual(current, history) {
		t.Fatalf("stored brief changed: %+v", current)
	}
	test.submit(run, flow.ReviewReply{Comment: "T1", Addressed: true})
	test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: test.comment("C", "sam", "Address C")}}
	test.clock = test.clock.Add(time.Minute)
	test.snap.HeadSHA, test.snap.Mergeable = "head-b", "MERGEABLE"
	reads := test.reviews.activityCalls
	result := test.poll("review-command", "pr-opened", "checks", "review-replies", "ready-for-review", "review-rework")
	if action := result.Recorded[5]; action.Request.Trigger != "command" || action.Request.By != "sam" || test.reviews.resolutions != 1 || test.reviews.activityCalls-reads != 2 {
		t.Fatal(result, test.reviews)
	}
	second := test.brief(test.claim(), "B", "C")
	if len(second.ReviewComments) != 2 || second.ReviewTrigger != "command" || second.ReworkBy != "sam" {
		t.Fatal(second)
	}
	test.poll()
}

func TestPollReviewCommandCaptureGuarantee(t *testing.T) {
	test := newCommandPoll(t, true)
	test.conflict()
	test.reviews.activity.Conversation = []github.Comment{test.comment("A", "pat", "Address A")}
	test.poll("review-command")
	test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, test.comment("B", "sam", "Address B"))
	var run flow.Claim
	test.before = func(request *http.Request) {
		if request.URL.Path == "/v1/github/review-command" {
			test.before = nil
			run = test.claim()
			test.brief(run, "A")
		}
	}
	test.poll("review-command")
	test.brief(run, "A")
	test.poll()
	test.submit(run)
	test.snap.HeadSHA, test.snap.Mergeable = "head-b", "MERGEABLE"
	test.poll("pr-opened", "checks", "review-replies", "ready-for-review", "review-rework")
	test.brief(test.claim(), "B")

	t.Run("failed reads still reconcile", func(t *testing.T) {
		test := newCommandPoll(t, true)
		test.reviews.activity.Visibility = "PUBLIC"
		test.reviews.activity.Conversation = []github.Comment{test.comment("A", "sam", "Address A")}
		test.reviews.activityErr = errors.New("activity unavailable")
		test.snap.Mergeable = "CONFLICTING"
		pollFailure := func(events ...string) {
			t.Helper()
			result, err := test.poller.Once(t.Context())
			if err != nil || len(result.Errors) != 1 {
				t.Fatal(result, err)
			}
			wantRecorded(t, result, events...)
		}
		pollFailure("pr-rework")
		test.reviews.activityErr = nil
		test.reviews.permissionErr = errors.New("permission unavailable")
		pollFailure()
		test.reviews.permissionErr = nil
		test.poll("review-command")
		seq := test.engine.LastSeq()
		test.poll()
		if test.engine.LastSeq() != seq {
			t.Fatal("re-poll changed event log")
		}
		test.brief(test.claim(), "A")
	})
}

func TestPollReviewCommandScope(t *testing.T) {
	test := newCommandPoll(t, false)
	test.poll("pr-opened")
	test.reviews.activity.Conversation = []github.Comment{test.comment("first-open", "pat", "Do not record")}
	test.poll()
	test.clock = test.clock.Add(time.Minute)
	test.snap.HeadChecks = github.ChecksSuccess
	test.reviews.activity.Conversation = nil
	test.poll("checks", "ready-for-review")

	test.snap.Reviews = []github.Review{{ID: "approved", Author: "rev", State: github.ReviewApproved, CommitSHA: "head-a", SubmittedAt: test.clock}}
	test.poll("approved")
	approved := test.comment("approved-window", "pat", "Please explain")
	test.reviews.activity.Conversation = []github.Comment{approved}
	test.poll("review-rework")
	if sl := slice(t, test.engine); sl.Status != flow.SliceQueued || sl.ReviewTrigger != "command" {
		t.Fatal(sl)
	}
	test.submit(test.claim(), flow.ReviewReply{Comment: "approved-window", Addressed: true, Note: "Explained"})
	test.snap.HeadSHA = "head-b"
	test.poll("pr-opened", "checks", "review-replies", "ready-for-review")
	if sl := slice(t, test.engine); sl.Status != flow.SliceInReview {
		t.Fatal(sl)
	}

	test = newCommandPoll(t, true)
	test.conflict()
	belowFloor := test.comment("below-floor", "pat", "Do not record")
	belowFloor.CreatedAt = slice(t, test.engine).CommandTracking.Since
	test.reviews.activity.Conversation = []github.Comment{belowFloor}
	test.poll()
	test.snap.Number = 8
	test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, test.comment("other-pr", "pat", "Do not record"))
	test.poll()
	test.snap.Number, test.snap.State = 7, github.PRClosed
	test.reviews.activity.Conversation = []github.Comment{test.comment("closed-pr", "pat", "Do not record")}
	test.poll()
	test.snap.State = github.PROpen
	test.reviews.activity.Conversation = []github.Comment{test.comment("A", "pat", "Old PR uncarried command")}
	test.poll("review-command")
	result, err := test.engine.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 8, "head-c")
	must(t, result, err)
	claim := test.claim()
	brief := test.brief(claim)
	if len(brief.ReviewComments) != 0 || len(slice(t, test.engine).PendingReplies) != 0 {
		t.Fatal(brief)
	}
	test.submit(claim)
	// The old PR's comments do not belong to the new PR.
	test.reviews.activity.Conversation = nil
	test.snap.Number, test.snap.HeadSHA, test.snap.Mergeable = 8, "head-d", "MERGEABLE"
	test.poll("pr-opened", "checks", "ready-for-review")
	if test.reviews.conversationPosts != 0 || test.reviews.threadPosts != 0 {
		t.Fatal(test.reviews)
	}
}

func TestPollReviewCommandOwnership(t *testing.T) {
	test, _ := submittedSharedThread(t)
	test.snap.State = github.PRClosed
	test.poll()
	if pending := slice(t, test.engine).PendingReplies; len(pending) != 1 || pending[0].Head != "" || test.reviews.threadPosts != 0 {
		t.Fatal(pending, test.reviews)
	}
	test.snap.Number = 8
	test.poll()
	if test.reviews.threadPosts != 0 {
		t.Fatal(test.reviews)
	}
	test.snap.Number, test.snap.State, test.snap.HeadSHA, test.snap.Mergeable = 7, github.PROpen, "head-b", "MERGEABLE"
	test.reviews.activity.Viewer = ""
	test.poll("pr-opened", "checks")
	test.reviews.activity.Viewer = "example[bot]"
	test.poll("review-replies", "ready-for-review", "review-rework")
	assertCommandOwners(t, test, "", "B", "C")
	second := test.claim()
	assertSharedThreadBrief(test, second)
	test.reviews.activity.Threads[0].Resolved = false
	test.reviews.activity.Threads[0].Comments = append(test.reviews.activity.Threads[0].Comments, test.comment("D", "pat", "Address D"))
	test.poll("review-command")
	test.submit(second, flow.ReviewReply{Comment: "T1", Addressed: true})
	test.snap.HeadSHA = "head-c"
	test.poll("pr-opened", "checks", "review-replies", "ready-for-review", "review-rework")
	assertCommandOwners(t, test, "", "D")
}

func submittedSharedThread(t *testing.T) (*commandPoll, flow.Claim) {
	t.Helper()
	test := newCommandPoll(t, true)
	test.conflict()
	thread := github.Thread{ID: "T1", Path: "app.go", Comments: []github.Comment{test.comment("A", "pat", "Address A")}}
	test.reviews.activity.Threads = []github.Thread{thread}
	test.poll("review-command")
	first := test.claim()
	test.brief(first, "A")
	test.reviews.activity.Threads[0].Comments = append(thread.Comments, test.comment("B", "pat", "Address B"), test.comment("C", "sam", "Address C"))
	test.poll("review-command", "review-command")
	test.submit(first, flow.ReviewReply{Comment: "T1", Addressed: true})
	return test, first
}

func assertSharedThreadBrief(test *commandPoll, second flow.Claim) {
	test.t.Helper()
	brief := test.brief(second, "B", "C")
	if len(brief.ReviewComments) != 1 || brief.ReviewComments[0].ID != "T1" || strings.Contains(brief.ReviewComments[0].Text, "Address A") || brief.ReworkBy != "sam" {
		test.t.Fatal(brief)
	}
}

func assertCommandOwners(t *testing.T, test *commandPoll, owner string, ids ...string) {
	t.Helper()
	sl := slice(t, test.engine)
	if len(sl.ReviewCommands) != len(ids) || len(sl.PendingReplies) != 0 {
		t.Fatal(sl)
	}
	for index, cmd := range sl.ReviewCommands {
		if cmd.CommandID != ids[index] || cmd.CarriedBy != owner {
			t.Fatal(sl.ReviewCommands)
		}
	}
}

func TestPollReviewCommandSharedOwnership(t *testing.T) {
	test, first := submittedSharedThread(t)
	test.snap.HeadSHA, test.snap.Mergeable = "head-b", "MERGEABLE"
	test.reviews.activity.Viewer = ""
	test.poll("pr-opened", "checks")
	result, err := test.engine.ReadyForReview(t.Context(), "operator", "", "I1.1")
	must(t, result, err)
	test.poll("review-rework")
	second := test.claim()
	assertSharedThreadBrief(test, second)
	test.reviews.activity.Viewer = "example[bot]"
	test.snap.Number = 8
	test.poll()
	if pending := slice(t, test.engine).PendingReplies; len(pending) != 1 || pending[0].RunID != first.RunID || pending[0].Head != "head-b" || test.reviews.threadPosts != 0 {
		t.Fatal(pending, test.reviews)
	}
	test.snap.Number = 7
	test.poll("review-replies")
	assertCommandOwners(t, test, second.RunID, "B", "C")
}

func TestPollBareReviewCommandEntries(t *testing.T) {
	for _, trigger := range []string{"conflict", "changes_requested", "command"} {
		t.Run(trigger, func(t *testing.T) {
			test := newCommandPoll(t, true)
			var wantEntries []string
			var wantTrigger, wantAuthor string
			switch trigger {
			case "conflict":
				test.conflict()
			case "changes_requested":
				verdict := github.Review{ID: "changes", Author: "rev", State: github.ReviewChangesRequested, CommitSHA: test.snap.HeadSHA, SubmittedAt: test.clock}
				test.snap.Reviews = []github.Review{verdict}
				test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: verdict.ID, Author: github.Author{Login: verdict.Author, Person: true}, Body: "Request changes"}, State: verdict.State}}
				test.poll("changes-requested")
				wantTrigger, wantAuthor = "changes_requested", "rev"
				wantEntries = append(wantEntries, verdict.ID)
			case "command":
				test.reviews.activity.Conversation = []github.Comment{test.comment("A", "pat", "")}
				test.poll("review-command", "review-rework")
				if comments := slice(t, test.engine).ReviewComments; len(comments) != 1 || comments[0].ID != "A" || comments[0].Text != "" {
					t.Fatal(comments)
				}
				wantTrigger, wantAuthor = "command", "pat"
			}
			if trigger != "command" {
				test.reviews.activity.Conversation = []github.Comment{test.comment("A", "pat", "")}
				test.poll("review-command")
			}
			test.reviews.activity.Threads = []github.Thread{{ID: "T1", Comments: []github.Comment{test.comment("B", "sam", "")}}}
			test.poll("review-command")
			brief := test.brief(test.claim(), "A", "B")
			var ids []string
			for _, entry := range brief.ReviewComments {
				ids = append(ids, entry.ID)
			}
			if !slices.Equal(ids, append([]string{"T1"}, wantEntries...)) || brief.ReviewTrigger != wantTrigger || brief.ReworkBy != wantAuthor {
				t.Fatal(brief)
			}
		})
	}
}

func TestPollReviewCommandSurvivesGreenRerun(t *testing.T) {
	test := newCommandPoll(t, true)
	test.reviews.activity.Conversation = []github.Comment{test.comment("A", "pat", "Address A")}
	test.snap.HeadChecks = github.ChecksFailure
	test.poll("review-command", "checks")
	test.clock = test.clock.Add(time.Minute)
	test.snap.HeadChecks = github.ChecksSuccess
	result := test.poll("rework-fixed", "review-rework")
	if action := result.Recorded[1]; action.Request.Trigger != "command" || action.Request.By != "pat" {
		t.Fatal(result)
	}
	test.poll()
	brief := test.brief(test.claim(), "A")
	if len(brief.ReviewComments) != 1 || brief.ReviewComments[0].ID != "A" {
		t.Fatal(brief)
	}
}

func TestPollReviewCommandCapReachesLaterBrief(t *testing.T) {
	test := newCommandPoll(t, true)
	var ids []string
	var events []string
	for index := range 120 {
		id := fmt.Sprintf("C%03d", index)
		cmd := test.comment(id, "pat", "Address "+id)
		if index < 60 {
			test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, cmd)
		} else {
			test.reviews.activity.ReviewBodies = append(test.reviews.activity.ReviewBodies, github.ReviewBody{Comment: cmd})
		}
		ids, events = append(ids, id), append(events, "review-command")
	}
	verdict := github.Review{ID: "changes", Author: "rev", State: github.ReviewChangesRequested, CommitSHA: test.snap.HeadSHA, SubmittedAt: test.clock}
	test.snap.Reviews = []github.Review{verdict}
	test.reviews.activity.ReviewBodies = append(test.reviews.activity.ReviewBodies, github.ReviewBody{Comment: github.Comment{ID: verdict.ID, Author: github.Author{Login: verdict.Author, Person: true}, Body: "Request changes"}, State: verdict.State, CommitSHA: verdict.CommitSHA})
	test.poll(append(events, "changes-requested")...)
	first := test.claim()
	brief := test.brief(first, ids[21:]...)
	if brief.ReviewTrigger != "changes_requested" || len(brief.ReviewComments) != 100 || brief.ReviewCommandsOmitted != 21 || brief.ReviewCommentsOmitted != 0 {
		t.Fatal(brief)
	}
	for index, entry := range brief.ReviewComments[:99] {
		if entry.ID != ids[index+21] || brief.ReviewCommands[index].Text != "Address "+entry.ID {
			t.Fatal(index, entry)
		}
	}
	if body := brief.ReviewComments[99]; body.ID != verdict.ID || body.Text != "Request changes" {
		t.Fatal(body)
	}
	test.submit(first)
	test.snap.HeadSHA = "head-b"
	test.poll("pr-opened", "checks", "review-replies", "ready-for-review", "review-rework")
	brief = test.brief(test.claim(), ids[:21]...)
	if brief.ReviewTrigger != "command" || brief.ReviewCommandsOmitted != 0 || brief.ReviewCommentsOmitted != 0 || len(brief.ReviewComments) != 21 {
		t.Fatal(brief)
	}
}

func TestPollThreadResolutionPermissionRetry(t *testing.T) {
	test := newCommandPoll(t, true)
	comment := test.comment("C1", "pat", "Address this thread")
	test.reviews.activity.Threads = []github.Thread{{ID: "T1", Comments: []github.Comment{comment}}}
	test.poll("review-command", "review-rework")
	run := test.claim()
	test.submit(run, flow.ReviewReply{Comment: "T1", Addressed: true, Note: "Fixed"})
	test.snap.HeadSHA = "head-b"
	test.reviews.resolutionErr = errors.New("HTTP 403: thread resolution requires permission")
	for attempt := 0; attempt < 2; attempt++ {
		res, err := test.poller.Once(t.Context())
		if err != nil || len(res.Errors) == 0 || !strings.Contains(strings.Join(res.Errors, "\n"), "thread resolution requires permission") {
			t.Fatal(res, err)
		}
		if test.reviews.threadPosts != 1 || test.reviews.resolutions != 0 || test.reviews.activity.Threads[0].Resolved || len(slice(t, test.engine).PendingReplies) != 1 {
			t.Fatal("resolution refusal must retain the posted reply and pending acknowledgement", res)
		}
		for _, action := range res.Recorded {
			if action.Event == "review-replies" {
				t.Fatal("acknowledged an unresolved addressed thread")
			}
		}
	}
	// A person with upstream permission resolves it; the poller still cannot resolve threads.
	test.reviews.activity.Threads[0].Resolved = true
	res, err := test.poller.Once(t.Context())
	if err != nil || len(res.Errors) != 0 || len(slice(t, test.engine).PendingReplies) != 0 || test.reviews.threadPosts != 1 || test.reviews.resolutions != 0 {
		t.Fatal(res, err, slice(t, test.engine))
	}
	acknowledged := false
	for _, action := range res.Recorded {
		acknowledged = acknowledged || action.Event == "review-replies"
	}
	if !acknowledged {
		t.Fatal("resolved thread was not acknowledged", res)
	}
}

type permissionReadReviews struct {
	*fakeReviews
	permission github.GH
}

func (source permissionReadReviews) CanWrite(ctx context.Context, repo, login string) (bool, error) {
	return source.permission.CanWrite(ctx, repo, login)
}

func TestPollPublicCommentPermissionHint(t *testing.T) {
	test := newCommandPoll(t, true)
	test.reviews.activity.Visibility = "PUBLIC"
	test.reviews.activity.Conversation = []github.Comment{test.comment("C1", "pat", "Please fix")}
	reads := 0
	test.poller.Reviews = permissionReadReviews{fakeReviews: test.reviews, permission: github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		reads++
		if !slices.Equal(args, []string{"api", "repos/acme/app/collaborators/pat/permission"}) {
			t.Fatal(args)
		}
		return nil, errors.New("HTTP 403: permission unavailable")
	}}}
	before, seq := slice(t, test.engine), test.engine.LastSeq()
	res, err := test.poller.Once(t.Context())
	if err != nil || reads == 0 || len(res.Errors) == 0 || !strings.Contains(strings.Join(res.Errors, "\n"), "review.trust") {
		t.Fatal(res, err, reads)
	}
	if len(res.Recorded) != 0 || test.engine.LastSeq() != seq || !reflect.DeepEqual(slice(t, test.engine), before) {
		t.Fatal("failed permission read authorized feedback", res, slice(t, test.engine))
	}
}
