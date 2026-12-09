package github_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func TestLiveAutoMergeApprovalRequiresMatchingGitHubReview(t *testing.T) {
	for _, mode := range []string{"valid human", "valid delegate", "absent", "missing review ID", "wrong head", "wrong author", "unknown type", "changes requested", "old changes requested", "unsettled hold", "unsettled approval", "dismissed", "superseded", "incomplete", "activity head changed", "activity gap", "activity error", "permission error", "read only", "required reviewer missing", "human required reviewer missing", "human required reviewer stale", "human required reviewer present", "human override before required review"} {
		t.Run(mode, func(t *testing.T) {
			author := github.Author{Login: "pat", Person: true}
			activity := &github.Activity{HeadSHA: "head", Viewer: "poller", ReviewBodies: []github.ReviewBody{{Comment: github.Comment{ID: "review-1", Author: author, CreatedAt: time.Now()}, State: github.ReviewApproved, CommitSHA: "head"}}}
			reviews := &approvalReviews{fakeReviews: &fakeReviews{activity: *activity}, write: true}
			scope := flow.ApprovalScope{RequireSettled: true, By: "pat", Item: flow.Item{PlanConfirmedTier: true, ConfirmedTier: 1}, Slice: flow.Slice{ID: "I1.1", PR: &flow.PR{Repo: "acme/app", Number: 1, HeadSHA: "head"}}, Merge: flow.DefaultMergeSettings(), Review: flow.DefaultReviewSettings()}
			scope.Merge.AutoTiers = []int{1}
			switch mode {
			case "valid delegate":
				scope.By = "example[bot]"
				scope.Merge.Approvers = []string{"example"}
				activity.ReviewBodies[0].Author = github.Author{Login: "example[bot]", Bot: true}
				reviews.write = false
				reviews.err = errors.New("bots are not collaborators")
			case "old changes requested":
				activity.ReviewBodies = append(activity.ReviewBodies, github.ReviewBody{Comment: github.Comment{ID: "block", Author: github.Author{Login: "other", Person: true}}, State: github.ReviewChangesRequested, CommitSHA: "old"})
			case "unsettled hold", "unsettled approval":
				scope.RequireSettled = mode == "unsettled hold"
				activity.Threads = []github.Thread{{Comments: []github.Comment{{ID: "thread", Author: author, CreatedAt: time.Now()}}}}
			case "absent":
				activity.ReviewBodies = nil
			case "missing review ID":
				activity.ReviewBodies[0].ID = ""
			case "wrong head":
				activity.ReviewBodies[0].CommitSHA = "old-head"
			case "wrong author":
				activity.ReviewBodies[0].Author.Login = "other"
			case "unknown type":
				activity.ReviewBodies[0].Author = github.Author{Login: "pat"}
			case "changes requested":
				activity.ReviewBodies[0].State = github.ReviewChangesRequested
			case "dismissed":
				activity.ReviewBodies[0].State = github.ReviewDismissed
			case "superseded":
				later := activity.ReviewBodies[0]
				later.ID = "review-2"
				later.CreatedAt = later.CreatedAt.Add(time.Minute)
				later.State = github.ReviewChangesRequested
				activity.ReviewBodies = append(activity.ReviewBodies, later)
			case "incomplete":
				activity.Truncated = true
			case "activity head changed":
				activity.HeadSHA = "new-head"
			case "activity gap":
				activity.Gaps = []github.Gap{{Part: "reviews"}}
			case "activity error":
				reviews.activityErr = errors.New("activity unavailable")
			case "permission error":
				reviews.err = errors.New("permission unavailable")
			case "read only":
				reviews.write = false
			case "required reviewer missing":
				scope.Merge.Approvers = []string{"pat"}
				scope.Review.RequiredAIReviewers = []string{"reviewer"}
				reviews.write = false
			case "human required reviewer missing", "human required reviewer stale", "human required reviewer present", "human override before required review":
				scope.Review.RequiredAIReviewers = []string{"reviewer"}
				if mode == "human override before required review" {
					scope.RequireSettled = false
				}
				if mode == "human required reviewer stale" || mode == "human required reviewer present" {
					head := "head"
					if mode == "human required reviewer stale" {
						head = "old-head"
					}
					activity.ReviewBodies = append(activity.ReviewBodies, github.ReviewBody{Comment: github.Comment{ID: "required-review", Author: github.Author{Login: "reviewer[bot]", Bot: true}}, State: github.ReviewCommented, CommitSHA: head})
				}
			}
			reviews.activity = *activity
			got, err := (github.LiveReviews{Source: reviews}).VerifyApproval(t.Context(), scope)
			valid := mode == "valid human" || mode == "valid delegate" || mode == "unsettled approval" || mode == "human required reviewer present" || mode == "human override before required review"
			if (err == nil) != valid || (got.ReviewID != "") != valid {
				t.Fatal(got, err)
			}
			denied := !valid && mode != "incomplete" && mode != "activity head changed" && mode != "activity gap" && mode != "activity error" && mode != "permission error"
			if errors.Is(err, flow.ErrApprovalDenied) != denied {
				t.Fatal("incorrect evidence error classification", err)
			}
		})
	}
}

