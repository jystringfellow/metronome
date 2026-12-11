package github

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func aliasMergeGH(t *testing.T, reviewer string) (GH, *int) {
	puts := 0
	return GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		joined, fixture := strings.Join(args, " "), "pr_view"
		for _, route := range [][2]string{{"isRequired", "graphql_required_checks"}, {"reviewThreads", "review_activity"}, {"mergeCommitAllowed", "graphql_merge_flags"}, {"/rules/branches/", "rules_branches"}, {"/branches/", "branches"}, {" PUT ", "merge_put"}} {
			if args[0] != "pr" && fixture == "pr_view" && strings.Contains(joined, route[0]) {
				fixture = route[1]
			}
		}
		if fixture == "merge_put" {
			puts++
		} else if fixture == "pr_view" && args[0] != "pr" {
			t.Fatalf("unexpected gh args %q", args)
		}
		data, err := os.ReadFile(filepath.Join("testdata", "merge", fixture+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if fixture == "review_activity" && reviewer != "" {
			text := strings.Replace(string(data), `"totalCount": 1,`, `"totalCount": 2,`, 1)
			text = strings.Replace(text, `"submittedAt": "2026-12-01T16:43:39Z"`, `"submittedAt": "2026-12-01T16:43:39Z"}, {"id": "PRR_ai", "author": {"login": "`+reviewer+`", "__typename": "Bot"}, "commit": {"oid": "`+mergeFixtureHead+`"}, "state": "COMMENTED", "submittedAt": "2026-12-01T16:44:00Z"`, 1)
			data = []byte(text)
		}
		return data, nil
	}}, &puts
}

func TestAIReviewerAliasMergeRequiredAICheck(t *testing.T) {
	const waiting = "waiting for acme-reviewer to review the current head"
	for _, test := range []struct {
		name, reviewer, refusal string
		aliases                 map[string][]string
	}{
		{name: "alias review at head", reviewer: "reviewer-bot", aliases: aliasMap},
		{name: "listed review at head", reviewer: "acme-reviewer", aliases: aliasMap},
		{name: "listed review without aliases", reviewer: "acme-reviewer"},
		{name: "alias review without aliases", reviewer: "reviewer-bot", refusal: waiting},
		{name: "unrelated alias", reviewer: "reviewer-bot", aliases: map[string][]string{"other-reviewer": {"reviewer-bot"}}, refusal: waiting},
		{name: "no AI review", aliases: aliasMap, refusal: waiting},
	} {
		t.Run(test.name, func(t *testing.T) {
			gh, puts := aliasMergeGH(t, test.reviewer)
			target := MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: mergeFixtureHead, Approvers: []string{"rev"}, RequiredAI: []string{"acme-reviewer"}, RequiredAIAliases: test.aliases}
			preview, err := gh.MergePreview(t.Context(), target)
			if test.refusal == "" {
				if err != nil {
					t.Fatal(err)
				}
				if out, err := gh.MergePR(t.Context(), target, preview); err != nil || !out.Merged || *puts != 1 {
					t.Fatalf("merge %+v %v puts %d", out, err, *puts)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.refusal) {
				t.Fatalf("preview error %v, want %q", err, test.refusal)
			}
			if _, err := gh.MergePR(t.Context(), target, MergePreview{Repo: "acme/app", Number: 7, Head: mergeFixtureHead, Method: "merge"}); err == nil || !strings.Contains(err.Error(), test.refusal) || *puts != 0 {
				t.Fatalf("merge error %v, puts %d", err, *puts)
			}
		})
	}
}

func (f aliasFixture) addAIReview(login string) {
	f.snap.Reviews = append(slices.Clone(f.snap.Reviews), Review{ID: "review-ai", Author: login, AuthorBot: true, State: ReviewCommented, CommitSHA: "abc", SubmittedAt: f.now.Add(-time.Second)})
}

// A late required AI review, listed or alias, then upgrades the manual ask to an auto-merge hold.
func TestMergeAskFallbackReasonAndPollReconsidersManualMergeAsk(t *testing.T) {
	for _, test := range []struct {
		name, review, kind, want, arrives string
		aliases, write                    bool
		approvers                         []string
	}{
		{"required AI review missing", "", "human", " Not held for auto-merge: required reviews not ready: waiting for acme-reviewer to review the current head.", "reviewer-bot", true, true, []string{"acme-human"}},
		{"own approval kind", "reviewer-bot", "", " Not held for auto-merge: this slice's approval is not eligible for auto-merge.", "", true, false, []string{}},
		{"aliases off", "", "human", "", "acme-reviewer", false, true, []string{"acme-human"}},
		{"after veto", "reviewer-bot", "any", " Not held for auto-merge: manual merge chosen for this head.", "", true, true, []string{"acme-human"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAliasFixture(t, test.aliases, false, &test.approvers)
			f.reviews.writers["acme-human"] = test.write
			f.snap.Reviews = []Review{{ID: "review-1", Author: "acme-human", AuthorPerson: true, State: ReviewApproved, CommitSHA: "abc", SubmittedAt: f.now.Add(-time.Minute)}}
			if test.review != "" {
				f.addAIReview(test.review)
			}
			if test.name == "after veto" {
				f.poll(t, 3)
				if sl, _ := f.slice(); sl.AutoMergeHold == nil {
					t.Fatal("alias review did not allow a hold")
				}
				if _, err := f.eng.VetoAutoMerge(t.Context(), "operator", "", "I1.1", "needs a manual look"); err != nil {
					t.Fatal(err)
				}
				f.snap.HeadSHA = "def"
				for i := range f.snap.Reviews {
					f.snap.Reviews[i].CommitSHA = "def"
				}
			}
			f.poll(t, 3)
			sl, question := f.slice()
			if sl.Status != flow.SliceApproved || sl.MergeAsk == nil || sl.MergeAsk.Closed || sl.AutoMergeHold != nil {
				t.Fatalf("fixture did not reach a manual merge ask: %+v", sl)
			}
			if (test.kind != "any" && sl.PR.ApprovedKind != test.kind) || question != "acme/app#7 is ready to merge: approved, checks green and up to date with its base. https://github.com/acme/app/pull/7"+test.want {
				t.Fatalf("kind %q, question %q", sl.PR.ApprovedKind, question)
			}
			if test.name == "after veto" && (sl.AutoMergeVeto != nil || sl.AutoMergeManualHead != "def") {
				t.Fatalf("veto %+v, manual head %q", sl.AutoMergeVeto, sl.AutoMergeManualHead)
			}
			if test.arrives == "" {
				return
			}
			posts := *f.posts
			if f.poll(t, 3); *f.posts != posts {
				t.Fatal("unchanged reviews retried reconsideration", posts, *f.posts)
			}
			f.addAIReview(test.arrives)
			*f.now = f.now.Add(2 * time.Minute)
			seq := f.eng.LastSeq()
			f.poll(t, 3)
			after, _ := f.slice()
			if after.AutoMergeHold == nil || after.MergeAsk != nil || after.AutoMergeHoldAsk == nil || f.events(flow.EvAutoMergeHoldStarted, seq) == nil {
				t.Fatalf("manual ask was not reconsidered: %+v", after)
			}
			f.eng.View(func(s *flow.State) {
				if !s.Flags[sl.MergeAsk.ID].Closed {
					t.Fatal("manual merge ask is still open")
				}
			})
		})
	}
}
