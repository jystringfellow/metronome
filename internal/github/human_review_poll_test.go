package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

type reviewPollTransport struct {
	http.RoundTripper
	requests      []github.Action
	beforePost    func()
	rejectCapture bool
}

func (transport *reviewPollTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if transport.rejectCapture && req.Method == http.MethodPost && req.URL.Path == "/v1/github/review-commands-tracked" {
		return nil, errors.New("cannot capture commands")
	}
	if event, ok := strings.CutPrefix(req.URL.Path, "/v1/github/human-review"); ok && req.Method == http.MethodPost {
		action := github.Action{Event: "human-review" + event, RequestID: req.Header.Get(api.HeaderRequestID)}
		if err := json.NewDecoder(req.Body).Decode(&action.Request); err != nil {
			return nil, err
		}
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		req.Body.Close()
		req.Body = body
		transport.requests = append(transport.requests, action)
		if transport.beforePost != nil {
			transport.beforePost()
		}
	}
	return transport.RoundTripper.RoundTrip(req)
}

type reviewPollFixture struct {
	t                            *testing.T
	engine                       *flow.Engine
	poller                       github.Poller
	transport                    *reviewPollTransport
	prState, mergeable, state    string
	decision, head, activityHead string
	number, rounds, reads        int
	draft, truncated, missing    bool
	snapshotError, activityError error
	checksError                  error
	rollup, requiredNodes        string
	threads                      string
	reviews                      string
}

func newReviewPollFixture(t *testing.T, reviewers, fallback []string) *reviewPollFixture {
	t.Helper()
	return newReviewPollFixtureOn(t, reviewers, fallback, store.NewMemory())
}

// newLegacyReviewPollFixture records its PR the way a log written before trusted feedback counted
// at any time did, so the time floor still applies.
func newLegacyReviewPollFixture(t *testing.T, reviewers, fallback []string) *reviewPollFixture {
	t.Helper()
	fixture := newReviewPollFixtureOn(t, reviewers, fallback, legacyStore{store.NewMemory()})
	if sl := slice(t, fixture.engine); sl.PR == nil || sl.PR.FeedbackAnyTime {
		t.Fatalf("legacy fixture recorded a feedback_any_time PR: %+v", sl.PR)
	}
	return fixture
}

func newReviewPollFixtureOn(t *testing.T, reviewers, fallback []string, storage flow.Store) *reviewPollFixture {
	t.Helper()
	cfg := operatedConfig()
	cfg.ApprovalVerifier = deniedApprovalVerifier{}
	engine := discoveryEngineWithStore(t, cfg, storage, nil, flow.SliceSpec{Title: "Export", Repo: "acme/app"})
	ok := func(result flow.Result, err error) { must(t, result, err) }
	ok(engine.SetReviewSettings(t.Context(), "operator", "review-settings", "default", flow.PartialReviewSettings{
		RequiredAIReviewers: &reviewers, FallbackApprovers: &fallback,
	}))
	ok(engine.PROpened(t.Context(), "github", "opened", "I1.1", "acme/app", 7, "head-a"))
	ok(engine.ChecksCompleted(t.Context(), "github", "checks", "I1.1", "head-a", true))
	ok(engine.ReadyForReview(t.Context(), "github", "in-review", "I1.1"))
	transport := &reviewPollTransport{RoundTripper: handlerTransport{api.Handler(engine)}}
	fixture := &reviewPollFixture{t: t, engine: engine, transport: transport, number: 7, prState: "OPEN",
		mergeable: "MERGEABLE", state: "BLOCKED", decision: "REVIEW_REQUIRED", head: "head-a", activityHead: "head-a",
		rollup:        `{"__typename":"StatusContext","context":"CI","state":"SUCCESS"}`,
		requiredNodes: `{"__typename":"StatusContext","context":"CI","state":"SUCCESS","isRequired":true}`, threads: `[]`}
	var reviews []string
	for index, login := range reviewers {
		reviews = append(reviews, fmt.Sprintf(`{"id":"review-%d","author":{"login":%q,"__typename":"Bot"},"state":"APPROVED","commit":{"oid":"head-a"}}`, index, login))
	}
	fixture.reviews = "[" + strings.Join(reviews, ",") + "]"
	gh := github.GH{Run: fixture.run}
	fixture.poller = github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: transport}},
		Source: gh, Reviews: gh, PollID: func() string {
			fixture.rounds++
			return fmt.Sprintf("poll-%d", fixture.rounds)
		}}
	return fixture
}