func TestPollAutoMergeHoldExpiresManuallyAndReentersAfterCancel(t *testing.T) {
	at := time.Now().Add(-time.Minute)
	snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []github.Review{{ID: "r1", Author: "pat", AuthorPerson: true, CommitSHA: "abc", State: github.ReviewApproved, SubmittedAt: at}}}
	reviews := &approvalReviews{fakeReviews: settledReviews(snap), write: true}
	reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "r1", Author: github.Author{Login: "pat", Person: true}, CreatedAt: at}, State: github.ReviewApproved, CommitSHA: "abc"}}
	cfg := operatedConfig()
	cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
	now := time.Now()
	eng := discoveryEngineWithConfig(t, cfg, func() time.Time { return now }, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
	result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1}), AutoMergeDelay: new("1s")})
	must(t, result, err)
	writes := 0
	handler := api.Handler(eng)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			writes++
			t.Error("unexpected GitHub merge PUT")
		}
		handler.ServeHTTP(w, r)
	})}}}
	poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews, Now: func() time.Time { return now }}
	poll := func() github.PollResult {
		t.Helper()
		r, err := poller.Once(t.Context())
		if err != nil || len(r.Errors) > 0 {
			t.Fatal(r, err)
		}
		return r
	}
	poll()
	sl := slice(t, eng)
	if sl.AutoMergeHold == nil {
		t.Fatal(sl)
	}
	first := sl.AutoMergeHold.Generation
	result, err = eng.MergeReadiness(t.Context(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, "", false, "checks pending")
	must(t, result, err)
	poll()
	sl = slice(t, eng)
	if sl.AutoMergeHold == nil || sl.AutoMergeHold.Generation <= first {
		t.Fatal(sl)
	}
	now = now.Add(time.Hour)
	r := poll()
	found := false
	for _, action := range r.Recorded {
		if action.Event == "auto-merge-hold-expire" {
			found = true
		}
	}
	if !found || writes != 0 {
		t.Fatal(r, writes)
	}
}

type siblingApprovalReviews struct{ *approvalReviews }

func (r siblingApprovalReviews) Activity(ctx context.Context, repo string, number int) (*github.Activity, error) {
	activity, err := r.approvalReviews.Activity(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	copy := *activity
	if number == 7 {
		copy.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "real", Author: github.Author{Login: "pat", Person: true}, CreatedAt: time.Now().Add(-time.Minute)}, State: github.ReviewApproved, CommitSHA: "abc"}}
	}
	return &copy, nil
}

