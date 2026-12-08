package github_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/store"
)

type droppedPRSource struct {
	github.Source
	t     *testing.T
	reads int
}

func (source *droppedPRSource) PRForBranch(ctx context.Context, repo, branch string) (*github.Snapshot, error) {
	if branch == "metronome/I1.1" {
		source.t.Fatal("read dropped PR")
	}
	source.reads++
	return source.Source.PRForBranch(ctx, repo, branch)
}

type droppedPRReviews struct {
	*fakeReviews
	t *testing.T
}

func (source droppedPRReviews) Activity(ctx context.Context, repo string, number int) (*github.Activity, error) {
	if number == 7 {
		source.t.Fatal("read review activity for dropped PR")
	}
	return source.fakeReviews.Activity(ctx, repo, number)
}

func TestPollDroppedPRIsKnownAndUntouched(t *testing.T) {
	eng := discoveryEngineWithConfig(t, operatedConfig(), nil,
		flow.SliceSpec{Title: "Drop", Repo: "acme/app"}, flow.SliceSpec{Title: "Keep", Repo: "acme/app"})
	ok := func(result flow.Result, err error) { t.Helper(); must(t, result, err) }
	ok(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "old"))
	ok(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "old", true))
	ok(eng.ReadyForReview(t.Context(), "github", "", "I1.1"))
	ok(eng.ReviewRework(t.Context(), "github", "", "I1.1", "old", "command", "pat", []flow.ReviewComment{{Kind: "thread", ID: "T1", Author: "pat", Text: "Add tests"}}))
	claimed, err := eng.Claim(t.Context(), "runner", "", "runner", "", "I1.1")
	ok(claimed, err)
	claim, found := flow.ClaimFrom(claimed)
	if !found {
		t.Fatal("missing claim")
	}
	ok(eng.Submit(t.Context(), "runner", "", claim.RunID, "metronome/I1.1", []flow.ReviewReply{{Comment: "T1", Addressed: true, Note: "Added tests"}}))
	ok(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "head"))
	eng.View(func(st *flow.State) {
		if len(st.Slices["I1.1"].PendingReplies) == 0 {
			t.Fatal("fixture must have pending replies before dropping")
		}
	})
	ok(eng.DropSlice(t.Context(), "pat", "", "I1.1", "Refile"))
	ok(eng.SetAdoptLabel(t.Context(), "operator", "", "default", "adopt"))
	ok(eng.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{{Ref: "ACME-2", Title: "Existing PR", Owner: "pat", PRs: []string{"acme/app#7"}}}))
	var before flow.Slice
	eng.View(func(st *flow.State) {
		before = st.SliceView("I1.1")
		if st.Items["I1"].Status != flow.ItemExecuting {
			t.Fatal("fixture must retain live parent")
		}
	})
	dropped := openAdoptionPR(7, "adopt")
	dropped.Mergeable, dropped.MergeState = "CONFLICTING", "DIRTY"
	dropped.HeadChecks, dropped.ReviewsIncomplete = github.ChecksFailure, true
	dropped.Reviews = []github.Review{{Author: "pat", State: github.ReviewChangesRequested, CommitSHA: dropped.HeadSHA}}
	adopt := &adoptionSource{prs: map[int]*github.PullRequest{7: dropped}, reads: map[int]int{}, errs: map[int]error{}}
	live := &github.Snapshot{Repo: "acme/app", Number: 8, State: github.PROpen, HeadSHA: "head", HeadChecks: github.ChecksPending}
	source := &droppedPRSource{Source: fakeGitHub{"acme/app metronome/I1.1": &dropped.Snapshot, "acme/app metronome/I1.2": live}, t: t}
	reviews := droppedPRReviews{fakeReviews: settledReviews(live), t: t}
	handler := api.Handler(eng)
	var posts []string
	poller := github.Poller{Source: source, Adopt: adopt, AdoptRepos: []string{"acme/app"}, Reviews: reviews,
		Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				posts = append(posts, r.URL.Path)
				if r.URL.Path == "/v1/github/adopt" {
					t.Fatal("re-adopted dropped PR")
				}
				body, err := r.GetBody()
				if err != nil {
					t.Fatal(err)
				}
				defer body.Close()
				var req api.GitHubRequest
				if err := json.NewDecoder(body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				if req.SliceID == "I1.1" || req.Number == 7 {
					t.Fatal("wrote dropped PR update", r.URL.Path, req)
				}
			}
			handler.ServeHTTP(w, r)
		})}}}}
	result, err := poller.Once(t.Context())
	if err != nil || len(result.Errors) != 0 || source.reads != 1 || adopt.reads[7] != 1 || len(posts) == 0 {
		t.Fatal(result, err, source.reads, adopt.reads, posts)
	}
	if !strings.Contains(strings.Join(result.Notes, "\n"), "already follows") {
		t.Fatal("source reference was not recognized as known", result.Notes)
	}
	eng.View(func(st *flow.State) {
		if !reflect.DeepEqual(st.SliceView("I1.1"), before) || len(st.Slices) != 2 || st.Slices["I1.2"].PR == nil {
			t.Fatal("poll changed dropped slice or skipped live sibling")
		}
	})
	if reviews.threadPosts != 0 || reviews.conversationPosts != 0 || reviews.resolutions != 0 {
		t.Fatal("posted dropped PR replies")
	}
}

