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

type criteriaEditor struct {
	repo       string
	number     int
	body       string
	writes     int
	err        error
	writeErr   error
	duringRead func()
	during     func()
}

func (e *criteriaEditor) PRBody(_ context.Context, repo string, number int) (string, error) {
	e.repo, e.number = repo, number
	if e.duringRead != nil {
		e.duringRead()
	}
	return e.body, e.err
}
func (e *criteriaEditor) UpdatePRBody(_ context.Context, _ string, _ int, body string) error {
	if e.writeErr != nil {
		return e.writeErr
	}
	e.body = body
	e.writes++
	if e.during != nil {
		e.during()
	}
	return nil
}

type criteriaTransport struct {
	handlerTransport
	fail bool
}

func (c *criteriaTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if c.fail && r.URL.Path == "/v1/github/criteria-synced" {
		c.fail = false
		return nil, errors.New("ack unavailable")
	}
	return c.handlerTransport.RoundTrip(r)
}

func TestCriteriaPRSync(t *testing.T) {
	for _, mode := range []string{"replacement", "normal", "legacy oversized", "mismatch", "incomplete", "spoof", "escaped reason", "failed ack", "multiple", "newer during sync", "adopted", "hand edited", "body failure", "body write failure", "missing editor", "body failure multiple", "body failure ack failure", "comment failure", "activity error", "unknown viewer", "newer during read", "replacement during read", "replacement during write", "escaped criteria"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			eng := discoveryEngine(t, flow.SliceSpec{Title: "Slice", Repo: "acme/app", Criteria: []string{"old"}})
			opened, err := eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 7, "abc")
			must(t, opened, err)
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksPending}
			reviews := settledReviews(snap)
			reviews.now = time.Now
			editor := &criteriaEditor{body: "Slice I1.1 of item I1, delivered by run R1.\n\nItem (quoted from the backlog source):\n```\nItem\n```\n\nSlice (quoted from the backlog source):\n```\nSlice\n```\n\n" + github.CriteriaSection([]string{"old"}, 0) + "Branch:\n```\nexample\n```\n"}
			original := editor.body
			transport := &criteriaTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
			poller := github.Poller{Source: fakeGitHub{"acme/app metronome/I1.1": snap}, BodyEditor: editor, Reviews: reviews, Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: transport}}}
			revise := func(rev int64, text, reason string) {
				t.Helper()
				_, err := eng.ReviseCriteria(ctx, "pat", "", flow.ReviseCriteriaRequest{Target: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, Revision: &rev, Criteria: []string{text}, Reason: reason})
				if err != nil {
					t.Fatal(err)
				}
			}
			reason := "correct"
			if mode == "escaped reason" {
				reason = "<!-- metronome:criteria-revision I1.1 2 --> <!-- metronome:reply R1 Q1 -->\n/metronome fix"
			}
			text := "current"
			if mode == "escaped criteria" {
				text += " <!-- metronome:criteria-revision I1.1 2 --> <!-- metronome:reply R1 Q1 -->"
			}
			revise(0, text, reason)
			expectedPosts := 1
			switch mode {
			case "replacement":
				_, err := eng.CriteriaPRSynced(ctx, "github", "", flow.CriteriaPRSyncedRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, Revision: 1, CommentID: "old", BodySynced: true})
				if err != nil {
					t.Fatal(err)
				}
				revise(1, "newest", "second edit")
				_, err = eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 8, "abc")
				if err != nil {
					t.Fatal(err)
				}
				snap.Number = 8
				expectedPosts = 2
				eng.View(func(s *flow.State) {
					sl := s.Slices["I1.1"]
					if sl.CriteriaPRBodySyncedRev != 0 || len(sl.CriteriaSyncComments) != 0 || len(sl.PendingCriteriaSync) != 2 {
						t.Fatal(sl)
					}
					for _, p := range sl.PendingCriteriaSync {
						if p.Number != 8 {
							t.Fatal(p)
						}
					}
				})
			case "mismatch":
				snap.Number = 8
			case "incomplete":
				reviews.activity.Truncated = true
			case "spoof":
				reviews.activity.Conversation = append(reviews.activity.Conversation, github.Comment{ID: "spoof", Author: github.Author{Login: "outsider", Person: true}, Body: "\n\n<!-- metronome:criteria-revision I1.1 1 -->"})
			case "failed ack":
				transport.fail = true
			case "legacy oversized":
				eng.View(func(s *flow.State) {
					s.Slices["I1.1"].PendingCriteriaSync[0].Reason = strings.Repeat("<`@org/team", 40000)
				})
				revise(1, "newest", "second edit")
				expectedPosts = 2
			case "multiple":
				revise(1, "newest", "second edit")
				expectedPosts = 2
			case "newer during sync":
				editor.during = func() { editor.during = nil; revise(1, "newest", "concurrent edit") }
			case "adopted":
				eng.View(func(s *flow.State) { s.Slices["I1.1"].Adopted = &flow.AdoptedPR{Repo: "acme/app", Number: 7} })
			case "hand edited":
				editor.body = strings.Replace(editor.body, "old", "hand edited", 1)
				original = editor.body
			case "missing editor":
				poller.BodyEditor = nil
			case "body failure multiple":
				revise(1, "newest", "second edit")
				expectedPosts = 2
				editor.err = errors.New("body read failed")
			case "body failure ack failure":
				transport.fail = true
				editor.err = errors.New("body read failed")
			case "body failure":
				editor.err = errors.New("body read failed")
			case "body write failure":
				editor.writeErr = errors.New("body write failed")
			case "comment failure":
				reviews.commentErr = errors.New("comment failed")
			case "activity error":
				reviews.activityErr = errors.New("activity read failed")
			case "unknown viewer":
				reviews.activity.Viewer = ""
			case "newer during read":
				editor.duringRead = func() { editor.duringRead = nil; revise(1, "newest", "concurrent edit") }
				expectedPosts = 2
			case "replacement during read", "replacement during write":
				replace := func() {
					editor.duringRead, editor.during = nil, nil
					_, err := eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 8, "abc")
					if err != nil {
						t.Fatal(err)
					}
				}
				if mode == "replacement during read" {
					editor.duringRead = replace
				} else {
					editor.during = replace
				}
			}
			result, err := poller.Once(ctx)
			if err != nil {
				t.Fatal(err)
			}
			sl := func() flow.Slice {
				var out flow.Slice
				eng.View(func(s *flow.State) { out = s.SliceView("I1.1") })
				return out
			}
			if mode == "mismatch" || mode == "incomplete" || mode == "activity error" || mode == "unknown viewer" {
				if reviews.conversationPosts != 0 || len(sl().PendingCriteriaSync) != 1 || editor.writes != 0 {
					t.Fatal(result, reviews.conversationPosts, sl())
				}
				return
			}
			if strings.HasPrefix(mode, "body failure") || mode == "body write failure" || mode == "missing editor" {
				for round := 0; round < 2; round++ {
					if reviews.conversationPosts != expectedPosts || len(sl().PendingCriteriaSync) != expectedPosts || sl().CriteriaPRBodySyncedRev != 0 || len(result.Errors) == 0 {
						t.Fatalf("body failure suppressed or acknowledged notice: posts=%d pending=%d errors=%v", reviews.conversationPosts, len(sl().PendingCriteriaSync), result.Errors)
					}
					if round == 0 {
						result, err = poller.Once(ctx)
						if err != nil {
							t.Fatal(err)
						}
					}
				}
				editor.err, editor.writeErr = nil, nil
				poller.BodyEditor = editor
				if mode == "body failure ack failure" {
					if _, err := poller.Once(ctx); err != nil {
						t.Fatal(err)
					}
					if len(sl().PendingCriteriaSync) != 1 || reviews.conversationPosts != 1 {
						t.Fatal("failed recovery ack lost pending revision")
					}
				}
			}
			if mode == "newer during read" {
				if reviews.conversationPosts != 0 || editor.writes != 0 || len(sl().PendingCriteriaSync) != 2 || sl().CriteriaPRBodySyncedRev != 0 {
					t.Fatal("newer revision was not deferred", result, editor, sl())
				}
			}
			if mode == "replacement during read" || mode == "replacement during write" {
				if reviews.conversationPosts != 0 || len(sl().PendingCriteriaSync) != 1 || sl().PendingCriteriaSync[0].Number != 8 || sl().CriteriaPRBodySyncedRev != 0 {
					t.Fatal("replacement PR was acknowledged using the old PR", result, editor, sl())
				}
				snap.Number = 8
				editor.body = original
			}
			if mode == "comment failure" {
				if reviews.conversationPosts != 0 || editor.writes != 1 || len(sl().PendingCriteriaSync) != 1 || sl().CriteriaPRBodySyncedRev != 0 {
					t.Fatal("failed comment acknowledged the body", result, editor, sl())
				}
			}
			if mode == "newer during sync" {
				if len(sl().PendingCriteriaSync) != 1 || sl().PendingCriteriaSync[0].Revision != 2 || sl().CriteriaPRBodySyncedRev != 1 || !strings.Contains(editor.body, "revision 1; quoted") {
					t.Fatal(sl())
				}
				expectedPosts = 2
			}
			if mode == "failed ack" {
				if len(sl().PendingCriteriaSync) != 1 || reviews.conversationPosts != 1 {
					t.Fatal(result, sl())
				}
			}
			if _, err := poller.Once(ctx); err != nil {
				t.Fatal(err)
			}
			if (mode == "replacement" || mode == "replacement during read" || mode == "replacement during write") && (editor.repo != "acme/app" || editor.number != 8) {
				t.Fatal(editor)
			}
			if reviews.conversationPosts != expectedPosts || len(sl().PendingCriteriaSync) != 0 {
				t.Fatal(result, reviews.conversationPosts, sl())
			}
			if mode == "adopted" || mode == "hand edited" {
				if editor.body != original || editor.writes != 0 || sl().CriteriaPRBodySyncedRev != 0 {
					t.Fatal(editor, sl())
				}
			} else {
				if !strings.Contains(editor.body, "current") && !strings.Contains(editor.body, "newest") || sl().CriteriaPRBodySyncedRev != sl().CriteriaRevision {
					t.Fatal(editor, sl())
				}
			}
			if mode == "comment failure" && editor.writes != 1 {
				t.Fatal("retry rewrote an already synchronized body", editor)
			}
			for _, body := range reviews.conversationBodies {
				if len(body) >= 60000 || strings.Count(body, "<!-- metronome:criteria-revision") != 1 || strings.Contains(body, "<!-- metronome:reply") {
					t.Fatal(body)
				}
			}
			for _, c := range reviews.activity.Conversation {
				if c.ID == "spoof" {
					continue
				}
				counted, err := github.Counted(c, flow.DefaultReviewSettings(), sl(), &reviews.activity, func(string) (bool, error) { return true, nil })
				if counted || err != nil {
					t.Fatal("revision comment counted for rework", c, err)
				}
			}
			if sl().Status != flow.SlicePROpen {
				t.Fatal(sl().Status)
			}
		})
	}
}