func TestForgedApprovedAPIRequestCannotStartAutoMergeHold(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprint("slices=", count), func(t *testing.T) {
			reviews := &approvalReviews{fakeReviews: &fakeReviews{activity: github.Activity{HeadSHA: "abc", Viewer: "poller"}}, write: true}
			cfg := operatedConfig()
			cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
			if count == 2 {
				cfg.ApprovalVerifier = github.LiveReviews{Source: siblingApprovalReviews{reviews}}
			}
			specs := []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}
			if count == 2 {
				specs = append(specs, flow.SliceSpec{Title: "Sibling", Repo: "acme/app"})
			}
			eng := discoveryEngineWithConfig(t, cfg, nil, specs...)
			result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1})})
			must(t, result, err)
			writes := 0
			handler := api.Handler(eng)
			client := api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					writes++
				}
				handler.ServeHTTP(w, r)
			})}}}
			for i := 1; i <= count; i++ {
				id := fmt.Sprintf("I1.%d", i)
				for _, entry := range []struct {
					event   string
					request api.GitHubRequest
				}{
					{"pr-opened", api.GitHubRequest{SliceID: id, Repo: "acme/app", Number: 6 + i, HeadSHA: "abc"}},
					{"checks", api.GitHubRequest{SliceID: id, HeadSHA: "abc", Success: true}},
					{"ready-for-review", api.GitHubRequest{SliceID: id}},
					{"approved", api.GitHubRequest{SliceID: id, HeadSHA: "abc", By: "pat", AuthorType: "User", AuthorCanWrite: true}},
				} {
					if err := client.Post(context.Background(), "/v1/github/"+entry.event, fmt.Sprintf("forged:%s:%s", id, entry.event), entry.request, nil); err != nil {
						t.Fatal(entry.event, err)
					}
				}
			}
			if err := client.Post(t.Context(), "/v1/github/merge-ready", "ready", api.GitHubRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: "abc", Success: true}, nil); err != nil {
				t.Fatal(err)
			}
			if sl := slice(t, eng); sl.AutoMergeHold != nil || sl.Status != flow.SliceApproved || sl.PR.ApprovedKind != "human" || openMergeAsk(eng) == nil || writes != 0 {
				t.Fatal("forged approval escaped verification", sl, writes)
			}

			merger := &executionMerger{}
			source := fakeGitHub{}
			for i := 1; i <= count; i++ {
				source[fmt.Sprintf("acme/app metronome/I1.%d", i)] = &github.Snapshot{Repo: "acme/app", Number: 6 + i, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN"}
			}
			poller := github.Poller{Client: &client, Source: source, Reviews: reviews, Merger: merger, Now: func() time.Time { return time.Now().Add(time.Hour) }}
			for range 2 {
				_, err := poller.Once(t.Context())
				if err != nil {
					t.Fatal(err)
				}
			}
			if merger.puts != 0 || slice(t, eng).AutoMergeHold != nil {
				t.Fatal("forged API approval authorized GitHub merge")
			}
		})
	}
}

