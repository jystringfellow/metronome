package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

type holdHealthSource struct {
	github.ReviewSource
	err error
}

func TestReviewHoldLineLocations(t *testing.T) {
	hold := &flow.ReviewHold{
		Kind: flow.ReviewHoldThreads, Reason: flow.ReviewThreadsReason, ThreadsCurrent: true,
		Threads: []flow.HeldThread{
			{ID: "T1", Path: "app.go", Line: 12, URL: "https://example.com/thread/1"},
			{ID: "T2"},
			{ID: "T3", Path: "other\nfile.go"},
		},
	}
	got := reviewHoldLine("I1.1", hold)
	for _, want := range []string{"app.go:12 https://example.com/thread/1", "  - T2", "other�file.go", "Reply to or resolve each unanswered review thread"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	hold.Kind, hold.Reason = flow.ReviewHoldPending, flow.ReviewPendingReason
	got = reviewHoldLine("I1.1", hold)
	if !strings.Contains(got, flow.ReviewPendingReason) || strings.Contains(got, "Reply to or resolve") || strings.Contains(got, "stale") {
		t.Fatal(got)
	}
}

func TestPollHealthReportsMergeHoldCountAndClearsIt(t *testing.T) {
	for _, failed := range []bool{false, true} {
		board := api.Board{
			Workstreams: []flow.WorkstreamView{{Name: "default", Merge: flow.MergeSettings{LandOlderFirst: true}}},
			Slices:      []flow.Slice{{ID: "I2.1", Workstream: "default", MergeHold: &flow.MergeHold{WaitsOnPR: 1}}},
		}
		if failed {
			board.Slices = append(board.Slices, flow.Slice{ID: "I3.1", Workstream: "default", Repo: "acme/app", Branch: "feature", Status: flow.SliceApproved})
		}
		client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: api.LocalHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/board" {
				t.Errorf("unexpected request: %s", r.URL.Path)
			}
			_ = json.NewEncoder(w).Encode(board)
		}))}
		app := &app{out: io.Discard, errOut: io.Discard}
		health := supervise.NewHealth(time.Now, nil)
		poller := github.Poller{Client: client, Source: github.GH{Run: func(context.Context, ...string) ([]byte, error) {
			return nil, errors.New("PR observation failed")
		}}}
		round := 0
		supervise.Run(t.Context(), []supervise.Loop{{Name: "poll", Kind: "github_poll", Every: time.Hour, Round: func(ctx context.Context) error {
			return app.pollOnce(ctx, poller)
		}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
			status := health.Snapshot().Loops[0]
			if round == 0 {
				if status.MergeHolds != 1 || !strings.Contains(status.Summary, "1 merge hold") || (status.State == "failing") != failed {
					t.Errorf("round with hold: %+v", status)
				}
				board.Slices = nil
				board.Workstreams[0].Merge.LandOlderFirst = false
				round++
				return nil
			}
			if status.MergeHolds != 0 || !strings.Contains(status.Summary, "0 merge holds") || status.State != "healthy" {
				t.Errorf("round without hold: %+v", status)
			}
			return context.Canceled
		}})
	}
}

func (*holdHealthSource) PRForBranch(context.Context, string, string) (*github.Snapshot, error) {
	return &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head-a", State: github.PROpen, HeadChecks: github.ChecksSuccess}, nil
}

func (source *holdHealthSource) Activity(context.Context, string, int) (*github.Activity, error) {
	if source.err != nil {
		return nil, source.err
	}
	return &github.Activity{HeadSHA: "head-a", Viewer: "example[bot]", Visibility: "PRIVATE", Threads: []github.Thread{
		{ID: "T1", Comments: []github.Comment{{ID: "C1", Author: github.Author{Login: "sam", Person: true}, Body: "Add a test", CreatedAt: time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)}}},
	}}, nil
}