func (fixture *reviewPollFixture) run(_ context.Context, args ...string) ([]byte, error) {
	if args[0] == "api" && strings.HasSuffix(args[1], "/permission") {
		return []byte(`{"permission":"write"}`), nil
	}
	switch args[0] + " " + args[1] {
	case "pr list":
		if fixture.snapshotError != nil {
			return nil, fixture.snapshotError
		}
		if fixture.missing {
			return []byte(`[]`), nil
		}
		return fmt.Appendf(nil, `[{"number":%d,"headRefOid":%q,"url":"https://example.com/acme/app/pull/%d","state":%q,"isDraft":%t,
		"mergeable":%q,"mergeStateStatus":%q,"reviewDecision":%q,"reviews":%s,
		"statusCheckRollup":[%s]}]`,
			fixture.number, fixture.head, fixture.number, fixture.prState, fixture.draft, fixture.mergeable, fixture.state, fixture.decision, fixture.reviews, fixture.rollup), nil
	case "api graphql":
		if strings.Contains(strings.Join(args, " "), "isRequired") {
			return requiredNodesPage(fixture.head, fixture.requiredNodes), fixture.checksError
		}
		if !strings.Contains(strings.Join(args, " "), "headRefOid reviewThreads") {
			fixture.t.Fatal(args)
		}
		fixture.reads++
		if fixture.activityError != nil {
			return nil, fixture.activityError
		}
		return fmt.Appendf(nil, `{"data":{"viewer":{"login":"viewer"},"repository":{"visibility":"PUBLIC","pullRequest":{"reviewDecision":%q,"headRefOid":%q,
		"reviewThreads":{"pageInfo":{"hasNextPage":%t},"nodes":%s},"comments":{"nodes":[]},"reviews":{"nodes":%s}}}}}`, fixture.decision, fixture.activityHead, fixture.truncated, fixture.threads, fixture.reviews), nil
	default:
		fixture.t.Fatalf("unexpected GitHub call: %v", args)
		return nil, nil
	}
}

func requiredNodesPage(head, nodes string) []byte {
	return fmt.Appendf(nil, `{"data":{"repository":{"pullRequest":{"headRefOid":%q,"commits":{"nodes":[{"commit":{"oid":%q,"statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false},"nodes":[%s]}}}}]}}}}}`, head, head, nodes)
}

type branchOnlySource struct{ branch github.GH }

func (source branchOnlySource) PRForBranch(ctx context.Context, repo, branch string) (*github.Snapshot, error) {
	return source.branch.PRForBranch(ctx, repo, branch)
}

