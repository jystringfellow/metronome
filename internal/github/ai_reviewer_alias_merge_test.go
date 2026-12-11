package github_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

const aliasMergeHead = "c93d9229bbee5cda699d19a474b5eaaef95f77d3"

var aliasMergeAliases = map[string][]string{"acme-reviewer": {"reviewer-bot"}}

func aliasMergeGH(t *testing.T, reviewer string) (github.GH, *int) {
	puts := 0
	return github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		var fixture string
		switch {
		case args[0] == "pr":
			fixture = "pr_view"
		case strings.Contains(joined, "isRequired"):
			fixture = "graphql_required_checks"
		case strings.Contains(joined, "reviewThreads"):
			fixture = "review_activity"
		case slices.Contains(args, "graphql"):
			fixture = "graphql_merge_flags"
		case strings.Contains(joined, "/rules/branches/"):
			fixture = "rules_branches"
		case strings.Contains(joined, "/branches/"):
			fixture = "branches"
		case slices.Contains(args, "PUT"):
			puts++
			fixture = "merge_put"
		default:
			t.Fatalf("unexpected gh args %q", args)
		}
		data, err := os.ReadFile(filepath.Join("testdata", "merge", fixture+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if fixture == "review_activity" && reviewer != "" {
			text := strings.Replace(string(data), `"totalCount": 1,`, `"totalCount": 2,`, 1)
			text = strings.Replace(text, `"submittedAt": "2026-12-01T16:43:39Z"`, `"submittedAt": "2026-12-01T16:43:39Z"}, {"id": "PRR_ai", "author": {"login": "`+reviewer+`", "__typename": "Bot"}, "commit": {"oid": "`+aliasMergeHead+`"}, "state": "COMMENTED", "submittedAt": "2026-12-01T16:44:00Z"`, 1)
			data = []byte(text)
		}
		return data, nil
	}}, &puts
}

func TestAIReviewerAliasMergeRequiredAICheck(t *testing.T) {
	for _, test := range []struct {
		name, reviewer, refusal string
		aliases                 map[string][]string
	}{
		{name: "alias review at head", reviewer: "reviewer-bot", aliases: aliasMergeAliases},
		{name: "listed review at head", reviewer: "acme-reviewer", aliases: aliasMergeAliases},
		{name: "listed review without aliases", reviewer: "acme-reviewer"},
		{name: "alias review without aliases", reviewer: "reviewer-bot", refusal: "waiting for acme-reviewer to review the current head"},
		{name: "unrelated alias", reviewer: "reviewer-bot", aliases: map[string][]string{"other-reviewer": {"reviewer-bot"}}, refusal: "waiting for acme-reviewer to review the current head"},
		{name: "no AI review", aliases: aliasMergeAliases, refusal: "waiting for acme-reviewer to review the current head"},
	} {
		t.Run(test.name, func(t *testing.T) {
			gh, puts := aliasMergeGH(t, test.reviewer)
			target := github.MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: aliasMergeHead, Approvers: []string{"rev"}, RequiredAI: []string{"acme-reviewer"}, RequiredAIAliases: test.aliases}
			preview, err := gh.MergePreview(t.Context(), target)
			if test.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), test.refusal) {
					t.Fatalf("preview error %v, want %q", err, test.refusal)
				}
				if _, err := gh.MergePR(t.Context(), target, github.MergePreview{Repo: "acme/app", Number: 7, Head: aliasMergeHead, Method: "merge"}); err == nil || !strings.Contains(err.Error(), test.refusal) || *puts != 0 {
					t.Fatalf("merge error %v, puts %d", err, *puts)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if out, err := gh.MergePR(t.Context(), target, preview); err != nil || !out.Merged || *puts != 1 {
				t.Fatalf("merge %+v %v puts %d", out, err, *puts)
			}
		})
	}
}

type aliasMergeFixture struct {
	eng    *flow.Engine
	poller github.Poller
	pr     *github.Snapshot
	now    *time.Time
	posts  *int
}

func newAliasMergeFixture(t *testing.T, aliases map[string][]string, write bool, approvers []string) aliasMergeFixture {
	t.Helper()
	now := time.Now()
	reviews := mergeEligibilityReviews{approvalReviews: &approvalReviews{fakeReviews: &fakeReviews{}, write: write}, prs: map[string]*github.Snapshot{}}
	cfg := operatedConfig()
	cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
	eng := discoveryEngineWithConfig(t, cfg, func() time.Time { return now }, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
	result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1}), Approvers: &approvers})
	must(t, result, err)
	required := []string{"acme-reviewer"}
	partial := flow.PartialReviewSettings{RequiredAIReviewers: &required}
	if aliases != nil {
		partial.AIReviewerAliases = &aliases
	}
	result, err = eng.SetReviewSettings(t.Context(), "operator", "", "default", partial)
	must(t, result, err)
	pr := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN",
		Reviews: []github.Review{{ID: "review-1", Author: "acme-human", AuthorPerson: true, State: github.ReviewApproved, CommitSHA: "abc", SubmittedAt: now.Add(-time.Minute)}}}
	reviews.prs["acme/app#7"] = pr
	posts := 0
	handler := api.Handler(eng)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/github/merge-ready" {
			posts++
		}
		handler.ServeHTTP(w, r)
	})}}}
	poller := github.Poller{ReviewCache: &github.ReviewCache{}, Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": pr}, Reviews: reviews, Now: func() time.Time { return now }}
	return aliasMergeFixture{eng: eng, poller: poller, pr: pr, now: &now, posts: &posts}
}