func TestPollHealthReportsReviewHold(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	cfg := flow.DefaultConfig()
	cfg.WorkstreamDefaults.Review.FallbackApprovers = &[]string{"team"}
	cfg.WorkstreamDefaults.Review.QuietSeconds = new(7 * 24 * 3600)
	eng, err := flow.NewEngine(ctx, cfg, store.NewMemory(), clock)
	if err != nil {
		t.Fatal(err)
	}
	ok := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Example work", Owner: "pat",
		Slices: []flow.SliceSpec{{Title: "Example slice", Repo: "acme/app"}}}}))
	ok(eng.StartPlan(ctx, "pat", "", "default", "I1"))
	ok(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	ok(eng.Claim(ctx, "runner", "", "runner", "", "I1.1"))
	ok(eng.Submit(ctx, "runner", "", "R1", "example"))
	health := supervise.NewHealth(clock, nil)
	svc := api.NewService()
	svc.Health(health)
	svc.Ready(eng, nil)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: api.LocalHTTP(svc)}
	var output bytes.Buffer
	app := &app{client: client, out: &output, errOut: io.Discard, now: clock}
	source := &holdHealthSource{}
	poller := github.Poller{Client: client, Source: source, Reviews: source, Now: clock}
	loop := supervise.Loop{Name: "github poll", Kind: "github_poll", Every: time.Minute, Round: func(ctx context.Context) error {
		return app.pollOnce(ctx, poller)
	}}
	round := func() supervise.LoopStatus {
		t.Helper()
		supervise.Run(ctx, []supervise.Loop{loop}, supervise.Options{Now: clock, Health: health, Wait: func(context.Context, time.Duration) error {
			return context.Canceled
		}})
		var board api.Board
		if err := client.Get(ctx, "/v1/board", &board); err != nil || len(board.Loops) != 1 || board.Loops[0].Kind != "github_poll" {
			t.Fatal(board.Loops, err)
		}
		return board.Loops[0]
	}
	for index := 0; index < 2; index++ {
		if got := round(); got.State != "healthy" || !strings.Contains(got.Summary, "held: 1 on threads (I1.1)") || !got.NextRunAt.Equal(now.Add(time.Minute)) {
			t.Fatal(got)
		}
	}
	output.Reset()
	if err := app.board(ctx, nil); err != nil || !strings.Contains(output.String(), "I1.1: review held: a trusted review thread is unanswered (1 threads)") {
		t.Fatal(output.String(), err)
	}
	if !strings.Contains(output.String(), "  - T1") || !strings.Contains(output.String(), "Reply to or resolve each unanswered review thread") {
		t.Fatal(output.String())
	}
	for _, target := range []string{"I1", "I1.1"} {
		output.Reset()
		if err := app.status(ctx, []string{target}); err != nil || !strings.Contains(output.String(), "review held:") || !strings.Contains(output.String(), "  - T1") || !strings.Contains(output.String(), "Reply to or resolve each unanswered review thread") {
			t.Fatal(target, output.String(), err)
		}
	}
	now = now.Add(31 * time.Minute)
	source.err = errors.New("activity read failed")
	if got := round(); got.State != "failing" || got.Failures != 1 || !got.NextRunAt.Equal(now.Add(time.Second)) ||
		!strings.Contains(got.LastError, "held: 1 on unknown (I1.1: review activity unavailable); first:") {
		t.Fatal(got)
	}
	output.Reset()
	if err := app.board(ctx, nil); err != nil || !strings.Contains(output.String(), "stale thread evidence") || !strings.Contains(output.String(), "  - T1") || strings.Contains(output.String(), "Reply to or resolve each unanswered review thread") {
		t.Fatal(output.String(), err)
	}
	checkNoFlags := func() {
		t.Helper()
		var board api.Board
		if err := client.Get(ctx, "/v1/board", &board); err != nil || len(board.Flags) != 0 {
			t.Fatal(board.Flags, err)
		}
	}
	checkNoFlags()
	eng.View(func(state *flow.State) { state.Items["I1"].Owner = "" })
	source.err = nil
	output.Reset()
	if got := round(); got.State != "healthy" || !strings.Contains(got.Summary, "held: 1 on threads (I1.1 (ownerless))") ||
		!strings.Contains(output.String(), "no item owner can receive a reply ask") {
		t.Fatal(got, output.String())
	}
	checkNoFlags()
}

