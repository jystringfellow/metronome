package github_test

import (
	"context"
	"errors"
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

type executionGHMerger struct {
	github.GH
	writes *executionMerger
}

func (m executionGHMerger) PutMerge(ctx context.Context, target github.MergeTarget, method string) (github.MergeOutcome, error) {
	return m.writes.PutMerge(ctx, target, method)
}

func TestPollMergePolicyPermissionDenialPinsManualRecovery(t *testing.T) {
	for _, test := range []struct {
		name, boundary, failure string
		manual                  bool
	}{
		{"rules permission", "rules_branches", "gh: Forbidden (HTTP 403)", true},
		{"protection permission", "branches", "gh: Forbidden (HTTP 403)", true},
		{"methods permission", "graphql_merge_flags", "gh: Forbidden (HTTP 403)", true},
		{"rules primary rate limit", "rules_branches", "gh: API rate limit exceeded (HTTP 403)", false},
		{"rules secondary rate limit", "rules_branches", "gh: secondary rate limit (HTTP 403)", false},
		{"protection rate limit", "branches", "gh: API rate limit exceeded (HTTP 403)", false},
		{"methods rate limit", "graphql_merge_flags", "gh: API rate limit exceeded (HTTP 403)", false},
		{"rules server error", "rules_branches", "gh: unavailable (HTTP 503)", false},
		{"rules too many requests", "rules_branches", "gh: too many requests (HTTP 429)", false},
		{"rules transport error", "rules_branches", "connection reset", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newExecutionFixture(t, 2, false, false, 1)
			denied := true
			reads := 0
			gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				fixture := ""
				query := strings.Join(args, " ")
				switch {
				case args[0] == "pr":
					fixture = "pr_view"
				case slices.Contains(args, "repos/acme/app/rules/branches/trunk"):
					fixture = "rules_branches"
				case slices.Contains(args, "repos/acme/app/branches/trunk"):
					fixture = "branches"
				case strings.Contains(query, "mergeCommitAllowed"):
					fixture = "graphql_merge_flags"
				case strings.Contains(query, "reviewThreads"):
					fixture = "review_activity"
				case strings.Contains(query, "isRequired("):
					fixture = "graphql_required_checks"
				default:
					t.Fatalf("unexpected GitHub call: %q", args)
				}
				if fixture == test.boundary {
					reads++
					if denied {
						return nil, errors.New(test.failure)
					}
				}
				data, err := os.ReadFile(filepath.Join("testdata", "merge", fixture+".json"))
				if err != nil {
					t.Fatal(err)
				}
				body := strings.ReplaceAll(string(data), "c93d9229bbee5cda699d19a474b5eaaef95f77d3", strings.Repeat("b", 40))
				body = strings.ReplaceAll(body, `"rev"`, `"pat"`)
				body = strings.ReplaceAll(body, `"mergeCommitAllowed":true`, `"mergeCommitAllowed":false`)
				return []byte(body), nil
			}}
			f.poller.Merger = executionGHMerger{GH: gh, writes: f.merger}
			for round := range 2 {
				f.poll()
				sl := f.view()
				if f.merger.puts != 0 || sl.LastAutoMergeAttempt != nil {
					t.Fatal("unreadable policy authorized an attempt or PUT", round, sl, f.merger.puts)
				}
				if test.manual {
					if sl.AutoMergeHold != nil || sl.AutoMergeManualHead != sl.PR.HeadSHA || sl.MergeAsk == nil {
						t.Fatal("permission denial must end hold and pin manual recovery", round, sl)
					}
				} else if sl.AutoMergeHold == nil || sl.AutoMergeHold.AttemptID != "" || sl.AutoMergeManualHead != "" {
					t.Fatal("transient policy read consumed automatic authorization", sl)
				}
			}
			if reads == 0 {
				t.Fatal("policy read was never exercised")
			}
			beforeRestart := autoExecutionState(f.engine)
			var err error
			f.engine, err = flow.NewEngine(t.Context(), f.cfg, f.storage, func() time.Time { return f.now })
			if err != nil {
				t.Fatal(err)
			}
			f.handler = api.Handler(f.engine)
			if autoExecutionState(f.engine) != beforeRestart {
				t.Fatal("policy fallback changed during replay")
			}
			denied = false
			for range 2 {
				f.poll()
			}
			sl := f.view()
			if test.manual {
				if f.merger.puts != 0 || sl.Status != flow.SliceApproved || sl.MergeAsk == nil || sl.AutoMergeHold != nil || sl.AutoMergeManualHead != sl.PR.HeadSHA {
					t.Fatal("restored policy access resumed automatic merging", sl, f.merger.puts)
				}
			} else if f.merger.puts != 1 || sl.Status != flow.SliceMerged {
				t.Fatal("transient policy read did not recover", sl, f.merger.puts)
			}
		})
	}
}