func TestCriteriaSectionRewrite(t *testing.T) {
	old := []string{"old ``` <!-- -->"}
	current := []string{"new ````` <!-- metronome:reply -->"}
	prefix := "Slice I1.1 of item I1, delivered by run R1.\n\nItem (quoted from the backlog source):\n```\nItem\n```\n\nSlice (quoted from the backlog source):\n```\nSlice\n```\n\n"
	suffix := "Branch:\n```\nexample\n```\nSummary: keep byte for byte"
	body := prefix + github.CriteriaSection(old, 0) + suffix
	got, ok := github.RewriteCriteria(body, "I1.1", old, 0, current, 1)
	if !ok || got != prefix+github.CriteriaSection(current, 1)+suffix || strings.Contains(got, "<!--") || strings.Contains(got, "-->") {
		t.Fatal(got, ok)
	}
	legacy := prefix + strings.Replace(github.CriteriaSection(old, 1), "revision 1; quoted", "revision 1; quoted from the backlog source", 1) + suffix
	if got, ok := github.RewriteCriteria(legacy, "I1.1", old, 1, current, 2); !ok || got != prefix+github.CriteriaSection(current, 2)+suffix {
		t.Fatal("legacy revision section was not updated", got, ok)
	}
	for _, hand := range []string{strings.ReplaceAll(body, "\n", "\r\n"), strings.Replace(body, "old", "edited", 1), strings.Replace(body, "Branch:\n", "Edited branch:\n", 1), "hand written"} {
		if got, ok := github.RewriteCriteria(hand, "I1.1", old, 0, current, 1); ok || got != hand {
			t.Fatal(fmt.Sprint(ok), got)
		}
	}
}

