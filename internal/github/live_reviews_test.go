package github_test

import (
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
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

type liveReviewSource struct {
	*fakeReviews
	permissions map[string]int
	read        func()
	repo        string
	number      int
	byPR        map[int]*github.Activity
}

func (source *liveReviewSource) Activity(ctx context.Context, repo string, number int) (*github.Activity, error) {
	source.repo, source.number = repo, number
	if source.read != nil {
		source.read()
	}
	if source.byPR != nil {
		source.activityCalls++
		return source.byPR[number], nil
	}
	return source.fakeReviews.Activity(ctx, repo, number)
}

func (source *liveReviewSource) CanWrite(ctx context.Context, repo string, login string) (bool, error) {
	source.permissions[login]++
	return source.fakeReviews.CanWrite(ctx, repo, login)
}

func liveReviewClient(test *commandPoll, reader api.ReviewReader) api.Client {
	service := api.NewService()
	if reader != nil {
		service.Reviews(reader)
	}
	service.Ready(test.engine, nil)
	return api.Client{BaseURL: "http://example.com", Actor: "runner", HTTP: &http.Client{Transport: handlerTransport{service}}}
}

func (test *commandPoll) mustLiveResult(result flow.Result, err error) {
	test.t.Helper()
	must(test.t, result, err)
}

func liveReviewEntry(id string, at time.Time) github.Comment {
	return github.Comment{ID: id, Author: github.Author{Login: "rev", Person: true}, Body: "Review note", URL: "https://example.com/" + id, CreatedAt: at}
}

func liveReviewIDs(entries []flow.ReviewComment) []string {
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	return ids
}

func requireLiveStatus(t *testing.T, err error, status int, message string) {
	t.Helper()
	var failure *api.StatusError
	if !errors.As(err, &failure) || failure.Code != status || !strings.Contains(err.Error(), message) {
		t.Fatalf("expected HTTP %d containing %q, got %v", status, message, err)
	}
}

func TestLiveReviewBriefPages(t *testing.T) {
	test := newCommandPoll(t, true)
	source := &liveReviewSource{fakeReviews: test.reviews, permissions: map[string]int{}}
	source.activity.Visibility = "PUBLIC"
	client := liveReviewClient(test, github.LiveReviews{Source: source})
	sliceID := "I1.1"
	test.clock = test.clock.Add(time.Minute)
	cutoff := test.clock
	var stored []flow.ReviewComment
	for index := 1; index <= 450; index++ {
		id := fmt.Sprintf("entry-%03d", index)
		comment := liveReviewEntry(id, cutoff.Add(-time.Duration(index)*time.Millisecond))
		if index < 201 {
			stored = append(stored, flow.ReviewComment{Kind: "conversation", ID: id, Text: comment.Body})
		}
		if index == 202 {
			comment.Body = strings.Repeat("界", 3000)
		}
		if index == 203 {
			comment.Author.Login = "Different"
		}
		if index == 201 {
			source.activity.Threads = []github.Thread{{ID: id, Outdated: true, Comments: []github.Comment{comment}}}
		} else {
			source.activity.Conversation = append(source.activity.Conversation, comment)
		}
	}
	test.mustLiveResult(test.engine.ReviewReworkWith(t.Context(), "github", "", sliceID, test.snap.HeadSHA, "comments", "rev", stored[:100], flow.ReviewOverflow{Entries: stored[100:], Omitted: 17}))
	test.clock = cutoff.Add(time.Second)
	between := liveReviewEntry("between", test.clock)
	between.Body = "/metronome fix"
	source.activity.Conversation = append(source.activity.Conversation, between, liveReviewEntry("too-late", test.clock))
	test.mustLiveResult(test.engine.ReviewCommandRecorded(t.Context(), "github", "", sliceID, flow.RecordedCommand{Repo: test.snap.Repo, Number: test.snap.Number, Bare: true,
		HistoryCommand: flow.HistoryCommand{CommandID: between.ID, EntryID: between.ID, Kind: "conversation", Author: "rev", CreatedAt: between.CreatedAt}}))
	bare := flow.RecordedCommand{Repo: test.snap.Repo, Number: test.snap.Number, Bare: true,
		HistoryCommand: flow.HistoryCommand{CommandID: "entry-204", EntryID: "entry-204", Kind: "conversation", Author: "rev", CreatedAt: cutoff.Add(-204 * time.Millisecond)}}
	test.mustLiveResult(test.engine.ReviewCommandRecorded(t.Context(), "github", "", sliceID, bare))
	run := test.claim()
	if !slices.ContainsFunc(slice(t, test.engine).ReviewCommands, func(cmd flow.RecordedCommand) bool {
		return cmd.CommandID == bare.CommandID && cmd.CarriedBy == run.RunID
	}) {
		t.Fatal("bare command was not marked carried by this claim")
	}
	path := "/v1/runs/" + run.RunID + "/brief"
	beforeStored := source.activityCalls
	read := func(page int) api.BriefHistory {
		t.Helper()
		var brief api.Brief
		if err := client.Get(t.Context(), fmt.Sprintf("%s?review_page=%d", path, page), &brief); err != nil {
			t.Fatal(err)
		}
		return brief.History
	}
	if first, second := read(1), read(2); !first.ReviewPagesLive || !second.ReviewPagesLive || len(first.ReviewCommands) != 2 || first.ReviewCommands[1].CommandID != between.ID {
		t.Fatalf("post-rework command or live-page discovery missing: %+v", first.ReviewCommands)
	}
	if source.activityCalls != beforeStored {
		t.Fatal("stored pages read GitHub")
	}
	var expected []string
	for index := 202; index <= 450; index++ {
		expected = append(expected, fmt.Sprintf("entry-%03d", index))
	}
	expected = append(expected, "entry-201")
	for page := 3; page <= 5; page++ {
		calls := source.activityCalls
		clear(source.permissions)
		got := read(page)
		start := (page - 3) * flow.ReviewPageLimit
		if !slices.Equal(liveReviewIDs(got.ReviewComments), expected[start:min(start+flow.ReviewPageLimit, len(expected))]) ||
			got.ReviewPages != 5 || got.ReviewPage != page || got.ReviewCommentsUnstored != 17 || got.ReviewCommentsNotice != api.ReviewCommentsNotice || len(got.ReviewCommands) != 0 {
			t.Fatalf("unexpected live page %d: %v", page, liveReviewIDs(got.ReviewComments))
		}
		if page == 3 && (len(got.ReviewComments[0].Text) > 8192 || got.ReviewComments[0].Text != flow.CapReviewText(strings.Repeat("界", 3000))) {
			t.Fatal("live text was not capped")
		}
		if source.activityCalls != calls+1 || !reflect.DeepEqual(source.permissions, map[string]int{"rev": 1, "different": 1}) ||
			source.repo != test.snap.Repo || source.number != test.snap.Number {
			t.Fatalf("wrong read or permission cache: %d %v %s#%d", source.activityCalls-calls, source.permissions, source.repo, source.number)
		}
		if !reflect.DeepEqual(read(page), got) {
			t.Fatalf("page %d was not stable", page)
		}
	}
	requireLiveStatus(t, client.Get(t.Context(), path+"?review_page=6", nil), http.StatusBadRequest, "250 live review comment entries")
}

func TestLiveReviewEligibilityAndMovement(t *testing.T) {
	cutoff := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	at := func(seconds int) time.Time { return cutoff.Add(time.Duration(seconds) * time.Second) }
	scope := flow.ReviewScope{Repo: "acme/app", Number: 7, HeadSHA: "claim-head", FirstSeenAt: at(-20), Cutoff: cutoff, Live: true,
		Owned: []string{"owned"}, Handled: []string{"handled"}, Replies: []string{"posted"}, Stored: []string{"stored"}, Settings: flow.DefaultReviewSettings()}
	scope.Settings.RequiredAIReviewers = []string{"review-bot"}
	scope.Settings.TrustedBots = []string{"review-bot"}
	bot := liveReviewEntry("bot", at(-7))
	bot.Author = github.Author{Login: "review-bot[bot]", Bot: true}
	empty := liveReviewEntry("empty-comment", at(-21))
	empty.Body = ""
	source := &fakeReviews{activity: github.Activity{Visibility: "PRIVATE", HeadSHA: "other-head",
		Threads: []github.Thread{
			{ID: "old", Comments: []github.Comment{liveReviewEntry("old-comment", at(-10))}},
			{ID: "new", Comments: []github.Comment{liveReviewEntry("new-comment", at(-5))}},
			{ID: "ai", Outdated: true, Comments: []github.Comment{bot}},
			{ID: "after", Comments: []github.Comment{liveReviewEntry("after-comment", at(1))}},
			{ID: "gap-thread", Comments: []github.Comment{liveReviewEntry("gap-comment", at(-22)), liveReviewEntry("gap-reply", at(-1))}},
			{ID: "empty-thread", Comments: []github.Comment{empty}},
		}, Conversation: []github.Comment{liveReviewEntry("owned", at(0)), liveReviewEntry("handled", at(0)), liveReviewEntry("posted", at(0)), liveReviewEntry("stored", at(0)), liveReviewEntry("gap", at(-20)), liveReviewEntry("late", at(1))},
		ReviewBodies: []github.ReviewBody{{Comment: liveReviewEntry("head-review", at(-6)), CommitSHA: "claim-head"}, {Comment: liveReviewEntry("other-review", at(-3)), CommitSHA: "other-head"},
			{Comment: liveReviewEntry("gap-review", at(-21)), CommitSHA: "claim-head"}},
	}}
	reader := github.LiveReviews{Source: source}
	read := func(want ...string) []flow.ReviewComment {
		t.Helper()
		entries, err := reader.LiveReviewEntries(t.Context(), scope)
		if err != nil || !slices.Equal(liveReviewIDs(entries), want) {
			t.Fatalf("got %v, want %v: %v", liveReviewIDs(entries), want, err)
		}
		return entries
	}
	want := []string{"gap-thread", "new", "head-review", "ai", "old", "empty-thread", "other-review"}
	before := read(want...)
	if !before[0].CreatedAt.Before(scope.FirstSeenAt) || before[0].Text != "rev: Review note\nrev: Review note" || before[5].Text != "rev: " {
		t.Fatalf("thread entries should preserve pre-adoption and empty-body comments: %+v", before)
	}
	source.activity.Threads[0].Comments = append(source.activity.Threads[0].Comments, liveReviewEntry("late-reply", at(1)))
	if !reflect.DeepEqual(before, read(want...)) {
		t.Fatal("late reply changed text or rank")
	}
	source.activity.Threads[1].Outdated = true
	read("gap-thread", "head-review", "ai", "old", "empty-thread", "other-review", "new")
	source.activity.Threads[0].Resolved = true
	source.activity.Threads = slices.Delete(source.activity.Threads, 2, 3)
	read("gap-thread", "head-review", "empty-thread", "other-review", "new")
}

func seedLiveReplyRun(t *testing.T, omitted int) (*commandPoll, flow.Claim, *liveReviewSource) {
	t.Helper()
	return seedLiveReplyRunWithTest(t, omitted, newCommandPoll(t, true))
}

func seedLiveReplyRunWithTest(t *testing.T, omitted int, test *commandPoll) (*commandPoll, flow.Claim, *liveReviewSource) {
	t.Helper()
	test.clock = test.clock.Add(time.Minute)
	comment := liveReviewEntry("live-comment", test.clock)
	test.reviews.activity.Threads = []github.Thread{{ID: "live-thread", Path: "app.go", Line: 17, Comments: []github.Comment{comment}}}
	test.reviews.activity.Conversation = []github.Comment{liveReviewEntry("unreported", test.clock)}
	test.mustLiveResult(test.engine.ReviewReworkWith(t.Context(), "github", "", "I1.1", test.snap.HeadSHA, "comments", "rev",
		[]flow.ReviewComment{{Kind: "conversation", ID: "page-one", URL: "https://example.com/page-one"}},
		flow.ReviewOverflow{Entries: []flow.ReviewComment{{Kind: "conversation", ID: "page-two", URL: "https://example.com/page-two"}}, Omitted: omitted}))
	return test, test.claim(), &liveReviewSource{fakeReviews: test.reviews, permissions: map[string]int{}}
}

func TestLiveReviewSettingsRestart(t *testing.T) {
	storage := store.NewMemory()
	bots := []string{"example-bot"}
	test, run, source := seedLiveReplyRunWithTest(t, 1, newCommandPollWithStore(t, true, flow.PartialReviewSettings{TrustedBots: &bots}, storage))
	bot := liveReviewEntry("bot-entry", test.clock)
	bot.Author = github.Author{Login: "example-bot[bot]", Bot: true}
	source.activity.Conversation = append(source.activity.Conversation, bot)
	reader := github.LiveReviews{Source: source}
	check := func(engine *flow.Engine, inherited bool) {
		t.Helper()
		var scope flow.ReviewScope
		var settings flow.ReviewSettings
		engine.View(func(state *flow.State) {
			scope, _ = state.Runs[run.RunID].History.ReviewScope()
			settings = state.Workstreams["default"].ReviewSettings()
		})
		if slices.Contains(settings.TrustedBots, bots[0]) != inherited {
			t.Fatal("unexpected inherited settings")
		}
		entries, err := reader.LiveReviewEntries(t.Context(), scope)
		if err != nil || !slices.Contains(liveReviewIDs(entries), bot.ID) {
			t.Fatalf("frozen bot entry missing: %v %v", entries, err)
		}
		scope.Settings = settings
		entries, err = reader.LiveReviewEntries(t.Context(), scope)
		if err != nil || slices.Contains(liveReviewIDs(entries), bot.ID) != inherited {
			t.Fatalf("control read: %v %v", entries, err)
		}
	}
	check(test.engine, true)
	events, err := storage.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type != flow.EvSliceClaimed {
			continue
		}
		var payload struct {
			RunID          string               `json:"run_id"`
			ReviewSettings *flow.ReviewSettings `json:"review_settings"`
		}
		if err := json.Unmarshal(event.Data, &payload); err != nil || (payload.ReviewSettings != nil) != (payload.RunID == run.RunID) {
			t.Fatalf("unexpected claim snapshot: %s (%v)", event.Data, err)
		}
	}
	engine, err := flow.NewEngine(t.Context(), operatedConfig(), storage, func() time.Time { return test.clock })
	if err != nil {
		t.Fatal(err)
	}
	check(engine, false)
}