func TestPollDroppedPRLookupDiagnostics(t *testing.T) {
	for _, mode := range []string{"unavailable", "missing", "error", "wrong number", "wrong repo", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			eng := discoveryEngine(t, flow.SliceSpec{Title: "Dropped", Repo: "acme/app"})
			r, err := eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 57, "abc")
			must(t, r, err)
			r, err = eng.DropSlice(t.Context(), "pat", "", "I1.1", "")
			must(t, r, err)
			pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 57, State: github.PRMerged}}
			source := &adoptionSource{prs: map[int]*github.PullRequest{57: pr}, reads: map[int]int{}, errs: map[int]error{}}
			switch mode {
			case "missing":
				delete(source.prs, 57)
			case "error":
				source.errs[57] = fmt.Errorf("unavailable")
			case "wrong number":
				pr.Number = 58
			case "wrong repo":
				pr.Repo = "acme/other"
			case "unknown":
				pr.State = "UNKNOWN"
			}
			poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}}
			if mode != "unavailable" {
				poller.Adopt = source
			}
			seq := eng.LastSeq()
			for i := 0; i < 2; i++ {
				res, err := poller.Once(t.Context())
				if err != nil || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "I1.1 retained PR acme/app#57") || eng.LastSeq() != seq {
					t.Fatal(res, err)
				}
			}
		})
	}
}

func TestPollDroppedPRLostAcknowledgement(t *testing.T) {
	cfg := operatedConfig()
	cfg.CriteriaSyncActor = "github"
	cfg.Forks = map[string]string{"acme/app": "example/app"}
	storage := store.NewMemory()
	eng := discoveryEngineWithStore(t, cfg, storage, nil, flow.SliceSpec{Title: "Dropped", Repo: "acme/app"})
	r, err := eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 57, "abc")
	must(t, r, err)
	r, err = eng.DropSlice(t.Context(), "pat", "", "I1.1", "")
	must(t, r, err)
	source := &adoptionSource{prs: map[int]*github.PullRequest{57: {Snapshot: github.Snapshot{Repo: "acme/app", Number: 57, State: github.PRMerged}}}, reads: map[int]int{}}
	lost := false
	posts := 0
	handler := api.Handler(eng)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
		if r.Method == http.MethodPost && r.URL.Path == "/v1/github/dropped-pr-merged" {
			lost = true
			posts++
		}
	})}}}
	original := client.HTTP.Transport
	client.HTTP.Transport = droppedPRTransport(func(r *http.Request) (*http.Response, error) {
		response, err := original.RoundTrip(r)
		if lost && r.Method == http.MethodPost {
			if response != nil {
				response.Body.Close()
			}
			return nil, fmt.Errorf("acknowledgement lost")
		}
		return response, err
	})
	poller := github.Poller{Client: client, Adopt: source}
	res, err := poller.Once(t.Context())
	if err != nil || !lost || len(res.Errors) != 1 {
		t.Fatal(res, err)
	}
	seq := eng.LastSeq()
	eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	client.HTTP.Transport = handlerTransport{api.Handler(eng)}
	reads := source.reads[57]
	res, err = poller.Once(t.Context())
	if err != nil || len(res.Errors) > 0 || eng.LastSeq() != seq || len(res.Notes) != 0 || source.reads[57] != reads || posts != 1 {
		t.Fatal(res, err)
	}
}