func TestHumanReviewPollRequiredOnlyUnstable(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		change       func(*reviewPollFixture)
	}{
		{name: "proven"},
		{name: "fallback", reason: "checks are not green", change: func(f *reviewPollFixture) { f.checksError = errors.New("unavailable") }},
		{name: "no required", reason: "checks are not green", change: func(f *reviewPollFixture) {
			f.requiredNodes = strings.ReplaceAll(f.requiredNodes, `"isRequired":true`, `"isRequired":false`)
		}},
		{name: "without reader", reason: "checks are not green", change: func(f *reviewPollFixture) {
			f.poller.Source = branchOnlySource{github.GH{Run: f.run}}
		}},
		{name: "unproven UNSTABLE with all green", reason: "PR is not ready for review alone", change: func(f *reviewPollFixture) {
			f.requiredNodes = strings.ReplaceAll(f.requiredNodes, `"state":"FAILURE"`, `"state":"SUCCESS"`)
		}},
		{name: "draft", reason: "PR is a draft", change: func(f *reviewPollFixture) { f.draft = true }},
		{name: "conflict", reason: "PR conflicts with its base", change: func(f *reviewPollFixture) { f.mergeable = "CONFLICTING" }},
		{name: "behind", reason: "PR is behind its base", change: func(f *reviewPollFixture) { f.state = "BEHIND" }},
		{name: "blocked", reason: "PR is blocked for a reason other than required review", change: func(f *reviewPollFixture) { f.state, f.decision = "BLOCKED", "APPROVED" }},
		{name: "unresolved thread", reason: "a required reviewer's thread is unresolved", change: func(f *reviewPollFixture) {
			f.threads = `[{"id":"thread","isResolved":false,"comments":{"nodes":[{"id":"comment","author":{"login":"ai","__typename":"Bot"},"createdAt":"2026-12-01T09:00:00Z"}]}}]`
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newReviewPollFixture(t, []string{"ai"}, nil)
			ignore := "ignore"
			result, err := fixture.engine.SetMergeSettings(t.Context(), "operator", "merge-settings", "default", flow.PartialMergeSettings{OnConflict: &ignore, OnBehind: &ignore})
			must(t, result, err)
			_, _, initial := fixture.poll()
			if len(initial.ReviewAsks) != 1 {
				t.Fatal(initial.ReviewAsks)
			}
			fixture.state = "UNSTABLE"
			fixture.rollup += `,{"__typename":"StatusContext","context":"lint","state":"FAILURE"}`
			fixture.requiredNodes += `,{"__typename":"StatusContext","context":"lint","state":"FAILURE","isRequired":false}`
			if test.change != nil {
				test.change(fixture)
			}
			_, actions, after := fixture.poll()
			if test.reason == "" {
				if len(actions) != 0 || !reflect.DeepEqual(after.ReviewAsks, initial.ReviewAsks) {
					t.Fatal(actions, after.ReviewAsks)
				}
			} else if len(after.ReviewAsks) != 0 || len(actions) != 1 || actions[0].Event != "human-review-unready" || actions[0].Request.Reason != test.reason {
				t.Fatal(actions, after.ReviewAsks)
			}
		})
	}
}

func TestHumanReviewPollBehindWhileWaitingForApproval(t *testing.T) {
	for _, startBehind := range []bool{false, true} {
		fixture := newReviewPollFixture(t, []string{"ai"}, nil)
		if startBehind {
			fixture.state = "BEHIND"
		}
		res, actions, initial := fixture.poll()
		if len(initial.ReviewAsks) != 1 || len(actions) != 1 || actions[0].Event != "human-review" || initial.MergeAsk != nil {
			t.Fatal(res, actions, initial.ReviewAsks)
		}
		fixture.state = "BEHIND"
		res, actions, after := fixture.poll()
		if len(actions) != 0 || !reflect.DeepEqual(after.ReviewAsks, initial.ReviewAsks) || after.MergeAsk != nil {
			t.Fatal(res, actions, after.ReviewAsks)
		}
	}
}

func (fixture *reviewPollFixture) poll() (github.PollResult, []github.Action, flow.Slice) {
	fixture.t.Helper()
	before := len(fixture.transport.requests)
	res, err := fixture.poller.Once(fixture.t.Context())
	if err != nil {
		fixture.t.Fatal(err)
	}
	var sl flow.Slice
	fixture.engine.View(func(state *flow.State) { sl = state.SliceView("I1.1") })
	return res, fixture.transport.requests[before:], sl
}

func TestF101RequiredAIApprovalsRaiseReviewAskNotApproval(t *testing.T) {
	fixture := newReviewPollFixture(t, []string{"Other-AI", "AI[bot]"}, []string{"fallback"})
	result, requests, sl := fixture.poll()
	want := api.GitHubRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: "head-a", URL: "https://example.com/acme/app/pull/7", Reviewers: []string{"ai", "other-ai"}}
	if len(requests) != 1 || !reflect.DeepEqual(requests[0].Request, want) || requests[0].RequestID != "github:I1.1:acme/app#7:human-review:head-a:reviewers:ai,other-ai:after:none" || len(result.Errors) > 0 {
		t.Fatal(requests, result)
	}
	if fixture.reads != 1 || sl.Status != flow.SliceInReview || sl.PR.ApprovedSHA != "" || len(sl.ReviewAsks) != 1 || sl.ReviewAsks[0].Owner != "pat" {
		t.Fatal(fixture.reads, sl)
	}
	if _, requests, sl = fixture.poll(); len(requests) != 0 || len(sl.ReviewAsks) != 1 {
		t.Fatal(requests, sl)
	}
}