func TestLiveSubmitUnknownIDBound(t *testing.T) {
	test, run, source := seedLiveReplyRun(t, 1)
	request := api.SubmitRequest{Branch: "metronome/I1.1"}
	var tokens []string
	for index := 0; index < 500; index++ {
		prefix := fmt.Sprintf("%03d-", index)
		tail, retained := strings.Repeat("界", 100), strings.Repeat("界", 31)
		if index%2 == 0 {
			tail, retained = strings.Repeat("\"\\", 100), strings.Repeat("\"\\", 23)+"\""
		}
		request.Replies = append(request.Replies, flow.ReviewReply{Comment: prefix + tail, Note: "Added tests"})
		if index < 20 {
			tokens = append(tokens, fmt.Sprintf("%q", prefix+retained))
		}
	}
	seq, reads := test.engine.LastSeq(), source.activityCalls
	client := liveReviewClient(test, github.LiveReviews{Source: source})
	var result flow.Result
	err := client.Post(t.Context(), "/v1/runs/"+run.RunID+"/submit", "submit-many", request, &result)
	want := "reply does not name a brief comment: " + strings.Join(tokens, ", ") + " and 480 more"
	requireLiveStatus(t, err, http.StatusBadRequest, want)
	if flow.CodeOf(err) != flow.CodeInvalid || err.Error() != "invalid: "+want || test.engine.LastSeq() != seq || source.activityCalls != reads+1 || source.repo != test.snap.Repo || source.number != test.snap.Number {
		t.Fatalf("unexpected submit result: %v", err)
	}
	test.engine.View(func(state *flow.State) {
		if state.Runs[run.RunID].Closed || len(state.Slices["I1.1"].PendingReplies) != 0 || state.Slices["I1.1"].Status != flow.SliceRunning {
			t.Fatal("rejected submit changed run state")
		}
	})
}