type droppedPRTransport func(*http.Request) (*http.Response, error)

func (f droppedPRTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPollDroppedPRDuplicateAcknowledgementIsQuiet(t *testing.T) {
	eng := discoveryEngine(t, flow.SliceSpec{Title: "Dropped", Repo: "acme/app"})
	r, err := eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 57, "abc")
	must(t, r, err)
	r, err = eng.DropSlice(t.Context(), "pat", "", "I1.1", "")
	must(t, r, err)
	observation := flow.DroppedPRObservation{SliceID: "I1.1", Repo: "acme/app", Number: 57}
	r, err = eng.DroppedPRMerged(t.Context(), "github", flow.DroppedPRMergedID(observation), observation)
	must(t, r, err)
	handler := api.Handler(eng)
	transport := &countingTransport{handlerTransport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/board" {
			handler.ServeHTTP(w, r)
			return
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		var board api.Board
		if err := json.Unmarshal(recorder.Body.Bytes(), &board); err != nil {
			t.Fatal(err)
		}
		for i := range board.Slices {
			board.Slices[i].DroppedPRMerged = nil
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(board); err != nil {
			t.Fatal(err)
		}
	})}}
	source := &adoptionSource{prs: map[int]*github.PullRequest{57: {Snapshot: github.Snapshot{Repo: "acme/app", Number: 57, State: github.PRMerged}}}, reads: map[int]int{}}
	poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: transport}}, Adopt: source}
	seq := eng.LastSeq()
	res, err := poller.Once(t.Context())
	if err != nil || len(res.Errors) != 0 || len(res.Notes) != 0 || source.reads[57] != 1 || transport.posts != 1 || eng.LastSeq() != seq {
		t.Fatal(res, err, source.reads, transport.posts)
	}
}

// droppedPollFixture uses the public board shape without adding tracker state to it.
func droppedPollFixture(t *testing.T, slices ...flow.Slice) github.Poller {
	t.Helper()
	return github.Poller{DroppedPRs: &github.DroppedPRTracker{}, Client: &api.Client{
		BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: droppedPRTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.URL.Path != "/v1/board" {
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			recorder := httptest.NewRecorder()
			if err := json.NewEncoder(recorder).Encode(api.Board{Slices: slices}); err != nil {
				t.Fatal(err)
			}
			return recorder.Result(), nil
		})}}}
}

func droppedSlice(id, repo string, number int) flow.Slice {
	return flow.Slice{ID: id, ItemID: "I1", Status: flow.SliceDropped, PR: &flow.PR{Repo: repo, Number: number}}
}