func TestHumanReviewPollDoesNotRaise(t *testing.T) {
	settings := []string{"ai"}
	for _, test := range []struct {
		name      string
		reviewers []string
		edit      func(*reviewPollFixture)
	}{
		{"blocked approved", settings, func(fixture *reviewPollFixture) { fixture.decision = "APPROVED" }},
		{"blocked changes without required reviewer", settings, func(fixture *reviewPollFixture) {
			fixture.decision, fixture.reviews = "CHANGES_REQUESTED", "[]"
		}},
		{"blocked empty", settings, func(fixture *reviewPollFixture) { fixture.decision = "" }},
		{"behind unknown", settings, func(fixture *reviewPollFixture) { fixture.state, fixture.mergeable = "BEHIND", "UNKNOWN" }},
		{"empty reviewers", nil, func(*reviewPollFixture) {}},
		{"no activity source", settings, func(fixture *reviewPollFixture) { fixture.poller.Reviews = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newReviewPollFixture(t, test.reviewers, nil)
			test.edit(fixture)
			res, requests, sl := fixture.poll()
			if len(res.Errors) > 0 || len(requests) > 0 || len(sl.ReviewAsks) > 0 {
				t.Fatal(res, requests, sl)
			}
		})
	}
}

func TestHumanReviewPollRequiresSuccessfulCapture(t *testing.T) {
	fixture := newReviewPollFixture(t, []string{"ai"}, nil)
	fixture.transport.rejectCapture = true
	result, requests, sl := fixture.poll()
	if len(result.Errors) == 0 || len(requests) != 0 || len(sl.ReviewAsks) != 0 {
		t.Fatal(result, requests, sl.ReviewAsks)
	}
	fixture.transport.rejectCapture = false
	result, requests, sl = fixture.poll()
	if len(result.Errors) != 0 || len(requests) != 1 || requests[0].Event != "human-review" || len(sl.ReviewAsks) != 1 {
		t.Fatal(result, requests, sl.ReviewAsks)
	}
}

func TestHumanReviewPollRejectsStaleSettings(t *testing.T) {
	fixture := newReviewPollFixture(t, []string{"ai"}, nil)
	fixture.transport.beforePost = func() {
		result, err := fixture.engine.SetReviewSettings(t.Context(), "operator", "updated-reviewers", "default",
			flow.PartialReviewSettings{RequiredAIReviewers: &[]string{"other-ai"}})
		must(t, result, err)
	}
	result, requests, sl := fixture.poll()
	if len(requests) != 1 || !reflect.DeepEqual(requests[0].Request.Reviewers, []string{"ai"}) || len(result.Recorded) != 0 || len(result.Errors) != 0 ||
		!strings.Contains(strings.Join(result.Notes, " "), "required AI reviewers no longer match") || len(sl.ReviewAsks) != 0 {
		t.Fatal(requests, result, sl)
	}
}

func TestHumanReviewPollWithholdsIncompleteReviewList(t *testing.T) {
	fixture := newReviewPollFixture(t, []string{"ai"}, nil)
	_, _, before := fixture.poll()
	if len(before.ReviewAsks) != 1 {
		t.Fatal(before)
	}
	snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head-a", State: github.PROpen,
		HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", ReviewsIncomplete: true}
	fixture.poller.Source = fakeGitHub{"acme/app metronome/I1.1": snap}
	fixture.poller.Reviews = &fakeReviews{activity: github.Activity{Truncated: true}}
	result, requests, after := fixture.poll()
	if len(result.Errors) != 1 || len(result.Coverage) != 1 || len(requests) != 0 || !reflect.DeepEqual(before.ReviewAsks, after.ReviewAsks) {
		t.Fatal(result, requests, after)
	}
	if !strings.Contains(result.Errors[0], "activity 0/? (truncated)") || !strings.Contains(result.Errors[0], "snapshot.reviews 0/? (unread)") {
		t.Fatal(result.Errors)
	}
	snap.Draft = true
	_, requests, after = fixture.poll()
	if len(requests) != 1 || requests[0].Event != "human-review-unready" || len(after.ReviewAsks) != 0 {
		t.Fatal(requests, after)
	}
	snap.Draft = false
	result, requests, after = fixture.poll()
	if len(result.Errors) != 1 || len(requests) != 0 || len(after.ReviewAsks) != 0 {
		t.Fatal(result, requests, after)
	}
}