func TestLiveReviewReadFailuresAndGate(t *testing.T) {
	for _, scenario := range []string{"legacy-gate", "no reader", "read failed", "truncated", "PR replaced", "PR changes during read"} {
		t.Run(scenario, func(t *testing.T) {
			omitted, status, message := 1, http.StatusServiceUnavailable, "complete GitHub review activity"
			if scenario == "legacy-gate" {
				omitted, status, message = 0, http.StatusBadRequest, "not stored"
			}
			test, run, source := seedLiveReplyRun(t, omitted)
			var reader api.ReviewReader = github.LiveReviews{Source: source}
			before := source.activityCalls
			replace := func() {
				test.mustLiveResult(test.engine.PROpened(t.Context(), "github", "", "I1.1", test.snap.Repo, test.snap.Number+1, "replacement"))
			}
			switch scenario {
			case "no reader":
				reader, message = nil, "no GitHub reader is configured"
			case "read failed":
				source.activityErr = errors.New("read failed")
			case "truncated":
				source.activity.Truncated = true
			case "PR replaced":
				replace()
				status, message = http.StatusConflict, "no longer tracks the run's PR"
			case "PR changes during read":
				source.read = replace
				status, message = http.StatusConflict, "no longer tracks the run's PR"
			}
			client := liveReviewClient(test, reader)
			path := "/v1/runs/" + run.RunID + "/brief?review_page="
			var brief api.Brief
			requireLiveStatus(t, client.Get(t.Context(), path+"3", &brief), status, message)
			if len(brief.History.ReviewComments) != 0 {
				t.Fatal("failed read returned a partial page")
			}
			if scenario == "legacy-gate" || scenario == "PR replaced" || reader == nil {
				if source.activityCalls != before {
					t.Fatal("unavailable page invoked the reader")
				}
			}
			for _, page := range []string{"1", "2"} {
				if err := client.Get(t.Context(), path+page, &brief); err != nil || len(brief.History.ReviewComments) != 1 {
					t.Fatalf("stored page %s unavailable: %v", page, err)
				}
			}
		})
	}
}