func TestPollDroppedPRRepositoryErrors(t *testing.T) {
	for _, repositoryError := range []bool{true, false} {
		t.Run(fmt.Sprint(repositoryError), func(t *testing.T) {
			source := &adoptionSource{prs: map[int]*github.PullRequest{3: {Snapshot: github.Snapshot{Repo: "acme/other", Number: 3, State: github.PROpen}}}, reads: map[int]int{}, errs: map[int]error{}}
			lookupErr := fmt.Errorf("lookup failed")
			if repositoryError {
				lookupErr = fmt.Errorf("installation lookup: %w", githubapp.ErrNotInstalled)
			}
			source.errs[1], source.errs[2] = lookupErr, lookupErr
			poller := droppedPollFixture(t, droppedSlice("I1.1", "acme/app", 1), droppedSlice("I1.2", "ACME/APP", 2), droppedSlice("I1.3", "acme/other", 3))
			poller.Adopt = source
			for round := 1; round <= 2; round++ {
				res, err := poller.Once(t.Context())
				want := 2
				if repositoryError {
					want = 1
				}
				if err != nil || len(res.Errors) != want || source.reads[1]+source.reads[2] != round*want || source.reads[3] != round {
					t.Fatal(res, err, source.reads)
				}
				if !repositoryError {
					for _, diagnostic := range res.Errors {
						if !strings.Contains(diagnostic, "I1: dropped slice I1.") || !strings.Contains(diagnostic, "retained PR") {
							t.Fatal(diagnostic)
						}
					}
				}
			}
		})
	}
}

func TestPollDroppedPRClosedBackoffAndRetirement(t *testing.T) {
	for _, configuredWindow := range []time.Duration{0, time.Minute, 7 * 24 * time.Hour} {
		window := configuredWindow
		if window == 0 {
			window = github.DefaultDroppedPRClosedWindow
		}
		t.Run(configuredWindow.String(), func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			start := now
			source := &adoptionSource{prs: map[int]*github.PullRequest{7: {Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, State: github.PRClosed}}}, reads: map[int]int{}}
			poller := droppedPollFixture(t, droppedSlice("I1.1", "acme/app", 7))
			poller.Adopt, poller.Now, poller.DroppedPRClosedWindow = source, func() time.Time { return now }, configuredWindow
			round := func(want int) {
				t.Helper()
				res, err := poller.Once(t.Context())
				if err != nil || len(res.Errors) != 0 || source.reads[7] != want {
					t.Fatal(now, res, err, source.reads)
				}
			}
			round(1)
			reads := 1
			for delay := 5 * time.Minute; now.Before(start.Add(window)); {
				next := now.Add(delay)
				if next.After(start.Add(window)) {
					next = start.Add(window)
				}
				now = next.Add(-time.Second)
				round(reads)
				now = next
				reads++
				round(reads)
				delay *= 2
				if delay > 24*time.Hour {
					delay = 24 * time.Hour
				}
			}
			for range 3 {
				now = now.Add(30 * 24 * time.Hour)
				round(reads)
			}
			// A new process may read again, but an old timestamp can retire at once.
			source.prs[7].ClosedAt = start
			poller.DroppedPRs = &github.DroppedPRTracker{}
			round(reads + 1)
			now = now.Add(time.Hour)
			round(reads + 1)
		})
	}
}

func TestPollDroppedPRTimestampBaseline(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name            string
		closed, updated time.Time
		remaining       time.Duration
	}{
		{"closed", start.Add(-50 * time.Minute), time.Time{}, 10 * time.Minute},
		{"updated", time.Time{}, start.Add(-50 * time.Minute), 10 * time.Minute},
		{"latest updated", start.Add(-2 * time.Hour), start.Add(-50 * time.Minute), 10 * time.Minute},
		{"latest closed", start.Add(-50 * time.Minute), start.Add(-2 * time.Hour), 10 * time.Minute},
		{"stale", start.Add(-2 * time.Hour), time.Time{}, 0},
		{"boundary", start.Add(-time.Hour), time.Time{}, 0},
		{"absent", time.Time{}, time.Time{}, time.Hour},
		{"future", start.Add(time.Hour), time.Time{}, time.Hour},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := start
			pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, State: github.PRClosed, ClosedAt: test.closed, UpdatedAt: test.updated}}
			source := &adoptionSource{prs: map[int]*github.PullRequest{7: pr}, reads: map[int]int{}}
			poller := droppedPollFixture(t, droppedSlice("I1.1", "acme/app", 7))
			poller.Adopt, poller.Now, poller.DroppedPRClosedWindow = source, func() time.Time { return now }, time.Hour
			for elapsed := time.Duration(0); elapsed <= 3*time.Hour; elapsed += time.Minute {
				now = start.Add(elapsed)
				before := source.reads[7]
				res, err := poller.Once(t.Context())
				if err != nil || len(res.Errors) != 0 {
					t.Fatal(res, err)
				}
				if elapsed == test.remaining && before+1 != source.reads[7] {
					t.Fatal("missing final confirmation", elapsed, source.reads)
				}
				if elapsed > test.remaining && source.reads[7] != before {
					t.Fatal("read after retirement", elapsed, source.reads)
				}
			}
		})
	}
}