func (f aliasMergeFixture) slice() (flow.Slice, string) {
	var sl flow.Slice
	var question string
	f.eng.View(func(s *flow.State) {
		sl = s.SliceView("I1.1")
		if sl.MergeAsk != nil {
			question = s.Flags[sl.MergeAsk.ID].Question
		}
	})
	return sl, question
}

func (f aliasMergeFixture) pollAsk(t *testing.T) (flow.Slice, string) {
	t.Helper()
	for range 3 {
		pollMerge(t, f.poller)
	}
	sl, question := f.slice()
	if sl.Status != flow.SliceApproved || sl.MergeAsk == nil || sl.MergeAsk.Closed || sl.AutoMergeHold != nil {
		t.Fatalf("fixture did not reach a manual merge ask: %+v", sl)
	}
	return sl, question
}

func (f aliasMergeFixture) addAIReview(login string) {
	f.pr.Reviews = append(slices.Clone(f.pr.Reviews), github.Review{ID: "review-ai", Author: login, AuthorBot: true, State: github.ReviewCommented, CommitSHA: "abc", SubmittedAt: f.now.Add(-time.Second)})
}

const aliasMergeReadyText = "acme/app#7 is ready to merge: approved, checks green and up to date with its base."

func TestMergeAskFallbackReason(t *testing.T) {
	for _, test := range []struct {
		name, review, kind, want string
		aliases                  map[string][]string
		write                    bool
		approvers                []string
	}{
		{"required AI review missing", "", "human", " https://github.com/acme/app/pull/7 Not held for auto-merge: required reviews not ready: waiting for acme-reviewer to review the current head.", aliasMergeAliases, true, []string{"acme-human"}},
		{"own approval kind", "reviewer-bot", "", " https://github.com/acme/app/pull/7 Not held for auto-merge: this slice's approval is not eligible for auto-merge.", aliasMergeAliases, false, []string{}},
		{"aliases off", "", "human", " https://github.com/acme/app/pull/7", nil, true, []string{"acme-human"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAliasMergeFixture(t, test.aliases, test.write, test.approvers)
			if test.review != "" {
				f.addAIReview(test.review)
			}
			sl, question := f.pollAsk(t)
			if sl.PR.ApprovedKind != test.kind || question != aliasMergeReadyText+test.want {
				t.Fatalf("kind %q, question %q", sl.PR.ApprovedKind, question)
			}
		})
	}
}

func TestMergeAskFallbackReasonAfterVeto(t *testing.T) {
	f := newAliasMergeFixture(t, aliasMergeAliases, true, []string{"acme-human"})
	f.addAIReview("reviewer-bot")
	for range 3 {
		pollMerge(t, f.poller)
	}
	if sl, _ := f.slice(); sl.AutoMergeHold == nil {
		t.Fatalf("alias review did not allow a hold: %+v", sl)
	}
	result, err := f.eng.VetoAutoMerge(t.Context(), "operator", "", "I1.1", "needs a manual look")
	must(t, result, err)
	f.pr.HeadSHA = "def"
	for i := range f.pr.Reviews {
		f.pr.Reviews[i].CommitSHA = "def"
	}
	sl, question := f.pollAsk(t)
	if sl.AutoMergeVeto != nil || sl.AutoMergeManualHead != "def" || !strings.HasPrefix(question, aliasMergeReadyText) || !strings.HasSuffix(question, " Not held for auto-merge: manual merge chosen for this head.") {
		t.Fatalf("question %q", question)
	}
}

func TestPollReconsidersManualMergeAskWhenRequiredAIReviewArrives(t *testing.T) {
	for _, test := range []struct {
		name, login string
		aliases     map[string][]string
	}{
		{"listed login", "acme-reviewer", nil},
		{"alias login", "reviewer-bot", aliasMergeAliases},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAliasMergeFixture(t, test.aliases, true, []string{"acme-human"})
			before, _ := f.pollAsk(t)
			posts := *f.posts
			for range 3 {
				pollMerge(t, f.poller)
			}
			if *f.posts != posts {
				t.Fatal("unchanged reviews retried reconsideration", posts, *f.posts)
			}
			f.addAIReview(test.login)
			*f.now = f.now.Add(2 * time.Minute)
			seq := f.eng.LastSeq()
			for range 3 {
				pollMerge(t, f.poller)
			}
			after, _ := f.slice()
			if after.AutoMergeHold == nil || after.MergeAsk != nil || after.AutoMergeHoldAsk == nil {
				t.Fatalf("manual ask was not reconsidered: %+v", after)
			}
			started := false
			for _, event := range f.eng.EventsAfter(seq, 0) {
				started = started || event.Type == "auto_merge_hold_started"
			}
			if !started {
				t.Fatal("no auto_merge_hold_started event")
			}
			f.eng.View(func(s *flow.State) {
				if !s.Flags[before.MergeAsk.ID].Closed {
					t.Fatal("manual merge ask is still open")
				}
			})
		})
	}
}