func TestSubmitLiveReviewReplies(t *testing.T) {
	for _, scenario := range []string{"accept", "unknown", "resolved", "no reader", "failed", "truncated", "PR changes", "run closes"} {
		t.Run(scenario, func(t *testing.T) {
			test, run, source := seedLiveReplyRun(t, 1)
			id, status, message := "live-thread", http.StatusBadRequest, ""
			var reader api.ReviewReader = github.LiveReviews{Source: source}
			switch scenario {
			case "unknown":
				id = "unknown-id"
			case "resolved":
				client := liveReviewClient(test, reader)
				var brief api.Brief
				if err := client.Get(t.Context(), "/v1/runs/"+run.RunID+"/brief?review_page=3", &brief); err != nil || !slices.Contains(liveReviewIDs(brief.History.ReviewComments), id) {
					t.Fatalf("entry was not previously visible: %v", err)
				}
				source.activity.Threads[0].Resolved = true
			case "no reader":
				reader, status, message = nil, http.StatusServiceUnavailable, "no GitHub reader is configured"
			case "failed":
				source.activityErr = errors.New("read failed")
				status, message = http.StatusServiceUnavailable, "complete GitHub review activity"
			case "truncated":
				source.activity.Truncated = true
				status, message = http.StatusServiceUnavailable, "complete GitHub review activity"
			case "PR changes":
				source.read = func() {
					test.mustLiveResult(test.engine.PROpened(t.Context(), "github", "replace", "I1.1", test.snap.Repo, test.snap.Number+1, "replacement"))
				}
				status, message = http.StatusConflict, "PR changed"
			case "run closes":
				source.read = func() { test.mustLiveResult(test.engine.ReleaseRun(t.Context(), "runner", "close", run.RunID)) }
				status, message = http.StatusConflict, "is closed"
			}
			client := liveReviewClient(test, reader)
			path := "/v1/runs/" + run.RunID + "/submit"
			request := api.SubmitRequest{Branch: "metronome/I1.1", Replies: []flow.ReviewReply{{Comment: id, Addressed: true, Note: "Added tests"}}}
			seq, reads := test.engine.LastSeq(), source.activityCalls
			var result flow.Result
			err := client.Post(t.Context(), path, "submit-live", request, &result)
			if reader != nil && (source.activityCalls != reads+1 || source.repo != test.snap.Repo || source.number != test.snap.Number) {
				t.Fatal("submit did not make one read scoped to the original PR")
			}
			if scenario != "accept" {
				if message == "" {
					message = id
				}
				requireLiveStatus(t, err, status, message)
				if source.read != nil {
					seq++
				}
				if test.engine.LastSeq() != seq || len(slice(t, test.engine).PendingReplies) != 0 {
					t.Fatal("failed submit emitted events")
				}
				return
			}
			if err != nil || len(result.Events) != 2 || result.Events[1].Type != flow.EvReviewRepliesSubmitted {
				t.Fatalf("live submit failed: %+v %v", result, err)
			}
			pending := slice(t, test.engine).PendingReplies[0]
			want := flow.ReviewComment{ID: id, Kind: "thread", URL: "https://example.com/live-comment", Path: "app.go", Line: 17}
			var recorded flow.PendingReplies
			if err := json.Unmarshal(result.Events[1].Data, &recorded); err != nil || !reflect.DeepEqual(recorded, pending) ||
				len(pending.Comments) != 2 || pending.Comments[1] != want || pending.Replies[1] != request.Replies[0] {
				t.Fatalf("live reply event/pending metadata mismatch: %+v %v", pending, err)
			}
			source.activityErr = errors.New("retry must not read")
			var retry flow.Result
			if err := client.Post(t.Context(), path, "submit-live", request, &retry); err != nil || !retry.Duplicate || !reflect.DeepEqual(retry.Events, result.Events) || source.activityCalls != reads+1 {
				t.Fatalf("retry did not return the recorded result without a read: %+v %v", retry, err)
			}
			source.activityErr = nil
			test.snap.HeadSHA = "head-b"
			test.poll("pr-opened", "checks", "review-replies", "ready-for-review")
			if source.threadPosts != 1 || source.resolutions != 1 || !source.activity.Threads[0].Resolved ||
				strings.Contains(strings.Join(source.conversationBodies, "\n"), " unreported -->") || len(slice(t, test.engine).PendingReplies) != 0 {
				t.Fatal("poller did not post and resolve only the reported live entry")
			}
		})
	}
}