func TestPollDroppedPRReopenAndTimestampAdvance(t *testing.T) {
	for _, reopen := range []bool{false, true} {
		t.Run(fmt.Sprint(reopen), func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, State: github.PRClosed, ClosedAt: now}}
			source := &adoptionSource{prs: map[int]*github.PullRequest{7: pr}, reads: map[int]int{}}
			poller := droppedPollFixture(t, droppedSlice("I1.1", "acme/app", 7))
			poller.Adopt, poller.Now, poller.DroppedPRClosedWindow = source, func() time.Time { return now }, 10*time.Minute
			round := func(want int) {
				t.Helper()
				res, err := poller.Once(t.Context())
				if err != nil || len(res.Errors) != 0 || source.reads[7] != want {
					t.Fatal(res, err, source.reads)
				}
			}
			round(1)
			now = now.Add(5 * time.Minute)
			if reopen {
				pr.State = github.PROpen
			} else {
				pr.UpdatedAt = now
			}
			round(2)
			if reopen {
				now = now.Add(time.Second)
				round(3) // Open PRs continue normal polling.
				pr.State, pr.ClosedAt = github.PRClosed, now
				round(4)
			}
			before := source.reads[7]
			now = now.Add(5 * time.Minute)
			round(before + 1)
			now = now.Add(5 * time.Minute)
			round(before + 2)
			now = now.Add(time.Hour)
			round(before + 2)
		})
	}
}

func TestPollDroppedPRLookupFailuresNeverRetire(t *testing.T) {
	for _, mode := range []string{"error", "nil", "identity", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, State: github.PRClosed}}
			source := &adoptionSource{prs: map[int]*github.PullRequest{7: pr}, reads: map[int]int{}, errs: map[int]error{}}
			poller := droppedPollFixture(t, droppedSlice("I1.1", "acme/app", 7))
			poller.Adopt, poller.Now, poller.DroppedPRClosedWindow = source, func() time.Time { return now }, 10*time.Minute
			if res, err := poller.Once(t.Context()); err != nil || len(res.Errors) != 0 {
				t.Fatal(res, err)
			}
			switch mode {
			case "error":
				source.errs[7] = fmt.Errorf("temporary failure")
			case "nil":
				source.prs[7] = nil
			case "identity":
				pr.Number = 8
			case "unknown":
				pr.State = "UNKNOWN"
			}
			for i := 2; i <= 4; i++ {
				now = now.Add(5 * time.Minute)
				res, err := poller.Once(t.Context())
				if err != nil || len(res.Errors) != 1 || source.reads[7] != i {
					t.Fatal(res, err, source.reads)
				}
			}
			source.errs[7], source.prs[7] = nil, pr
			pr.Number, pr.State = 7, github.PROpen
			for i := 5; i <= 6; i++ {
				res, err := poller.Once(t.Context())
				if err != nil || len(res.Errors) != 0 || source.reads[7] != i {
					t.Fatal(res, err, source.reads)
				}
			}
		})
	}
}

func TestPollDroppedPRTrackerSharedConcurrently(t *testing.T) {
	tracker := &github.DroppedPRTracker{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			source := &adoptionSource{prs: map[int]*github.PullRequest{7: {Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, State: github.PRClosed}}}, reads: map[int]int{}}
			poller := droppedPollFixture(t, droppedSlice("I1.1", "acme/app", 7))
			poller.Adopt, poller.DroppedPRs = source, tracker
			for range 10 {
				if res, err := poller.Once(t.Context()); err != nil || len(res.Errors) != 0 {
					t.Error(res, err)
				}
			}
		})
	}
	wg.Wait()
}