func TestHumanReviewPollWithdrawal(t *testing.T) {
	for _, test := range []struct {
		name                     string
		edit                     func(*reviewPollFixture)
		observed, head, activity string
		number                   int
		closedBy, reason         string
		pollError                bool
	}{
		{"missing", func(f *reviewPollFixture) { f.missing = true }, "missing", "", "", 0, "human-review-unready", "PR not found", false},
		{"closed", func(f *reviewPollFixture) { f.prState = "CLOSED" }, "closed", "head-a", "", 7, "human-review-unready", "PR closed", false},
		{"merged", func(f *reviewPollFixture) { f.prState = "MERGED" }, "merged", "head-a", "", 7, "human-review-unready", "PR merged", false},
		{"snapshot head moved", func(f *reviewPollFixture) { f.head, f.activityHead = "head-b", "head-b" }, "open", "head-b", "head-b", 7, "pr-opened", "PR head changed", false},
		{"replacement", func(f *reviewPollFixture) { f.number = 8 }, "open", "head-a", "head-a", 8, "pr-opened", "PR replaced", false},
		{"truncated head mismatch", func(f *reviewPollFixture) { f.truncated, f.activityHead = true, "head-b" }, "open", "head-a", "head-b", 7, "human-review-unready", "review activity is for another head", true},
		{"truncated matching heads", func(f *reviewPollFixture) { f.truncated = true }, "", "", "", 0, "", "", true},
		{"draft with activity error", func(f *reviewPollFixture) { f.draft, f.activityError = true, errors.New("activity unavailable") }, "open", "head-a", "", 7, "human-review-unready", "PR is a draft", true},
		{"snapshot error", func(f *reviewPollFixture) { f.snapshotError = errors.New("snapshot unavailable") }, "", "", "", 0, "", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newReviewPollFixture(t, []string{"ai"}, nil)
			_, _, before := fixture.poll()
			if len(before.ReviewAsks) != 1 {
				t.Fatal(before)
			}
			ask := before.ReviewAsks[0]
			var span flow.SlackAskSpan
			for _, view := range fixture.engine.SlackAsks() {
				if view.FlagID == ask.ID {
					span = view.SlackAskSpan
				}
			}
			if _, err := fixture.engine.RecordSlackAskMessage(t.Context(), flow.SlackAskMessage{SlackAskSpan: span, Op: flow.SlackAskPost, SlackAskCoordinates: flow.SlackAskCoordinates{Team: "T1", Channel: "D1", TS: "1.1"}}); err != nil {
				t.Fatal(err)
			}
			test.edit(fixture)
			result, requests, after := fixture.poll()
			if (len(result.Errors) > 0) != test.pollError {
				t.Fatal(result)
			}
			if test.observed == "" {
				if len(requests) != 0 || !reflect.DeepEqual(after.ReviewAsks, before.ReviewAsks) {
					t.Fatal(requests, after)
				}
				return
			}
			want := api.GitHubRequest{SliceID: "I1.1", AskIDs: []string{ask.ID}, TargetRepo: "acme/app", TargetNumber: 7, TargetHead: "head-a",
				ObservedState: test.observed, Number: test.number, HeadSHA: test.head, ActivityHead: test.activity, PollID: "poll-2", Reason: test.reason}
			if test.number != 0 {
				want.Repo = "acme/app"
			}
			if test.closedBy == "pr-opened" {
				want.Reason = "PR replaced by acme/app#8"
				if test.number == 7 {
					want.Reason = "PR head moved to head-b"
				}
			}
			activity := test.activity
			if activity == "" {
				activity = "-"
			}
			id := fmt.Sprintf("github:I1.1:human-review-unready:%s:target:acme/app#7@head-a:obs:%s:%s#%d@%s:%s:poll-2", ask.ID, test.observed, want.Repo, test.number, test.head, activity)
			if len(requests) != 1 || requests[0].Event != "human-review-unready" || !reflect.DeepEqual(requests[0].Request, want) || requests[0].RequestID != id || len(after.ReviewAsks) != 0 {
				t.Fatalf("requests=%+v, want %s %+v; slice=%+v", requests, id, want, after)
			}
			fixture.engine.View(func(s *flow.State) {
				if flag := s.Flags[ask.ID]; !flag.Closed || flag.Answer != test.reason {
					t.Fatal(flag)
				}
			})
			view, ok := fixture.engine.SlackAsk(span)
			wantResolution := "Closed without answer"
			switch test.name {
			case "closed":
				wantResolution = "Closed: PR closed"
			case "merged":
				wantResolution = "Closed: PR merged"
			}
			if !ok || view.Resolution != wantResolution || (wantResolution != "Closed without answer" && view.Resolver != "") {
				t.Fatal(view)
			}
			if len(result.Recorded) == 0 || result.Recorded[0].Event != test.closedBy {
				t.Fatal(result.Recorded)
			}
			for _, action := range result.Recorded {
				if test.closedBy == "pr-opened" && action.Event == "human-review-unready" {
					t.Fatal(result.Recorded)
				}
			}
		})
	}
}