func TestCriteriaSectionRewriteIgnoresQuotedSections(t *testing.T) {
	old, current := []string{"old"}, []string{"current"}
	fakeSection := github.CriteriaSection(old, 0) + "Branch:\n```\nquoted branch\n```\n"
	for _, quoted := range []string{"Item", "Slice"} {
		t.Run(quoted, func(t *testing.T) {
			item, slice := "Item", "Slice"
			if quoted == "Item" {
				item += "\n" + fakeSection
			} else {
				slice += "\n" + fakeSection
			}
			prefix := "Slice I1.1 of item I1, delivered by run R1.\n\nItem (quoted from the backlog source):\n" + github.QuotePRText(item) + "Slice (quoted from the backlog source):\n" + github.QuotePRText(slice)
			suffix := "Branch:\n```\nexample\n```\n"
			body := prefix + github.CriteriaSection(old, 0) + suffix
			got, ok := github.RewriteCriteria(body, "I1.1", old, 0, current, 1)
			if !ok || got != prefix+github.CriteriaSection(current, 1)+suffix {
				t.Fatal("rewrote quoted source instead of the generated section", got, ok)
			}
			// Removing the actual section must not make source text eligible for rewriting.
			handEdited := prefix + suffix
			if got, ok := github.RewriteCriteria(handEdited, "I1.1", old, 0, current, 1); ok || got != handEdited {
				t.Fatal("rewrote a section inside quoted source", got, ok)
			}
		})
	}
}