func TestPollDroppedPRTrackerIdentityIsolation(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker := &github.DroppedPRTracker{}
	for _, sl := range []flow.Slice{
		droppedSlice("I1.1", "acme/app", 7),
		droppedSlice("I1.2", "acme/app", 7),
		droppedSlice("I1.1", "acme/app", 8),
		droppedSlice("I1.1", "acme/other", 7),
	} {
		source := &adoptionSource{prs: map[int]*github.PullRequest{sl.PR.Number: {Snapshot: github.Snapshot{Repo: sl.PR.Repo, Number: sl.PR.Number, State: github.PRClosed, ClosedAt: now.Add(-24 * time.Hour)}}}, reads: map[int]int{}}
		poller := droppedPollFixture(t, sl)
		poller.Adopt, poller.DroppedPRs, poller.Now, poller.DroppedPRClosedWindow = source, tracker, func() time.Time { return now }, time.Hour
		for range 2 {
			res, err := poller.Once(t.Context())
			if err != nil || len(res.Errors) != 0 || source.reads[sl.PR.Number] != 1 {
				t.Fatal(sl, res, err, source.reads)
			}
		}
	}
}

func TestPollDroppedPRMergeAfterReopen(t *testing.T) {
	eng := discoveryEngine(t, flow.SliceSpec{Title: "Dropped", Repo: "acme/app"})
	r, err := eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "abc")
	must(t, r, err)
	r, err = eng.DropSlice(t.Context(), "pat", "", "I1.1", "")
	must(t, r, err)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, State: github.PRClosed}}
	source := &adoptionSource{prs: map[int]*github.PullRequest{7: pr}, reads: map[int]int{}}
	poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Adopt: source, DroppedPRs: &github.DroppedPRTracker{}, Now: func() time.Time { return now }}
	for _, state := range []github.PRState{github.PRClosed, github.PROpen, github.PRMerged} {
		pr.State = state
		res, err := poller.Once(t.Context())
		if err != nil || len(res.Errors) != 0 {
			t.Fatal(res, err)
		}
		if state == github.PRMerged && (len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "merged on GitHub")) {
			t.Fatal(res)
		}
		now = now.Add(5 * time.Minute)
	}
	reads := source.reads[7]
	if res, err := poller.Once(t.Context()); err != nil || len(res.Errors) != 0 || source.reads[7] != reads {
		t.Fatal(res, err, source.reads)
	}
}