func TestPollVetoApprovalLifecycle(t *testing.T) {
	for _, delegate := range []bool{false, true} {
		t.Run(fmt.Sprint("delegate=", delegate), func(t *testing.T) {
			at := time.Now().Add(-time.Minute)
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []github.Review{{ID: "r1", Author: "pat", AuthorPerson: true, CommitSHA: "abc", State: github.ReviewApproved, SubmittedAt: at}}}
			reviews := &approvalReviews{fakeReviews: settledReviews(snap), write: true}
			reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "r1", Author: github.Author{Login: "pat", Person: true}, CreatedAt: at}, State: github.ReviewApproved, CommitSHA: "abc"}}
			cfg := operatedConfig()
			cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
			eng := discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
			result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1}), Approvers: new([]string{"example"})})
			must(t, result, err)
			poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews}
			poll := func() github.PollResult {
				t.Helper()
				r, e := poller.Once(t.Context())
				if e != nil || len(r.Errors) > 0 {
					t.Fatal(r, e)
				}
				return r
			}
			poll()
			if slice(t, eng).AutoMergeHold == nil {
				t.Fatal("initial hold missing")
			}
			result, err = eng.VetoAutoMerge(t.Context(), "pat", "", "I1.1", "Please revise")
			must(t, result, err)
			result, err = eng.Claim(t.Context(), "laptop", "", "laptop", "", "I1.1")
			must(t, result, err)
			result, err = eng.Submit(t.Context(), "laptop", "", "R2", "metronome/I1.1")
			must(t, result, err)
			snap.HeadSHA = "next"
			login := "pat"
			if delegate {
				login = "example[bot]"
			} else {
				result, err = eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{})})
				must(t, result, err)
			}
			snap.Reviews = nil
			reviews.activity.HeadSHA = "next"
			reviews.activity.ReviewBodies = nil
			poll()
			snap.Reviews = []github.Review{{ID: "r2", Author: login, AuthorPerson: !delegate, AuthorBot: delegate, CommitSHA: "next", State: github.ReviewApproved, SubmittedAt: at}}
			reviews.activity.HeadSHA = "next"
			reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "r2", Author: github.Author{Login: login, Person: !delegate, Bot: delegate}, CreatedAt: at}, State: github.ReviewApproved, CommitSHA: "next"}}
			if !delegate {
				reviews.activity.Threads = []github.Thread{{Comments: []github.Comment{{ID: "thread", Author: github.Author{Login: "pat", Person: true}, CreatedAt: at}}}}
			}
			reviews.calls = 0
			for range 2 {
				r := poll()
				if delegate {
					for _, a := range r.Recorded {
						if a.Event == "approved" {
							t.Fatal("vetoed delegate approved", r)
						}
					}
				}
			}
			sl := slice(t, eng)
			if delegate {
				if sl.AutoMergeVeto == nil || sl.Status != flow.SliceInReview || sl.PR.ApprovedSHA != "" {
					t.Fatal(sl)
				}
			} else {
				if reviews.calls == 0 || sl.AutoMergeVeto != nil || sl.Status != flow.SliceApproved || sl.PR.ApprovedKind != "human" || sl.AutoMergeHold != nil || openMergeAsk(eng) != nil {
					t.Fatal(reviews.calls, sl)
				}
				reviews.activity.Threads = nil
				poll()
				if openMergeAsk(eng) == nil || slice(t, eng).AutoMergeHold != nil {
					t.Fatal("human override did not yield manual merge")
				}
			}
		})
	}
}

func TestPollClosedDifferentHeadCancelsAutoMergeHold(t *testing.T) {
	at := time.Now().Add(-time.Minute)
	snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []github.Review{{ID: "r1", Author: "pat", AuthorPerson: true, CommitSHA: "abc", State: github.ReviewApproved, SubmittedAt: at}}}
	reviews := &approvalReviews{fakeReviews: settledReviews(snap), write: true}
	reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "r1", Author: github.Author{Login: "pat", Person: true}, CreatedAt: at}, State: github.ReviewApproved, CommitSHA: "abc"}}
	cfg := operatedConfig()
	cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
	eng := discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
	r, e := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1})})
	must(t, r, e)
	p := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews}
	for i := 0; i < 2; i++ {
		result, err := p.Once(t.Context())
		if err != nil || len(result.Errors) > 0 {
			t.Fatal(result, err)
		}
		sl := slice(t, eng)
		if (sl.AutoMergeHold != nil) != (i == 0) {
			t.Fatal(sl)
		}
		snap.HeadSHA = "new-closed-head"
		snap.State = github.PRClosed
	}
}