func TestHumanReviewPollReraiseWithFallback(t *testing.T) {
	fixture := newReviewPollFixture(t, []string{"ai"}, []string{"sam", "lee"})
	fixture.engine.View(func(state *flow.State) { state.Items["I1"].Owner = "" })
	_, firstRaise, first := fixture.poll()
	if len(first.ReviewAsks) != 2 || first.ReviewAsks[0].Owner != "lee" || first.ReviewAsks[1].Owner != "sam" || len(firstRaise) != 1 {
		t.Fatal(first, firstRaise)
	}
	fixture.activityHead = "head-b"
	_, firstWithdrawal, _ := fixture.poll()
	fixture.activityHead = "head-a"
	_, secondRaise, second := fixture.poll()
	if len(second.ReviewAsks) != 2 || len(secondRaise) != 1 || secondRaise[0].Request.AfterAskID != first.LastReviewAskID ||
		secondRaise[0].RequestID != "github:I1.1:acme/app#7:human-review:head-a:reviewers:ai:after:"+first.LastReviewAskID || len(firstWithdrawal) != 1 {
		t.Fatal(second, secondRaise, firstWithdrawal)
	}
	delayed := firstWithdrawal[0].Request
	delayed.PollID = "delayed-poll"
	id := flow.HumanReviewWithdrawID(delayed.SliceID, delayed.AskIDs, delayed.TargetRepo, delayed.TargetNumber, delayed.TargetHead,
		delayed.ObservedState, delayed.Repo, delayed.Number, delayed.HeadSHA, delayed.ActivityHead, delayed.PollID)
	var out flow.Result
	if err := fixture.poller.Client.Post(t.Context(), "/v1/github/human-review-unready", id, delayed, &out); err != nil || len(out.Events) != 0 || out.Duplicate {
		t.Fatal(out, err)
	}
	fixture.engine.View(func(s *flow.State) {
		if sl := s.SliceView("I1.1"); !reflect.DeepEqual(sl.ReviewAsks, second.ReviewAsks) {
			t.Fatal(sl)
		}
	})
	fixture.activityHead = "head-b"
	_, secondWithdrawal, last := fixture.poll()
	if len(secondWithdrawal) != 1 || len(last.ReviewAsks) != 0 {
		t.Fatal(secondWithdrawal, last)
	}
	for index, action := range []github.Action{firstWithdrawal[0], secondWithdrawal[0]} {
		asks := []flow.Slice{first, second}[index].ReviewAsks
		ids := []string{asks[0].ID, asks[1].ID}
		pollID := fmt.Sprintf("poll-%d", 2+index*2)
		want := fmt.Sprintf("github:I1.1:human-review-unready:%s:target:acme/app#7@head-a:obs:open:acme/app#7@head-a:head-b:%s", strings.Join(ids, ","), pollID)
		if !reflect.DeepEqual(action.Request.AskIDs, ids) || action.Request.PollID != pollID || action.RequestID != want {
			t.Fatal(action, want)
		}
	}
}
