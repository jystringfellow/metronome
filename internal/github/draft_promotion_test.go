package github_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

type fakePromoter struct {
	snap            *github.Snapshot
	converted       bool
	keepDraft       bool
	historyErr      error
	markErr         error
	histories, mark int
}

func (f *fakePromoter) DraftHistory(_ context.Context, repo string, number int) (bool, error) {
	f.histories++
	return f.converted, f.historyErr
}

func (f *fakePromoter) MarkReadyForReview(_ context.Context, repo string, number int) error {
	f.mark++
	if f.markErr != nil {
		return f.markErr
	}
	if !f.keepDraft {
		f.snap.Draft = false
	}
	return nil
}

func greenDraft() *github.Snapshot {
	return &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "aaa", Draft: true, State: github.PROpen, HeadChecks: github.ChecksSuccess}
}

func promoteDraftPoller(t *testing.T, policy string, snap *github.Snapshot, drafts github.DraftPromoter) (*flow.Engine, func() github.PollResult) {
	t.Helper()
	eng, err := flow.NewEngine(context.Background(), operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, eng)
	r, err := eng.SetReviewSettings(context.Background(), "operator", "", "default", flow.PartialReviewSettings{PromoteDrafts: &policy})
	must(t, r, err)
	p := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}},
		Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: settledReviews(snap),
		Drafts: drafts, DraftPromotions: &github.DraftPromotionTracker{},
	}
	return eng, func() github.PollResult {
		t.Helper()
		res, err := p.Once(context.Background())
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("poll error: %v, errors: %v", err, res.Errors)
		}
		return res
	}
}

func TestPromoteDraftOnGreenAtRecordedHead(t *testing.T) {
	snap := greenDraft()
	promoter := &fakePromoter{snap: snap}
	eng, poll := promoteDraftPoller(t, flow.PromoteDraftsChecksGreen, snap, promoter)
	res := poll()
	wantRecorded(t, res, "pr-opened", "checks")
	if promoter.histories != 1 || promoter.mark != 1 {
		t.Fatalf("history %d, mark %d", promoter.histories, promoter.mark)
	}
	if sl := slice(t, eng); sl.Status != flow.SlicePROpen || !sl.PR.ChecksGreen {
		t.Fatalf("after promotion: %+v", sl)
	}
	res = poll()
	wantRecorded(t, res, "ready-for-review")
	if sl := slice(t, eng); sl.Status != flow.SliceInReview {
		t.Fatalf("after the non-draft poll: %+v", sl)
	}
	var readyEvents int
	for _, event := range eng.EventsAfter(0, 0) {
		if event.Type == flow.EvPRReadyForReview {
			readyEvents++
		}
	}
	if readyEvents != 1 || promoter.mark != 1 {
		t.Fatalf("ready events %d, mark %d", readyEvents, promoter.mark)
	}
}

func TestPromoteDraftWaitsForGreenChecks(t *testing.T) {
	for _, checks := range []github.Checks{github.ChecksFailure, github.ChecksPending, github.ChecksNone, ""} {
		t.Run(string(checks), func(t *testing.T) {
			snap := greenDraft()
			snap.HeadChecks = checks
			promoter := &fakePromoter{snap: snap}
			eng, poll := promoteDraftPoller(t, flow.PromoteDraftsChecksGreen, snap, promoter)
			poll()
			poll()
			if promoter.histories != 0 || promoter.mark != 0 {
				t.Fatalf("history %d, mark %d", promoter.histories, promoter.mark)
			}
			if sl := slice(t, eng); sl.PR != nil && sl.PR.ChecksGreen {
				t.Fatalf("recorded green: %+v", sl.PR)
			}
		})
	}
}

func TestPromoteDraftNeverAfterConvertToDraft(t *testing.T) {
	snap := greenDraft()
	promoter := &fakePromoter{snap: snap, converted: true}
	eng, poll := promoteDraftPoller(t, flow.PromoteDraftsChecksGreen, snap, promoter)
	poll()
	poll()
	if promoter.histories != 1 || promoter.mark != 0 {
		t.Fatalf("history %d, mark %d", promoter.histories, promoter.mark)
	}
	snap.HeadSHA = "bbb"
	poll()
	poll()
	if promoter.histories != 2 || promoter.mark != 0 || !snap.Draft {
		t.Fatalf("promoted a PR moved back to draft: history %d, mark %d", promoter.histories, promoter.mark)
	}
	if sl := slice(t, eng); sl.Status != flow.SlicePROpen {
		t.Fatalf("slice moved: %+v", sl)
	}
}