func TestLiveReplyIDsFromOtherBriefs(t *testing.T) {
	clock := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	spec := flow.SliceSpec{Title: "Example", Repo: "acme/app", Approvers: []string{"rev"}}
	engine := discoveryEngineWithClock(t, func() time.Time { return clock }, spec, spec, spec)
	test := &commandPoll{t: t, engine: engine}
	for index, number := range []int{7, 7, 8} {
		id := fmt.Sprintf("I1.%d", index+1)
		test.mustLiveResult(engine.PROpened(t.Context(), "github", "", id, spec.Repo, number, "head-a"))
		test.mustLiveResult(engine.ChecksCompleted(t.Context(), "github", "", id, "head-a", true))
		test.mustLiveResult(engine.ReadyForReview(t.Context(), "github", "", id))
	}
	claim := func(id string) string {
		t.Helper()
		test.mustLiveResult(engine.ReviewReworkWith(t.Context(), "github", "", id, "head-a", "comments", "rev",
			[]flow.ReviewComment{{Kind: "conversation", ID: "stored", Text: "Stored note"}},
			flow.ReviewOverflow{Entries: []flow.ReviewComment{{Kind: "conversation", ID: "overflow", Text: "Overflow note"}}, Omitted: 1}))
		result, err := engine.Claim(t.Context(), "runner", "", "runner", "", id)
		must(t, result, err)
		run, ok := flow.ClaimFrom(result)
		if !ok {
			t.Fatal("missing claim")
		}
		return run.RunID
	}
	clock = clock.Add(time.Minute)
	target := claim("I1.1")
	clock = clock.Add(time.Second)
	samePR, otherPR := claim("I1.2"), claim("I1.3")
	source := &liveReviewSource{fakeReviews: &fakeReviews{}, byPR: map[int]*github.Activity{
		7: {Visibility: "PRIVATE", Conversation: []github.Comment{liveReviewEntry("other-run-id", clock)}},
		8: {Visibility: "PRIVATE", Conversation: []github.Comment{liveReviewEntry("other-pr-id", clock.Add(-time.Second))}},
	}}
	client := liveReviewClient(test, github.LiveReviews{Source: source})
	var replies []flow.ReviewReply
	for _, run := range []string{samePR, otherPR} {
		var brief api.Brief
		if err := client.Get(t.Context(), "/v1/runs/"+run+"/brief?review_page=3", &brief); err != nil || len(brief.History.ReviewComments) != 1 {
			t.Fatalf("read other run's live page: %v", err)
		}
		replies = append(replies, flow.ReviewReply{Comment: brief.History.ReviewComments[0].ID, Addressed: true})
	}
	seq := engine.LastSeq()
	path := "/v1/runs/" + target + "/submit"
	err := client.Post(t.Context(), path, "cross-brief", api.SubmitRequest{Branch: "metronome/I1.1", Replies: replies}, nil)
	for _, reply := range replies {
		requireLiveStatus(t, err, http.StatusBadRequest, reply.Comment)
	}
	if source.number != 7 || engine.LastSeq() != seq {
		t.Fatal("submit read the wrong PR or emitted an event")
	}
}