func TestAutoMergeHoldLiveEvidenceAndMissingMergerFallback(t *testing.T) {
	for _, mode := range []string{"missing review", "unknown author type", "human missing required review", "valid expiry"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now().UTC()
			review := `{"id":"review-1","author":{"login":"pat","__typename":"User"},"state":"APPROVED","commit":{"oid":"abc"},"submittedAt":"2026-12-01T09:00:00Z"}`
			if mode == "missing review" {
				review = ""
			} else if mode == "unknown author type" {
				review = strings.ReplaceAll(review, `"User"`, `"Mannequin"`)
			}
			reads, permissions := 0, 0
			gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				call := strings.Join(args, " ")
				switch {
				case call == "api repos/acme/app/collaborators/pat/permission":
					permissions++
					return []byte(`{"permission":"write"}`), nil
				case strings.HasPrefix(call, "api graphql ") && !strings.Contains(call, "mutation"):
					reads++
					return fmt.Appendf(nil, `{"data":{"viewer":{"login":"poller"},"repository":{"visibility":"PRIVATE","pullRequest":{"reviewDecision":"","headRefOid":"abc","author":{"login":"runner","__typename":"User"},"reviewThreads":{"totalCount":0,"nodes":[]},"comments":{"totalCount":0,"nodes":[]},"reviews":{"totalCount":%d,"nodes":[%s]}}}}}`, boolInt(review != ""), review), nil
				default:
					t.Errorf("unexpected GitHub command (no merge write is allowed): %s", call)
					return nil, errors.New("unexpected GitHub command")
				}
			}}
			cfg := operatedConfig()
			cfg.ApprovalVerifier = github.LiveReviews{Source: gh}
			eng := discoveryEngineWithConfig(t, cfg, func() time.Time { return now }, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
			result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1}), AutoMergeDelay: new("1s")})
			must(t, result, err)
			if mode == "human missing required review" {
				result, err = eng.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{RequiredAIReviewers: new([]string{"reviewer"})})
				must(t, result, err)
			}
			client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}
			for _, entry := range []struct {
				event string
				req   api.GitHubRequest
			}{
				{"pr-opened", api.GitHubRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: "abc"}},
				{"checks", api.GitHubRequest{SliceID: "I1.1", HeadSHA: "abc", Success: true}},
				{"ready-for-review", api.GitHubRequest{SliceID: "I1.1"}},
				{"approved", api.GitHubRequest{SliceID: "I1.1", HeadSHA: "abc", By: "pat", AuthorType: "User", AuthorCanWrite: true}},
				{"merge-ready", api.GitHubRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: "abc", Success: true}},
			} {
				if err := client.Post(t.Context(), "/v1/github/"+entry.event, "", entry.req, nil); err != nil {
					t.Fatal(entry.event, err)
				}
			}
			sl := slice(t, eng)
			if reads == 0 || (sl.AutoMergeHold != nil) != (mode == "valid expiry") {
				t.Fatal("GitHub review was not authoritative", sl, reads)
			}
			if mode == "valid expiry" {
				if permissions == 0 {
					t.Fatal("review author permission was not checked")
				}
				snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []github.Review{{ID: "review-1", Author: "pat", AuthorPerson: true, State: github.ReviewApproved, CommitSHA: "abc"}}}
				poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: gh, Merges: gh, Now: func() time.Time { return now }}
				now = sl.AutoMergeHold.ExpiresAt
				pollMerge(t, poller)
				pollMerge(t, poller)
				sl = slice(t, eng)
				if sl.AutoMergeHold != nil || sl.AutoMergeManualHead != "abc" || openMergeAsk(eng) == nil {
					t.Fatal("expiry did not remain manual", sl)
				}
			} else if openMergeAsk(eng) == nil {
				t.Fatal("unverified approval did not fall back to manual merge")
			}
		})
	}
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func TestPollRedChecksCancelHoldBeforeRerun(t *testing.T) {
	at := time.Now().Add(-time.Minute)
	snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []github.Review{{ID: "r1", Author: "pat", AuthorPerson: true, CommitSHA: "abc", State: github.ReviewApproved, SubmittedAt: at}}}
	reviews := &approvalReviews{fakeReviews: settledReviews(snap), write: true}
	reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "r1", Author: github.Author{Login: "pat", Person: true}, CreatedAt: at}, State: github.ReviewApproved, CommitSHA: "abc"}}
	cfg := operatedConfig()
	cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
	eng := discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
	result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1})})
	must(t, result, err)
	merges := &fakeMerges{}
	poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews, Merges: merges}
	pollMerge(t, poller)
	if slice(t, eng).AutoMergeHold == nil {
		t.Fatal("initial hold missing")
	}
	snap.HeadChecks = github.ChecksFailure
	pollMerge(t, poller)
	sl := slice(t, eng)
	if merges.reruns != 1 || sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.AutoMergeHoldGen != 2 || openMergeAsk(eng) != nil {
		t.Fatal("rerun retained an auto-merge hold", merges.reruns, sl)
	}
	snap.HeadChecks = github.ChecksSuccess
	pollMerge(t, poller)
	if sl := slice(t, eng); sl.AutoMergeHold == nil || sl.AutoMergeHold.Generation != 3 {
		t.Fatal("same-head rerun did not restart hold", sl)
	}
}