func TestPollHealthReportsRequiredChecksUnavailable(t *testing.T) {
	const notice = "required-check data unavailable for acme/app#7"
	for _, test := range []struct {
		name, summary  string
		activity, fail bool
	}{
		{name: "only unavailable", summary: "nothing new; " + notice},
		{name: "with activity", activity: true, summary: "recorded 1, 1 notes; " + notice},
		{name: "with independent error", fail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			board := api.Board{Slices: []flow.Slice{{ID: "I1.1", Repo: "acme/app", Branch: "metronome/I1.1", Status: flow.SliceInReview,
				PR: &flow.PR{Repo: "acme/app", Number: 7, HeadSHA: "aaa", ChecksRecorded: !test.activity, ChecksGreen: !test.activity}}}}
			if test.fail {
				board.Slices = append(board.Slices, flow.Slice{ID: "I2.1", Repo: "acme/app", Branch: "metronome/I2.1", Status: flow.SlicePROpen})
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/board":
					_ = json.NewEncoder(w).Encode(board)
				case "/v1/github/checks":
					_ = json.NewEncoder(w).Encode(flow.Result{Events: []flow.Event{{}}})
				default:
					t.Errorf("unexpected API path: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				switch {
				case args[1] == "graphql":
					return []byte(`{"errors":[{}]}`), nil
				case slices.Contains(args, "metronome/I2.1"):
					return nil, errors.New(strings.Repeat("snapshot read failed. ", 30))
				default:
					return []byte(`[{"number":7,"reviewDecision":"","headRefOid":"aaa","state":"OPEN","statusCheckRollup":[{"__typename":"StatusContext","context":"CI","state":"SUCCESS"}]}]`), nil
				}
			}}
			app := &app{out: io.Discard, errOut: io.Discard}
			poller := github.Poller{Client: &api.Client{BaseURL: server.URL, Actor: "github"}, Source: gh}
			health := supervise.NewHealth(time.Now, nil)
			supervise.Run(t.Context(), []supervise.Loop{{Name: "poll", Kind: "github", Every: time.Hour, Round: func(ctx context.Context) error {
				return app.pollOnce(ctx, poller)
			}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
			got := health.Snapshot().Loops[0]
			if test.fail {
				prefix := string([]rune(got.LastError)[:min(300, len([]rune(got.LastError)))])
				if got.State != "failing" || !strings.Contains(prefix, notice+"; first:") {
					t.Fatal(got)
				}
			} else if got.State != "healthy" || got.Summary != test.summary {
				t.Fatal(got)
			}
		})
	}
}

func TestReviewHoldStatusAndBoardGuidance(t *testing.T) {
	for _, command := range []string{"/metronome fix", "/example rework", ""} {
		for _, postCommand := range []bool{false, true} {
			threads := []flow.HeldThread{{ID: "T2", Path: "remaining.go", Line: 27, URL: "https://example.com/T2"}}
			reason := flow.ReviewThreadsReason
			if postCommand {
				reason = flow.ReviewThreadsAfterCommandReason(threads)
			}
			board := api.Board{Workstreams: []flow.WorkstreamView{{Name: "default", Review: flow.ReviewSettings{Command: command}}}, Items: []flow.Item{{ID: "I1", Workstream: "default", Status: flow.ItemExecuting}}, Slices: []flow.Slice{{ID: "I1.1", ItemID: "I1", Workstream: "default", Status: flow.SlicePROpen, ReviewHold: &flow.ReviewHold{Kind: flow.ReviewHoldThreads, Reason: reason, Threads: threads, ThreadsCurrent: true}}}}
			client := &api.Client{BaseURL: "http://example.com", HTTP: api.LocalHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/board" {
					_ = json.NewEncoder(w).Encode(board)
				} else if r.URL.Path == "/v1/events" {
					_ = json.NewEncoder(w).Encode([]flow.Event{})
				} else {
					t.Errorf("unexpected %s", r.URL.Path)
				}
			}))}
			for _, target := range []string{"I1", "I1.1", "board"} {
				var out bytes.Buffer
				app := &app{client: client, out: &out, now: time.Now}
				var err error
				if target == "board" {
					err = app.board(t.Context(), nil)
				} else {
					err = app.status(t.Context(), []string{target})
				}
				if err != nil {
					t.Fatal(err)
				}
				text := out.String()
				for _, want := range []string{"I1.1: review held: " + reason, "remaining.go:27", "https://example.com/T2", flow.ReviewHoldReleaseHint(command)} {
					if !strings.Contains(text, want) {
						t.Fatalf("%s missing %q in %s", target, want, text)
					}
				}
				if strings.Contains(text, "or post ") != (command != "") {
					t.Fatal(text)
				}
			}
		}
	}
}