func TestPromoteDraftHistoryErrorHoldsWithNote(t *testing.T) {
	snap := greenDraft()
	promoter := &fakePromoter{snap: snap, historyErr: errors.New("timeline truncated")}
	_, poll := promoteDraftPoller(t, flow.PromoteDraftsChecksGreen, snap, promoter)
	res := poll()
	if promoter.mark != 0 || !strings.Contains(strings.Join(res.Notes, "\n"), "I1.1: draft promotion held: timeline unavailable: timeline truncated") {
		t.Fatalf("mark %d, notes %v", promoter.mark, res.Notes)
	}
}

func TestPromoteDraftOffMatchesNoPromoter(t *testing.T) {
	run := func(drafts github.DraftPromoter) [][]string {
		snap := greenDraft()
		_, poll := promoteDraftPoller(t, flow.PromoteDraftsOff, snap, drafts)
		var rounds [][]string
		for range 3 {
			var events []string
			for _, action := range poll().Recorded {
				events = append(events, action.Event)
			}
			rounds = append(rounds, events)
		}
		return rounds
	}
	promoter := &fakePromoter{snap: greenDraft()}
	off := run(promoter)
	if promoter.histories != 0 || promoter.mark != 0 {
		t.Fatalf("history %d, mark %d", promoter.histories, promoter.mark)
	}
	if without := run(nil); !reflect.DeepEqual(off, without) {
		t.Fatalf("off recorded %v, no promoter recorded %v", off, without)
	}
}

func TestPromoteDraftFailureIsANoteAndRetriedNextRound(t *testing.T) {
	snap := greenDraft()
	promoter := &fakePromoter{snap: snap, markErr: errors.New("Resource not accessible by integration")}
	eng, poll := promoteDraftPoller(t, flow.PromoteDraftsChecksGreen, snap, promoter)
	res := poll()
	if promoter.mark != 1 || !strings.Contains(strings.Join(res.Notes, "\n"), "I1.1: draft promotion failed: Resource not accessible by integration") {
		t.Fatalf("mark %d, notes %v", promoter.mark, res.Notes)
	}
	poll()
	if promoter.mark != 2 {
		t.Fatalf("a failed key was not retried on the next round: mark %d", promoter.mark)
	}
	promoter.markErr = nil
	promoter.keepDraft = true
	poll()
	poll()
	poll()
	if promoter.mark != 3 {
		t.Fatalf("a key that succeeded was called again: mark %d", promoter.mark)
	}
	if sl := slice(t, eng); sl.Status != flow.SlicePROpen {
		t.Fatalf("slice moved without GitHub reporting the PR ready: %+v", sl)
	}
}

func TestPromoteDraftGHGraphQL(t *testing.T) {
	var calls []string
	responses := []string{
		`{"data":{"repository":{"pullRequest":{"timelineItems":{"totalCount":0}}}}}`,
		`{"data":{"repository":{"pullRequest":{"timelineItems":{"totalCount":2}}}}}`,
		`{"data":{"repository":{"pullRequest":{"id":"PR_node"}}}}`,
		`{"data":{"markPullRequestReadyForReview":{"pullRequest":{"isDraft":false}}}}`,
		`{"data":{"repository":{"pullRequest":{"id":"PR_node"}}}}`,
		`{"data":{"markPullRequestReadyForReview":{"pullRequest":{"isDraft":true}}}}`,
		`{"data":{"repository":{"pullRequest":null}}}`,
	}
	gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		response := responses[0]
		responses = responses[1:]
		return []byte(response), nil
	}}
	ctx := context.Background()
	if converted, err := gh.DraftHistory(ctx, "acme/app", 7); err != nil || converted {
		t.Fatal(converted, err)
	}
	if converted, err := gh.DraftHistory(ctx, "acme/app", 7); err != nil || !converted {
		t.Fatal(converted, err)
	}
	if err := gh.MarkReadyForReview(ctx, "acme/app", 7); err != nil {
		t.Fatal(err)
	}
	if err := gh.MarkReadyForReview(ctx, "acme/app", 7); err == nil {
		t.Fatal("accepted a mutation that left the PR a draft")
	}
	if _, err := gh.DraftHistory(ctx, "acme/app", 7); err == nil {
		t.Fatal("accepted a missing timeline")
	}
	if !strings.Contains(calls[0], "timelineItems(itemTypes:[CONVERT_TO_DRAFT_EVENT]){totalCount}") || !strings.Contains(calls[0], "owner=acme") || !strings.Contains(calls[0], "name=app") || !strings.Contains(calls[0], "number=7") {
		t.Fatal(calls[0])
	}
	if !strings.Contains(calls[3], "markPullRequestReadyForReview(input:{pullRequestId:$id})") || !strings.Contains(calls[3], "id=PR_node") {
		t.Fatal(calls[3])
	}
}