func TestPollRestoresHumanApprovalOnlyWithLivePermission(t *testing.T) {
	for _, mode := range []string{"valid", "read only", "permission error", "missing review", "dismissed", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			at := time.Now().Add(-time.Minute)
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []github.Review{{ID: "r1", Author: "pat", AuthorPerson: true, CommitSHA: "abc", State: github.ReviewApproved, SubmittedAt: at}}}
			reviews := &approvalReviews{fakeReviews: settledReviews(snap), write: true}
			reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "r1", Author: github.Author{Login: "pat", Person: true}, CreatedAt: at}, State: github.ReviewApproved, CommitSHA: "abc"}}
			cfg := operatedConfig()
			cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
			eng := discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
			ok := func(r flow.Result, err error) { must(t, r, err) }
			ok(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "abc"))
			ok(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "abc", true))
			ok(eng.ReadyForReview(t.Context(), "github", "", "I1.1"))
			ok(eng.PRApprovedWith(t.Context(), "github", "", "I1.1", "abc", "pat", "User", true))
			ok(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "abc", false))
			ok(eng.PRRework(t.Context(), "github", "", "I1.1", "abc", flow.ResumeChecksFailedAfterApproval, "red", flow.ReworkOutcome{}))
			switch mode {
			case "read only":
				reviews.write = false
			case "permission error":
				reviews.err = errors.New("permission unavailable")
			case "missing review":
				reviews.activity.ReviewBodies = nil
			case "dismissed":
				reviews.activity.ReviewBodies[0].State = github.ReviewDismissed
			case "incomplete":
				reviews.activity.Truncated = true
			}
			poller := github.Poller{Client: mergePollClient(eng), Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews}
			result, err := poller.Once(t.Context())
			if err != nil {
				t.Fatal(result, err)
			}
			sl := slice(t, eng)
			if mode == "valid" {
				if sl.Status != flow.SliceApproved || sl.PR.ApprovedKind != "human" {
					t.Fatal(sl, result)
				}
			} else if sl.Status == flow.SliceApproved || sl.PR.ApprovedKind == "human" || sl.AutoMergeHold != nil {
				t.Fatal("restored unverified human", sl, result)
			}
		})
	}
}

