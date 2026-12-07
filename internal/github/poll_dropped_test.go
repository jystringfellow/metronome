package github_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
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
	if err != nil || len(result.Errors) != 0 || source.reads != 1 || adopt.reads[7] != 0 || len(posts) == 0 {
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