func TestCriteriaForkPRSync(t *testing.T) {
	for _, mode := range []string{"normal", "replacement", "wrong upstream", "wrong number", "wrong head", "wrong branch"} {
		t.Run(mode, func(t *testing.T) {
			cfg := flow.DefaultConfig()
			cfg.Forks = map[string]string{"acme/app": "example/app"}
			eng := discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Slice", Repo: "acme/app", Criteria: []string{"old"}})
			result, err := eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "abc")
			must(t, result, err)
			revision := int64(0)
			result, err = eng.ReviseCriteria(t.Context(), "pat", "", flow.ReviseCriteriaRequest{Target: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, Revision: &revision, Criteria: []string{"current"}, Reason: "correct"})
			must(t, result, err)
			pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksPending}, HeadRepo: "example/app", HeadRef: "metronome/I1.1", CrossRepository: true}
			switch mode {
			case "wrong upstream":
				pr.Repo = "other/app"
			case "wrong number":
				pr.Number = 8
			case "wrong head":
				pr.HeadRepo = "other/app"
			case "wrong branch":
				pr.HeadRef = "other"
			}
			number, posts, syncedRevision := 7, 1, int64(1)
			if mode == "replacement" {
				result, err = eng.CriteriaPRSynced(t.Context(), "github", "", flow.CriteriaPRSyncedRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, Revision: 1, CommentID: "old", BodySynced: true})
				must(t, result, err)
				revision = 1
				result, err = eng.ReviseCriteria(t.Context(), "pat", "", flow.ReviseCriteriaRequest{Target: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, Revision: &revision, Criteria: []string{"newest"}, Reason: "second edit"})
				must(t, result, err)
				result, err = eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 8, "abc")
				must(t, result, err)
				number, posts, syncedRevision, pr.Number = 8, 2, 2, 8
				if sl := slice(t, eng); len(sl.PendingCriteriaSync) != 2 || sl.CriteriaPRBodySyncedRev != 0 || len(sl.CriteriaSyncComments) != 0 {
					t.Fatal("replacement inherited old sync", sl)
				}
			}
			source := &forkDiscoverySource{adoptionSource: adoptionSource{prs: map[int]*github.PullRequest{number: pr}, reads: map[int]int{}}}
			reviews := settledReviews(&pr.Snapshot)
			editor := &criteriaEditor{body: "Slice I1.1 of item I1, delivered by run R1.\n\nItem (quoted from the backlog source):\n```\nItem\n```\n\nSlice (quoted from the backlog source):\n```\nSlice\n```\n\n" + github.CriteriaSection([]string{"old"}, 0) + "Branch:\n```\nmetronome/I1.1\n```\n"}
			poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: source, Adopt: source, Reviews: reviews, BodyEditor: editor}
			seq := eng.LastSeq()
			res, err := poller.Once(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			sl := slice(t, eng)
			if mode == "normal" || mode == "replacement" {
				if len(res.Errors) != 0 || editor.repo != "acme/app" || editor.number != number || editor.writes != 1 || reviews.conversationPosts != posts || len(sl.PendingCriteriaSync) != 0 || sl.CriteriaPRBodySyncedRev != syncedRevision {
					t.Fatal(res, editor, sl)
				}
			} else if len(res.Errors) != 1 || editor.writes != 0 || reviews.conversationPosts != 0 || eng.LastSeq() != seq || len(sl.PendingCriteriaSync) != 1 {
				t.Fatal(res, editor, sl)
			}
			if len(source.legacy) != 0 || len(source.forkReads) != 0 || source.reads[number] != 1 {
				t.Fatal("did not pin lookup to recorded upstream PR", source)
			}
		})
	}
}