func TestLiveHumanApprovalRecoveryRetriesUnavailableEvidence(t *testing.T) {
	for _, mode := range []string{"activity error", "permission error", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			unavailable := errors.New("GitHub temporarily unavailable")
			reviews := &approvalReviews{fakeReviews: &fakeReviews{activity: github.Activity{HeadSHA: "abc", ReviewBodies: []github.ReviewBody{{Comment: github.Comment{ID: "review-1", Author: github.Author{Login: "pat", Person: true}}, State: github.ReviewApproved, CommitSHA: "abc"}}}}, write: true}
			cfg := operatedConfig()
			cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
			eng := discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
			ok := func(r flow.Result, err error) { must(t, r, err) }
			ok(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "abc"))
			ok(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "abc", true))
			ok(eng.ReadyForReview(t.Context(), "github", "", "I1.1"))
			ok(eng.PRApprovedWith(t.Context(), "github", "", "I1.1", "abc", "pat", "User", true))
			ok(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "abc", false))
			ok(eng.PRRework(t.Context(), "github", "", "I1.1", "abc", flow.ResumeChecksFailedAfterApproval, "red", flow.ReworkOutcome{}))
			switch mode {
			case "activity error":
				reviews.activityErr = unavailable
			case "permission error":
				reviews.err = unavailable
			case "incomplete":
				reviews.activity.Truncated = true
			}
			seq := eng.LastSeq()
			result, err := eng.ReworkFixed(t.Context(), "github", "recover", "I1.1", "acme/app", 7, "abc", "")
			if err == nil || errors.Is(err, flow.ErrApprovalDenied) || eng.LastSeq() != seq || len(result.Events) != 0 || eng.Seen("recover") || slice(t, eng).Status != flow.SliceQueued {
				t.Fatal("unavailable read consumed recovery", result, err, slice(t, eng))
			}
			reviews.activityErr, reviews.err, reviews.activity.Truncated = nil, nil, false
			ok(eng.ReworkFixed(t.Context(), "github", "recover", "I1.1", "acme/app", 7, "abc", ""))
			sl := slice(t, eng)
			if sl.Status != flow.SliceApproved || sl.PR.ApprovedKind != "human" || sl.PR.ApprovedBy != "pat" {
				t.Fatal(sl)
			}
			calls := reviews.activityCalls
			result, err = eng.ReworkFixed(t.Context(), "github", "recover", "I1.1", "acme/app", 7, "abc", "")
			ok(result, err)
			if !result.Duplicate || reviews.activityCalls != calls {
				t.Fatal("duplicate re-read GitHub", result)
			}
		})
	}
}

func TestLiveReviewDecisionBlocksHoldAndVetoOverride(t *testing.T) {
	for _, decision := range []string{"REVIEW_REQUIRED", "CHANGES_REQUESTED"} {
		t.Run(decision, func(t *testing.T) {
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, ReviewDecision: decision}
			reviews := &approvalReviews{fakeReviews: settledReviews(snap), write: true}
			reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "r1", Author: github.Author{Login: "pat", Person: true}}, State: github.ReviewApproved, CommitSHA: "abc"}}
			cfg := operatedConfig()
			cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
			eng := discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
			ok := func(r flow.Result, err error) { must(t, r, err) }
			ok(eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1})}))
			ok(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "abc"))
			ok(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "abc", true))
			ok(eng.ReadyForReview(t.Context(), "github", "", "I1.1"))
			ok(eng.PRApprovedWith(t.Context(), "github", "", "I1.1", "abc", "pat", "User", true))
			ok(eng.MergeReadiness(t.Context(), "github", "", "I1.1", "acme/app", 7, "abc", "", true, ""))
			if slice(t, eng).AutoMergeHold != nil {
				t.Fatal("unsatisfied review started a hold")
			}
			ok(eng.VetoAutoMerge(t.Context(), "pat", "", "I1.1", "Please revise"))
			ok(eng.Claim(t.Context(), "runner", "", "runner", "", "I1.1"))
			ok(eng.Submit(t.Context(), "runner", "", "R2", "metronome/I1.1"))
			ok(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "abc"))
			ok(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "abc", true))
			ok(eng.ReadyForReview(t.Context(), "github", "", "I1.1"))
			_, err := eng.PRApprovedWith(t.Context(), "github", "", "I1.1", "abc", "pat", "User", true)
			if err == nil || slice(t, eng).AutoMergeVeto == nil || slice(t, eng).Status == flow.SliceApproved {
				t.Fatal("live unsatisfied review cleared veto", err)
			}
		})
	}
}