func TestPollDroppedPRMergedThenRenamedIsQuiet(t *testing.T) {
	cfg := operatedConfig()
	cfg.CriteriaSyncActor = "github"
	storage := store.NewMemory()
	eng := discoveryEngineWithStore(t, cfg, storage, nil, flow.SliceSpec{Title: "Dropped", Repo: "acme/app"})
	r, err := eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 57, "abc")
	must(t, r, err)
	r, err = eng.DropSlice(t.Context(), "pat", "", "I1.1", "")
	must(t, r, err)
	source := &adoptionSource{prs: map[int]*github.PullRequest{57: {Snapshot: github.Snapshot{Repo: "acme/app", Number: 57, State: github.PRMerged}}}, reads: map[int]int{}}
	transport := &countingTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: transport}}
	poller := github.Poller{Client: client, Adopt: source}
	seq := eng.LastSeq()
	result, err := poller.Once(t.Context())
	if err != nil || len(result.Errors) != 0 || len(result.Notes) != 1 || source.reads[57] != 1 || transport.posts != 1 {
		t.Fatal(result, err, source.reads, transport.posts)
	}
	asks := 0
	for _, ev := range eng.EventsAfter(seq, 100) {
		if ev.Type == flow.EvFlagRaised {
			asks++
		}
	}
	if asks != 1 {
		t.Fatal("expected one reconciliation ask", asks)
	}
	r, err = eng.RenameRepo(t.Context(), "operator", "", "acme/app", "Acme/NewApp")
	must(t, r, err)
	source.prs[57].Repo = "Acme/NewApp"
	eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	var flagsBefore []byte
	eng.View(func(s *flow.State) {
		sl := s.Slices["I1.1"]
		want := flow.DroppedPRObservation{SliceID: sl.ID, Repo: "Acme/NewApp", Number: 57}
		if sl.PR.Repo != want.Repo || sl.DroppedPRMerged == nil || *sl.DroppedPRMerged != want {
			t.Fatal("renamed observation lost across restart", sl)
		}
		flagsBefore, err = json.Marshal(s.Flags)
		if err != nil {
			t.Fatal(err)
		}
	})
	posts := 0
	handler := api.Handler(eng)
	client.HTTP.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
		}
		handler.ServeHTTP(w, r)
	})}
	seq = eng.LastSeq()
	result, err = poller.Once(t.Context())
	if err != nil || len(result.Errors) != 0 || len(result.Notes) != 0 || source.reads[57] != 1 || posts != 0 || eng.LastSeq() != seq {
		t.Fatal(result, err, source.reads, posts)
	}
	eng.View(func(s *flow.State) {
		flagsAfter, err := json.Marshal(s.Flags)
		if err != nil || string(flagsAfter) != string(flagsBefore) {
			t.Fatal("post-rename poll changed reconciliation asks", err)
		}
	})
}

func TestPollDroppedPRRenamedCaseIdentity(t *testing.T) {
	for _, test := range []struct {
		name, repo string
		number     int
		wantError  bool
	}{
		{"case variant", "acme/newapp", 57, false},
		{"wrong repo", "acme/other", 57, true},
		{"wrong number", "acme/newapp", 58, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := operatedConfig()
			cfg.CriteriaSyncActor = "github"
			eng := discoveryEngineWithStore(t, cfg, store.NewMemory(), nil, flow.SliceSpec{Title: "Dropped", Repo: "acme/app"})
			r, err := eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 57, "abc")
			must(t, r, err)
			r, err = eng.DropSlice(t.Context(), "pat", "", "I1.1", "")
			must(t, r, err)
			r, err = eng.RenameRepo(t.Context(), "operator", "", "acme/app", "Acme/NewApp")
			must(t, r, err)
			source := &adoptionSource{prs: map[int]*github.PullRequest{57: {Snapshot: github.Snapshot{Repo: test.repo, Number: test.number, State: github.PRMerged}}}, reads: map[int]int{}}
			transport := &countingTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
			poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: transport}}, Adopt: source}
			seq := eng.LastSeq()
			result, err := poller.Once(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if test.wantError {
				if len(result.Errors) != 1 || !strings.Contains(result.Errors[0], "different identity") || transport.posts != 0 || eng.LastSeq() != seq {
					t.Fatal(result)
				}
				return
			}
			if len(result.Errors) != 0 || len(result.Notes) != 1 || transport.posts != 1 {
				t.Fatal(result, transport.posts)
			}
			eng.View(func(s *flow.State) {
				want := flow.DroppedPRObservation{SliceID: "I1.1", Repo: "Acme/NewApp", Number: 57}
				if s.Slices["I1.1"].DroppedPRMerged == nil || *s.Slices["I1.1"].DroppedPRMerged != want {
					t.Fatal(s.Flags)
				}
			})
			flags := 0
			for _, event := range eng.EventsAfter(seq, 100) {
				if event.Type == flow.EvFlagRaised {
					flags++
				}
			}
			if flags != 1 {
				t.Fatal("expected one reconciliation flag", flags)
			}
			seq = eng.LastSeq()
			result, err = poller.Once(t.Context())
			if err != nil || len(result.Errors)+len(result.Notes) != 0 || eng.LastSeq() != seq || source.reads[57] != 1 || transport.posts != 1 {
				t.Fatal(result, err)
			}
		})
	}
}
