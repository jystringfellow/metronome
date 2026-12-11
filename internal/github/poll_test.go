package github_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/store"
)

type handlerTransport struct{ h http.Handler }

func (ht handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	ht.h.ServeHTTP(rec, r)
	return rec.Result(), nil
}

type countingTransport struct {
	handlerTransport
	posts int
}

func (ct *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && r.URL.Path != "/v1/github/review-read" {
		ct.posts++
	}
	return ct.handlerTransport.RoundTrip(r)
}

type fakeGitHub map[string]*github.Snapshot

type discoverySource struct {
	legacy, discovered []string
	scopes             []github.BranchPRScope
	lookup             func(repo, branch string) (*github.PullRequest, error)
	snapshot           *github.Snapshot
}

type forkDiscoverySource struct {
	discoverySource
	adoptionSource
	forkReads []string
	pr        *github.PullRequest
	forkErr   error
}

func (source *forkDiscoverySource) ForkPR(_ context.Context, repo, pushRepo, branch string, includeClosed bool, _ github.BranchPRScope) (*github.PullRequest, error) {
	source.forkReads = append(source.forkReads, fmt.Sprintf("%s %s %s %t", repo, pushRepo, branch, includeClosed))
	return source.pr, source.forkErr
}

func (source *discoverySource) PRForBranch(_ context.Context, repo, branch string) (*github.Snapshot, error) {
	source.legacy = append(source.legacy, repo+" "+branch)
	return source.snapshot, nil
}

func (source *discoverySource) BranchPR(_ context.Context, repo, branch string, scope github.BranchPRScope) (*github.PullRequest, error) {
	source.scopes = append(source.scopes, scope)
	source.discovered = append(source.discovered, repo+" "+branch)
	return source.lookup(repo, branch)
}

func operatedConfig() flow.Config {
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	return cfg
}

func discoveryEngine(t *testing.T, specs ...flow.SliceSpec) *flow.Engine {
	t.Helper()
	return discoveryEngineWithClock(t, nil, specs...)
}

func discoveryEngineWithClock(t *testing.T, now func() time.Time, specs ...flow.SliceSpec) *flow.Engine {
	return discoveryEngineWithConfig(t, flow.DefaultConfig(), now, specs...)
}

func discoveryEngineWithConfig(t *testing.T, cfg flow.Config, now func() time.Time, specs ...flow.SliceSpec) *flow.Engine {
	return discoveryEngineWithStore(t, cfg, store.NewMemory(), now, specs...)
}

func discoveryEngineWithStore(t *testing.T, cfg flow.Config, storage flow.Store, now func() time.Time, specs ...flow.SliceSpec) *flow.Engine {
	t.Helper()
	ctx := t.Context()
	cfg.CriteriaSyncActor = "github"
	eng, err := flow.NewEngine(ctx, cfg, storage, now)
	if err != nil {
		t.Fatal(err)
	}
	r, err := eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat", PredictedTier: intp(1), Slices: specs}})
	must(t, r, err)
	r, err = eng.StartPlan(ctx, "pat", "", "", "I1")
	must(t, r, err)
	r, err = eng.ApprovePlan(ctx, "pat", "", "I1", nil)
	must(t, r, err)
	for index := range specs {
		r, err = eng.Claim(ctx, "laptop", "", "laptop", "", fmt.Sprintf("I1.%d", index+1))
		must(t, r, err)
		r, err = eng.Submit(ctx, "laptop", "", fmt.Sprintf("R%d", index+1), fmt.Sprintf("metronome/I1.%d", index+1))
		must(t, r, err)
	}
	return eng
}

func discoveryPoll(t *testing.T, eng *flow.Engine, source github.Source) (*countingTransport, func() github.PollResult) {
	t.Helper()
	transport := &countingTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
	poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: transport}}, Source: source, Reviews: settledReviews(&github.Snapshot{HeadSHA: "abc"})}
	return transport, func() github.PollResult {
		t.Helper()
		res, err := poller.Once(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
}

func discoveryItemState(eng *flow.Engine) (status flow.ItemStatus, usage flow.StageUsage) {
	eng.View(func(state *flow.State) {
		status, usage = state.Items["I1"].Status, state.StageUsage("default")
	})
	return status, usage
}

func TestPollDiscoversOpenPRAfterEmptyAndClosedOnlyRounds(t *testing.T) {
	eng := discoveryEngine(t, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
	const matchingHead = `"head":{"ref":"metronome/I1.1","repo":{"full_name":"acme/app"}}`
	listing := `[]`
	listCalls := 0
	source := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "api":
			if args[1] == "graphql" {
				return requiredNodesPage("abc", `{"__typename":"StatusContext","context":"CI","state":"SUCCESS","isRequired":true}`), nil
			}
			listCalls++
			return []byte(listing), nil
		case "pr":
			if args[1] == "view" && args[2] == "7" {
				return []byte(`{"number":7,"state":"OPEN","reviewDecision":"","headRefOid":"abc","headRefName":"metronome/I1.1","headRepository":{"name":"app"},"headRepositoryOwner":{"login":"acme"},"statusCheckRollup":[{"name":"CI","status":"COMPLETED","conclusion":"SUCCESS"}]}`), nil
			}
		}
		t.Fatalf("unexpected GitHub command: %v", args)
		return nil, nil
	}}
	transport, poll := discoveryPoll(t, eng, source)
	before := slice(t, eng)
	status, usage := discoveryItemState(eng)
	if before.Status != flow.SliceSubmitted || !before.HoldsExecute || !before.HoldsReview || usage.Execute == 0 || usage.Review == 0 {
		t.Fatal(before, status, usage)
	}
	closed := `[{"number":6,"state":"closed",` + matchingHead + `}]`
	for _, listing = range []string{`[]`, `[]`, closed, closed} {
		res := pollWithoutWrites(t, eng, transport, poll)
		afterStatus, afterUsage := discoveryItemState(eng)
		if len(res.Notes)+len(res.Errors) != 0 || !reflect.DeepEqual(slice(t, eng), before) || afterStatus != status || afterUsage != usage {
			t.Fatal(res, slice(t, eng), afterStatus, afterUsage)
		}
	}
	listing = `[{"number":7,"state":"open",` + matchingHead + `}]`
	wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review")
	if sl := slice(t, eng); listCalls != 5 || sl.PR == nil || sl.PR.Number != 7 || sl.Status != flow.SliceInReview {
		t.Fatal(listCalls, sl)
	}
}

func TestPollDiscoversPRWithCommandBeforeRecording(t *testing.T) {
	for _, test := range []struct {
		name   string
		offset time.Duration
		legacy bool
	}{
		{name: "after submit", offset: 10 * time.Second},
		{name: "before submit", offset: -10 * time.Second},
		{name: "before submit on a legacy log", offset: -10 * time.Second, legacy: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			submitted := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
			clock := submitted
			now := func() time.Time { return clock }
			var storage flow.Store = store.NewMemory()
			if test.legacy {
				storage = legacyStore{storage}
			}
			eng := discoveryEngineWithStore(t, flow.DefaultConfig(), storage, now, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
			clock = submitted.Add(36 * time.Second)
			pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess}}
			source := &discoverySource{lookup: func(_, _ string) (*github.PullRequest, error) { return pr, nil }, snapshot: &pr.Snapshot}
			comment := github.Comment{ID: "C1", Author: github.Author{Login: "pat", Person: true}, Body: "/metronome fix", CreatedAt: submitted.Add(test.offset), URL: "https://example.com/C1"}
			reviews := settledReviews(&pr.Snapshot)
			reviews.activity.Conversation = []github.Comment{comment}
			transport := &countingTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
			poller := github.Poller{
				Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: transport}},
				Source: source, Reviews: reviews, Now: now, Skipped: &github.SkippedCommands{},
			}
			poll := func() github.PollResult {
				t.Helper()
				res, err := poller.Once(t.Context())
				if err != nil || len(res.Errors) != 0 {
					t.Fatal(res, err)
				}
				return res
			}
			before := eng.LastSeq()
			res := poll()
			sl := slice(t, eng)
			if len(source.discovered) != 1 || len(source.legacy) != 0 || sl.PR == nil || !sl.PR.CommandsFrom.Equal(submitted) || !sl.PR.FirstSeenAt.Equal(clock) {
				t.Fatal(source, sl.PR)
			}
			wantEvents := []string{flow.EvPROpened, flow.EvChecksCompleted, flow.EvReviewCommandsTracked, flow.EvPRReadyForReview}
			if test.offset > 0 || !test.legacy {
				wantEvents = append(wantEvents, flow.EvReviewReworkRequested)
			}
			var recorded []string
			for _, event := range eng.EventsAfter(before, 0) {
				recorded = append(recorded, event.Type)
			}
			if !slices.Equal(recorded, wantEvents) {
				t.Fatalf("persisted events = %v, want %v", recorded, wantEvents)
			}
			if test.offset > 0 || !test.legacy {
				wantRecorded(t, res, "pr-opened", "checks", "ready-for-review", "review-rework")
				want := []flow.ReviewComment{{Kind: "conversation", ID: "C1", Author: "pat", URL: comment.URL, CreatedAt: comment.CreatedAt}}
				if len(res.Notes) != 0 || !reflect.DeepEqual(sl.ReviewComments, want) {
					t.Fatal(res.Notes, sl.ReviewComments)
				}
				return
			}
			wantRecorded(t, res, "pr-opened", "checks", "ready-for-review")
			wantNotes := []string{"I1.1: review command https://example.com/C1 by pat at 2026-12-02T08:59:50Z is at or before the submit cutoff (2026-12-02T09:00:00Z); not acted on"}
			if !slices.Equal(res.Notes, wantNotes) || sl.Status != flow.SliceInReview || len(sl.ReviewComments) != 0 {
				t.Fatal(res.Notes, sl)
			}
			if res := pollWithoutWrites(t, eng, transport, poll); len(res.Notes) != 0 {
				t.Fatal(res.Notes)
			}
			poller.Skipped = &github.SkippedCommands{}
			if res := pollWithoutWrites(t, eng, transport, poll); !slices.Equal(res.Notes, wantNotes) {
				t.Fatal(res.Notes)
			}
		})
	}
}

func TestPollDiscoversMergedPR(t *testing.T) {
	for _, missingMerger := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing merger=%t", missingMerger), func(t *testing.T) {
			eng := discoveryEngine(t, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
			mergedAt := slice(t, eng).SubmittedAt.Add(time.Minute)
			mergeCommit := strings.Repeat("a", 40)
			pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PRMerged, MergedBy: "pat", MergeCommit: mergeCommit, MergedAt: mergedAt}}
			source := &discoverySource{lookup: func(_, _ string) (*github.PullRequest, error) { return pr, nil }}
			transport, poll := discoveryPoll(t, eng, source)
			if missingMerger {
				pr.MergedBy = ""
				before := slice(t, eng)
				status, usage := discoveryItemState(eng)
				res := pollWithoutWrites(t, eng, transport, poll)
				afterStatus, afterUsage := discoveryItemState(eng)
				if !strings.Contains(strings.Join(res.Notes, "\n"), "who merged") || !reflect.DeepEqual(slice(t, eng), before) || afterStatus != status || afterUsage != usage {
					t.Fatal(res, slice(t, eng), afterStatus, afterUsage)
				}
				pr.MergedBy = "pat"
			}
			res := poll()
			wantRecorded(t, res, "pr-opened", "merged")
			if req := res.Recorded[1].Request; req.By != "pat" || req.MergeCommit != mergeCommit || !req.MergedAt.Equal(mergedAt) {
				t.Fatal(req)
			}
			var recorded []string
			for _, event := range eng.EventsAfter(0, 0) {
				switch event.Type {
				case flow.EvPROpened, flow.EvPRApproved, flow.EvPRMerged:
					recorded = append(recorded, event.Type)
					var detail struct {
						By string
						flow.MergeDetails
					}
					if err := json.Unmarshal(event.Data, &detail); err != nil {
						t.Fatal(err)
					}
					if (event.Type == flow.EvPRApproved && detail.By != "pat") || (event.Type == flow.EvPRMerged && (detail.MergeCommit != mergeCommit || !detail.MergedAt.Equal(mergedAt))) {
						t.Fatal(event.Type, detail)
					}
				}
			}
			if !slices.Equal(recorded, []string{flow.EvPROpened, flow.EvPRApproved, flow.EvPRMerged}) {
				t.Fatal(recorded)
			}
			status, usage := discoveryItemState(eng)
			if sl := slice(t, eng); sl.Status != flow.SliceMerged || sl.HoldsExecute || sl.HoldsReview || status != flow.ItemDone || usage != (flow.StageUsage{}) {
				t.Fatal(sl, status, usage)
			}
			pollWithoutWrites(t, eng, transport, poll)
			wantReads := 1
			if missingMerger {
				wantReads++
			}
			if len(source.discovered) != wantReads || len(source.legacy) != 0 {
				t.Fatal(source.discovered, source.legacy)
			}
		})
	}
}

func TestPollIgnoresOldMergedPRFromReusedBranch(t *testing.T) {
	eng := discoveryEngine(t, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
	before := slice(t, eng)
	status, usage := discoveryItemState(eng)
	pr := &github.PullRequest{Snapshot: github.Snapshot{
		Repo: before.Repo, Number: 7, HeadSHA: "abc", State: github.PRMerged,
		MergedBy: "pat", MergedAt: before.SubmittedAt.Add(-time.Hour),
	}}
	source := &discoverySource{lookup: func(_, _ string) (*github.PullRequest, error) { return pr, nil }}
	transport, poll := discoveryPoll(t, eng, source)
	for range 2 {
		res := pollWithoutWrites(t, eng, transport, poll)
		afterStatus, afterUsage := discoveryItemState(eng)
		if len(res.Errors) != 0 || len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "never recorded") ||
			!reflect.DeepEqual(slice(t, eng), before) || afterStatus != status || afterUsage != usage {
			t.Fatal(res, slice(t, eng), afterStatus, afterUsage)
		}
	}
	pr = &github.PullRequest{Snapshot: github.Snapshot{Repo: before.Repo, Number: 8, HeadSHA: "def", State: github.PROpen}}
	wantRecorded(t, poll(), "pr-opened")
	if sl := slice(t, eng); sl.PR == nil || sl.PR.Number != 8 || len(source.discovered) != 3 {
		t.Fatal(sl, source.discovered)
	}
}

func TestPollForkIgnoresOldDiscoveredMerge(t *testing.T) {
	cfg := flow.DefaultConfig()
	cfg.Forks = map[string]string{"acme/app": "example/app"}
	eng := discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
	before := slice(t, eng)
	pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: before.Repo, Number: 7, HeadSHA: "abc", State: github.PRMerged, MergedBy: "pat", MergedAt: before.SubmittedAt.Add(-time.Hour)}, HeadRepo: "example/app", HeadRef: before.Branch}
	source := &forkDiscoverySource{pr: pr}
	transport, poll := discoveryPoll(t, eng, source)
	res := pollWithoutWrites(t, eng, transport, poll)
	if len(res.Errors) != 0 || !strings.Contains(strings.Join(res.Notes, "\n"), "never recorded") || !reflect.DeepEqual(slice(t, eng), before) || len(source.forkReads) != 1 || len(source.legacy) != 0 {
		t.Fatal(res, source)
	}
}

func TestPollForkDiscoveryAndRecordedMerge(t *testing.T) {
	cfg := flow.DefaultConfig()
	cfg.Forks = map[string]string{"acme/app": "example/app"}
	trust, logins := "logins", []string{"pat"}
	cfg.WorkstreamDefaults.Review = flow.PartialReviewSettings{Trust: &trust, Logins: &logins}
	eng := discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
	before := slice(t, eng)
	pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: before.Repo, Number: 8, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, MergedBy: "pat"}, HeadRepo: "example/app", HeadRef: before.Branch, CrossRepository: true}
	source := &forkDiscoverySource{pr: pr, adoptionSource: adoptionSource{prs: map[int]*github.PullRequest{}, reads: map[int]int{}}}
	reviews := settledReviews(&pr.Snapshot)
	reviews.permissionErr = errors.New("collaborator permission unavailable")
	poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: source, Adopt: source, Reviews: reviews}
	poll := func() github.PollResult {
		t.Helper()
		res, err := poller.Once(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	source.adoptionSource.prs[8] = pr
	wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review")
	pr.HeadRepo = "other/app"
	if res := poll(); len(res.Errors) != 1 || len(res.Recorded) != 0 {
		t.Fatal(res)
	}
	pr.HeadRepo = "example/app"
	pr.HeadRef = "wrong-branch"
	if res := poll(); len(res.Errors) != 1 || len(res.Recorded) != 0 {
		t.Fatal(res)
	}
	pr.HeadRef = before.Branch
	pr.Number = 9
	if res := poll(); len(res.Errors) != 1 || len(res.Recorded) != 0 {
		t.Fatal(res)
	}
	pr.Number = 8
	reviews.activity.Conversation = []github.Comment{{ID: "C1", Author: github.Author{Login: "pat", Person: true}, Body: "/metronome fix", CreatedAt: before.SubmittedAt.Add(time.Second)}}
	wantRecorded(t, poll(), "review-command", "review-rework")
	if sl := slice(t, eng); sl.Status != flow.SliceQueued || !sl.Rework || sl.PushRepo != "example/app" {
		t.Fatal(sl)
	}
	result, err := eng.Claim(t.Context(), "laptop", "", "laptop", "", "I1.1")
	must(t, result, err)
	result, err = eng.Submit(t.Context(), "laptop", "", "R2", before.Branch)
	must(t, result, err)
	pr.HeadSHA = "def"
	if res := poll(); len(res.Errors) != 0 {
		t.Fatal(res)
	}
	pr.State, pr.MergedAt = github.PRMerged, before.SubmittedAt.Add(time.Hour)
	wantRecorded(t, poll(), "merged")
	if sl := slice(t, eng); sl.Status != flow.SliceMerged || sl.PR.Number != 8 || source.reads[8] != 6 || len(source.forkReads) != 1 || len(source.legacy) != 0 || len(source.discovered) != 0 {
		t.Fatal(sl, source)
	}
	for _, read := range source.forkReads {
		if read != "acme/app example/app metronome/I1.1 false" {
			t.Fatal(read)
		}
	}
}

func TestPollRecordedForkRejectsInconsistentURL(t *testing.T) {
	for _, badURL := range []string{
		"https://github.com/other/app/pull/91",
		"https://github.com/acme/app/pull/92",
		"https://github.com/%zz",
	} {
		t.Run(badURL, func(t *testing.T) {
			cfg := flow.DefaultConfig()
			cfg.Forks = map[string]string{"acme/app": "example/app"}
			eng := discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
			state, link := "OPEN", "https://github.com/acme/app/pull/91"
			listReads, detailReads := 0, 0
			source := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				switch {
				case slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/pulls?head=example%3Ametronome%2FI1.1&per_page=100&state=all"}):
					listReads++
					return []byte(`[{"number":91,"state":"open","head":{"ref":"metronome/I1.1","repo":{"full_name":"example/app"}}}]`), nil
				case len(args) == 7 && slices.Equal(args[:6], []string{"pr", "view", "91", "--repo", "acme/app", "--json"}):
					detailReads++
					return fmt.Appendf(nil, `{"number":91,"url":%q,"state":%q,"reviewDecision":"","headRefOid":"abc","headRefName":"metronome/I1.1","headRepository":{"name":"app"},"headRepositoryOwner":{"login":"example"},"isCrossRepository":true,"mergedBy":{"login":"pat"},"statusCheckRollup":[{"__typename":"StatusContext","context":"CI","state":"PENDING"}]}`, link, state), nil
				case len(args) > 1 && args[0] == "api" && args[1] == "graphql":
					return requiredNodesPage("abc", `{"__typename":"StatusContext","context":"CI","state":"PENDING","isRequired":true}`), nil
				default:
					t.Fatalf("unexpected GitHub command: %v", args)
					return nil, nil
				}
			}}
			poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: source, Adopt: source}
			poll := func() github.PollResult {
				t.Helper()
				res, err := poller.Once(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			wantRecorded(t, poll(), "pr-opened")
			before, seq := slice(t, eng), eng.LastSeq()
			state, link = "MERGED", badURL
			res := poll()
			if len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "acme/app#91") || len(res.Recorded) != 0 || eng.LastSeq() != seq || !reflect.DeepEqual(slice(t, eng), before) {
				t.Fatalf("inconsistent URL changed recorded PR: result=%+v slice=%+v", res, slice(t, eng))
			}
			link = "https://github.com/ACME/App/pull/91"
			wantRecorded(t, poll(), "merged")
			if got := slice(t, eng); got.Status != flow.SliceMerged || listReads != 1 || detailReads != 3 {
				t.Fatal(got, listReads, detailReads)
			}
		})
	}
}

func TestPollRecordedForkHeadRefusals(t *testing.T) {
	for _, field := range []string{"missing repo", "missing branch", "wrong repo", "wrong upstream", "wrong branch", "wrong number"} {
		t.Run(field, func(t *testing.T) {
			cfg := flow.DefaultConfig()
			cfg.Forks = map[string]string{"acme/app": "example/app"}
			eng := discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
			result, err := eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "abc")
			must(t, result, err)
			result, err = eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "abc", true)
			must(t, result, err)
			result, err = eng.ReadyForReview(t.Context(), "github", "", "I1.1")
			must(t, result, err)
			before, seq := slice(t, eng), eng.LastSeq()
			pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "def", State: github.PRMerged, MergedBy: "pat"}, HeadRepo: "example/app", HeadRef: before.Branch}
			switch field {
			case "missing repo":
				pr.HeadRepo = ""
			case "missing branch":
				pr.HeadRef = ""
			case "wrong repo":
				pr.HeadRepo = "other/app"
			case "wrong upstream":
				pr.Repo = "other/app"
			case "wrong branch":
				pr.HeadRef = "Topic"
			case "wrong number":
				pr.Number = 8
			}
			source := &forkDiscoverySource{adoptionSource: adoptionSource{prs: map[int]*github.PullRequest{7: pr}, reads: map[int]int{}}}
			poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: source, Adopt: source}
			res, err := poller.Once(t.Context())
			if err != nil || len(res.Errors) != 1 || len(res.Recorded) != 0 || eng.LastSeq() != seq || !reflect.DeepEqual(slice(t, eng), before) || source.reads[7] != 1 || len(source.forkReads) != 0 || len(source.legacy) != 0 || len(source.discovered) != 0 {
				t.Fatal(res, err, slice(t, eng), source)
			}
		})
	}
}

func TestPollForkReplacement(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		for _, method := range []string{"once", "follow"} {
			t.Run(fmt.Sprintf("ordered=%t/%s", deferred, method), func(t *testing.T) {
				for _, mode := range []string{"closed", "missing", "new branch", "new branch closed", "wrong head", "lookup error", "recorded error", "adopted closed", "adopted missing"} {
					t.Run(mode, func(t *testing.T) {
						cfg := flow.DefaultConfig()
						cfg.WorkstreamDefaults.Merge.LandOlderFirst = &deferred
						cfg.Forks = map[string]string{"acme/app": "example/app"}
						adopted := strings.HasPrefix(mode, "adopted")
						var eng *flow.Engine
						if adopted {
							var err error
							eng, err = flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
							if err != nil {
								t.Fatal(err)
							}
							result, err := eng.AdoptPR(t.Context(), "github", "", flow.Adoption{Repo: "acme/app", Number: 7, HeadRepo: "example/app", Branch: "topic", HeadSHA: "abc", Author: "pat", Title: "Example"})
							must(t, result, err)
						} else {
							eng = discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
							result, err := eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "abc")
							must(t, result, err)
						}
						old := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PRClosed}, HeadRepo: "example/app", HeadRef: slice(t, eng).Branch}
						if strings.HasPrefix(mode, "new branch") {
							old.State = github.PROpen
							result, err := eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "abc", false)
							must(t, result, err)
							result, err = eng.Claim(t.Context(), "laptop", "", "laptop", "", "I1.1")
							must(t, result, err)
							result, err = eng.Submit(t.Context(), "laptop", "", "R2", "new-topic")
							must(t, result, err)
						}
						if mode == "new branch closed" {
							old.State = github.PRClosed
						}
						candidate := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 8, HeadSHA: "def", State: github.PROpen}, HeadRepo: "example/app", HeadRef: slice(t, eng).Branch}
						source := &forkDiscoverySource{pr: candidate, adoptionSource: adoptionSource{prs: map[int]*github.PullRequest{7: old, 8: candidate}, reads: map[int]int{}, errs: map[int]error{}}}
						if strings.HasSuffix(mode, "missing") {
							delete(source.prs, 7)
						}
						if mode == "wrong head" {
							candidate.HeadRepo = "other/app"
						}
						if mode == "lookup error" {
							source.forkErr = errors.New("lookup unavailable")
						}
						if mode == "recorded error" {
							source.errs[7] = errors.New("detail unavailable")
						}
						poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: source, Adopt: source, Reviews: settledReviews(&candidate.Snapshot)}
						poll := func() (github.PollResult, error) {
							if method == "follow" {
								return poller.Follow(t.Context(), "I1.1")
							}
							return poller.Once(t.Context())
						}
						replaces := mode == "closed" || mode == "new branch closed" || !deferred && (mode == "missing" || mode == "new branch")
						waiting := deferred && (mode == "missing" || mode == "new branch")
						before := eng.LastSeq()
						res, err := poll()
						if err != nil {
							t.Fatal(err)
						}
						if replaces {
							if len(res.Errors) != 0 || slice(t, eng).PR.Number != 8 {
								t.Fatal(res, slice(t, eng))
							}
						} else if eng.LastSeq() != before || len(res.Recorded) != 0 || slice(t, eng).PR.Number != 7 || waiting && len(res.Errors) != 0 {
							t.Fatal(res, slice(t, eng))
						}
						wantReads := 1
						if adopted || mode == "recorded error" || waiting {
							wantReads = 0
						}
						if len(source.forkReads) != wantReads || source.reads[7] != 1 || len(source.legacy) != 0 {
							t.Fatal(source)
						}
						if replaces {
							candidate.HeadChecks = github.ChecksSuccess
							res, err = poll()
							if err != nil || len(res.Errors) != 0 || slice(t, eng).PR.Number != 8 || slice(t, eng).Status != flow.SliceInReview {
								t.Fatal(res, err, slice(t, eng))
							}
							candidate.State, candidate.MergedBy = github.PRMerged, "pat"
							candidate.MergedAt = slice(t, eng).SubmittedAt.Add(time.Hour)
							res, err = poll()
							if err != nil || len(res.Errors) != 0 || slice(t, eng).Status != flow.SliceMerged || slice(t, eng).PR.Number != 8 || source.reads[8] != 2 || source.reads[7] != 1 || len(source.forkReads) != 1 || len(source.legacy) != 0 || len(source.discovered) != 0 {
								t.Fatal(res, err, slice(t, eng), source)
							}
						}
					})
				}
			})
		}
	}
}

func TestPollSelectsBranchDiscoveryOnlyForUnlinkedSubmissions(t *testing.T) {
	board := api.Board{Slices: []flow.Slice{
		{ID: "I1.1", Status: flow.SliceSubmitted, Repo: "acme/app", Branch: "submitted"},
		{ID: "I1.2", Status: flow.SliceInReview, Repo: "acme/app", Branch: "linked", PR: &flow.PR{Repo: "acme/app", Number: 2}},
		{ID: "I1.3", Status: flow.SliceSubmitted, Repo: "acme/app"},
		{ID: "I1.4", Status: flow.SliceQueued, Repo: "acme/app", Branch: "rework", Rework: true, PR: &flow.PR{Repo: "acme/app", Number: 4}},
		{ID: "I1.5", Status: flow.SliceSubmitted, Repo: "acme/app", Branch: "adopted", Adopted: &flow.AdoptedPR{Repo: "acme/app", Number: 5}},
	}}
	transport := handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != "/v1/board" {
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		}
		if err := json.NewEncoder(w).Encode(board); err != nil {
			t.Fatal(err)
		}
	})}
	source := &discoverySource{lookup: func(_, _ string) (*github.PullRequest, error) { return nil, nil }}
	adopt := &adoptionSource{reads: map[int]int{}}
	poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, Source: source, Adopt: adopt}
	res, err := poller.Once(t.Context())
	if err != nil || len(res.Errors) != 0 || !slices.Equal(source.discovered, []string{"acme/app submitted"}) ||
		!slices.Equal(source.legacy, []string{"acme/app linked", "acme/app rework"}) || !reflect.DeepEqual(adopt.reads, map[int]int{4: 1, 5: 1}) {
		t.Fatal(res, err, source.discovered, source.legacy, adopt.reads)
	}
}

func TestPollIsolatesBranchDiscoveryErrors(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing installation=%t", missing), func(t *testing.T) {
			eng := discoveryEngine(t,
				flow.SliceSpec{Title: "First", Repo: "acme/app"},
				flow.SliceSpec{Title: "Second", Repo: "acme/app"},
				flow.SliceSpec{Title: "Third", Repo: "acme/web"})
			before := slice(t, eng)
			source := &discoverySource{lookup: func(repo, branch string) (*github.PullRequest, error) {
				if missing && repo == "acme/app" {
					return nil, &githubapp.NotInstalledError{Owner: "acme"}
				}
				if branch == "metronome/I1.1" {
					return nil, errors.New("lookup failed")
				}
				if branch == "metronome/I1.2" {
					return nil, nil
				}
				return &github.PullRequest{Snapshot: github.Snapshot{Repo: repo, Number: 8, HeadSHA: "abc", State: github.PROpen}}, nil
			}}
			_, poll := discoveryPoll(t, eng, source)
			res := poll()
			wantError := "I1.1: lookup failed"
			if missing {
				wantError = "acme/app:"
			}
			wantRecorded(t, res, "pr-opened")
			if len(res.Errors) != 1 || !strings.Contains(res.Errors[0], wantError) || !reflect.DeepEqual(slice(t, eng), before) ||
				res.Recorded[0].Request.SliceID != "I1.3" || len(source.discovered) != 3 || len(source.legacy) != 0 {
				t.Fatal(res, source.discovered, source.legacy, slice(t, eng))
			}
		})
	}
}

func TestPollNotesBranchRepoMismatchAndContinues(t *testing.T) {
	eng := discoveryEngine(t,
		flow.SliceSpec{Title: "First", Repo: "acme/app"},
		flow.SliceSpec{Title: "Second", Repo: "acme/app"})
	before := slice(t, eng)
	source := &discoverySource{lookup: func(repo, branch string) (*github.PullRequest, error) {
		if branch == before.Branch {
			return nil, &github.BranchRepoMismatchError{Repo: repo, Branch: branch, Found: []string{"acme/renamed"}}
		}
		return &github.PullRequest{Snapshot: github.Snapshot{Repo: repo, Number: 8, HeadSHA: "abc", State: github.PROpen}}, nil
	}}
	_, poll := discoveryPoll(t, eng, source)
	res := poll()
	wantRecorded(t, res, "pr-opened")
	if len(res.Errors) != 0 || len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "I1.1: ") ||
		!strings.Contains(res.Notes[0], "acme/renamed") || !reflect.DeepEqual(slice(t, eng), before) ||
		res.Recorded[0].Request.SliceID != "I1.2" || len(source.discovered) != 2 {
		t.Fatal(res, source.discovered, slice(t, eng))
	}
}

type fakeReviews struct {
	activity                                    github.Activity
	activityCalls                               int
	threadPosts, conversationPosts, resolutions int
	now                                         func() time.Time
	head                                        func() string
	decision                                    func() (string, bool)
	activityErr, permissionErr                  error
	commentErr, resolutionErr                   error
	threadBodies, conversationBodies            []string
	reactionCalls                               map[string]int
	reactionErr                                 error
	reactionHangs                               bool
}

func (source *fakeReviews) ReactToComment(ctx context.Context, _ string, id string) error {
	if source.reactionCalls == nil {
		source.reactionCalls = map[string]int{}
	}
	source.reactionCalls[id]++
	if source.reactionHangs {
		<-ctx.Done()
		return ctx.Err()
	}
	return source.reactionErr
}

func settledReviews(snap *github.Snapshot) *fakeReviews {
	return &fakeReviews{activity: github.Activity{Visibility: "PRIVATE", Viewer: "example[bot]"}, head: func() string { return snap.HeadSHA }, decision: func() (string, bool) { return snap.ReviewDecision, snap.ReviewDecisionUnknown }, now: time.Now}
}

type snapshotVerdictReviews struct {
	*fakeReviews
	snap *github.Snapshot
}

func (source snapshotVerdictReviews) Activity(ctx context.Context, repo string, number int) (*github.Activity, error) {
	activity, err := source.fakeReviews.Activity(ctx, repo, number)
	activity.ReviewBodies = nil
	for _, verdict := range source.snap.Reviews {
		activity.ReviewBodies = append(activity.ReviewBodies, github.ReviewBody{State: verdict.State, CommitSHA: verdict.CommitSHA,
			Comment: github.Comment{ID: verdict.ID, Author: github.Author{Login: verdict.Author, Person: true}, CreatedAt: verdict.SubmittedAt}})
	}
	return activity, err
}

func (source *fakeReviews) Activity(context.Context, string, int) (*github.Activity, error) {
	source.activityCalls++
	if source.decision != nil {
		source.activity.ReviewDecision, source.activity.ReviewDecisionUnknown = source.decision()
	}
	if source.head != nil {
		source.activity.HeadSHA = source.head()
	}
	return &source.activity, source.activityErr
}
func (source *fakeReviews) CanWrite(context.Context, string, string) (bool, error) {
	return true, source.permissionErr
}
func (source *fakeReviews) ReplyToThread(_ context.Context, _ string, _ int, id, body string) (string, error) {
	source.threadPosts++
	replyID := fmt.Sprintf("P%d", source.threadPosts)
	for index := range source.activity.Threads {
		thread := &source.activity.Threads[index]
		if thread.ID == id {
			source.threadBodies = append(source.threadBodies, body)
			thread.Comments = append(thread.Comments, github.Comment{ID: replyID, Body: body, Author: github.Author{Login: strings.TrimSuffix(source.activity.Viewer, "[bot]"), Bot: true}, CreatedAt: source.now()})
			return replyID, nil
		}
	}
	return "", fmt.Errorf("unknown thread")
}
func (source *fakeReviews) ResolveThread(_ context.Context, _ string, id string) error {
	if source.resolutionErr != nil {
		return source.resolutionErr
	}
	for index := range source.activity.Threads {
		thread := &source.activity.Threads[index]
		if thread.ID == id {
			thread.Resolved = true
			source.resolutions++
			return nil
		}
	}
	return fmt.Errorf("unknown thread")
}
func (source *fakeReviews) CommentOnPR(_ context.Context, _ string, _ int, body string) (string, error) {
	if source.commentErr != nil {
		err := source.commentErr
		source.commentErr = nil
		return "", err
	}
	source.conversationPosts++
	source.conversationBodies = append(source.conversationBodies, body)
	id := fmt.Sprintf("Q%d", source.conversationPosts)
	source.activity.Conversation = append(source.activity.Conversation, github.Comment{ID: id, Body: body, Author: github.Author{Login: strings.TrimSuffix(source.activity.Viewer, "[bot]"), Bot: true}, CreatedAt: source.now()})
	return id, nil
}

type reviewRecordTransport struct {
	handlerTransport
	fail bool
}

func (transport *reviewRecordTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if transport.fail && request.URL.Path == "/v1/github/review-replies" {
		transport.fail = false
		return nil, errors.New("record lost")
	}
	return transport.handlerTransport.RoundTrip(request)
}

func TestPollReviewReworkAndReplyRecovery(t *testing.T) {
	for _, test := range []struct {
		name             string
		command, newHead bool
		footer           string
		failComment      bool
	}{
		{"command and push", true, true, "", false},
		{"quiet and unchanged head", false, false, "Written by an agent.\nFor pat.", false},
		{"signed partial retry", true, true, "Written by an agent.\nFor pat.", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			clock := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
			now := func() time.Time { return clock }
			eng, err := flow.NewEngine(ctx, operatedConfig(), store.NewMemory(), now)
			if err != nil {
				t.Fatal(err)
			}
			submittedSlice(t, eng)
			result, err := eng.SetReviewSettings(ctx, "operator", "", "default", flow.PartialReviewSettings{ReplyFooter: (*flow.ReplyFooter)(&test.footer)})
			must(t, result, err)
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc1234", State: github.PROpen, HeadChecks: github.ChecksSuccess}
			source := fakeGitHub{"acme/app metronome/I1.1": snap}
			reviews := settledReviews(snap)
			reviews.now = now
			transport := &reviewRecordTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
			poller := github.Poller{Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: transport}}, Source: source, Reviews: reviews, Now: now}
			poll := func() github.PollResult {
				t.Helper()
				result, err := poller.Once(ctx)
				if err != nil || len(result.Errors) > 0 {
					t.Fatal(result, err)
				}
				return result
			}
			wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review")
			clock = clock.Add(time.Minute)
			author := github.Author{Login: "pat", Person: true}
			reviews.activity.Threads = []github.Thread{{ID: "T1", Path: "app.go", Line: 7, Comments: []github.Comment{{ID: "C1", URL: "https://example.com/1", Body: "Add tests", Author: author, CreatedAt: clock}}}, {ID: "T2", Path: "app.go", Line: 8, Comments: []github.Comment{{ID: "C2", Body: "Check limits", Author: author, CreatedAt: clock}}}}
			body := "Check edge cases"
			if test.command {
				body = "/metronome fix\n" + body
			}
			reviews.activity.Conversation = []github.Comment{{ID: "C3", URL: "https://example.com/3", Body: body, Author: author, CreatedAt: clock}, {ID: "C4", URL: "https://example.com/4", Body: "Check documentation", Author: author, CreatedAt: clock}}
			if !test.command {
				wantRecorded(t, poll())
				clock = clock.Add(10 * time.Minute)
				wantRecorded(t, poll(), "review-rework")
			} else {
				wantRecorded(t, poll(), "review-command", "review-rework")
			}
			queued := slice(t, eng)
			var ids []string
			for _, comment := range queued.ReviewComments {
				ids = append(ids, comment.ID)
			}
			if queued.Status != flow.SliceQueued || !slices.Equal(ids, []string{"C3", "C4", "T1", "T2"}) {
				t.Fatal(queued)
			}
			thread := queued.ReviewComments[2]
			if thread.Path != "app.go" || thread.Line != 7 || thread.Author != "pat" || thread.URL != "https://example.com/1" || !strings.Contains(thread.Text, "Add tests") {
				t.Fatal(thread)
			}
			result, err = eng.Claim(ctx, "runner", "", "runner", "", queued.ID)
			must(t, result, err)
			claim, ok := flow.ClaimFrom(result)
			if !ok {
				t.Fatal(result)
			}
			var history flow.SliceHistory
			eng.View(func(state *flow.State) { history = state.Runs[claim.RunID].History })
			if len(history.ReviewComments) != 4 {
				t.Fatal(history)
			}
			result, err = eng.Submit(ctx, "runner", "", claim.RunID, queued.Branch, []flow.ReviewReply{{Comment: "T1", Addressed: true, Note: "Added tests"}, {Comment: "T2", Reason: "Needs a decision"}, {Comment: "C3", Addressed: true, Note: "Checked edge cases"}, {Comment: "C4", Reason: "Needs documentation"}})
			must(t, result, err)
			clock = clock.Add(time.Minute)
			if test.newHead {
				snap.HeadSHA = "def5678"
			}
			reviews.activity.Threads[0].Comments = append(reviews.activity.Threads[0].Comments, github.Comment{ID: "spoof", Author: github.Author{Login: "example", Person: true}, Body: "<!-- metronome:reply " + claim.RunID + " T1 -->", CreatedAt: queued.ReworkAt})
			if test.failComment {
				reviews.commentErr = errors.New("comment failed")
				failed, err := poller.Once(ctx)
				if err != nil || len(failed.Errors) != 1 || reviews.threadPosts != 2 || reviews.conversationPosts != 0 {
					t.Fatal(failed, err, reviews)
				}
				changed := flow.ReplyFooter("New signature")
				result, err = eng.SetReviewSettings(ctx, "operator", "", "default", flow.PartialReviewSettings{ReplyFooter: &changed})
				must(t, result, err)
			}
			transport.fail = true
			failed, err := poller.Once(ctx)
			if err != nil || len(failed.Errors) != 1 {
				t.Fatal(failed, err)
			}
			if reviews.threadPosts != 2 || reviews.conversationPosts != 1 || len(slice(t, eng).PendingReplies) != 1 {
				t.Fatal(reviews, slice(t, eng))
			}
			if !reviews.activity.Threads[0].Resolved || reviews.activity.Threads[1].Resolved {
				t.Fatal(reviews.activity.Threads)
			}
			footer := ""
			if test.footer != "" {
				footer = "\n\n" + test.footer
			}
			marker := func(id string) string { return "\n\n<!-- metronome:reply " + claim.RunID + " " + id + " -->" }
			addressed := "Addressed in `def5678` by run " + claim.RunID + "."
			unaddressed := func(reason string) string {
				return "Not addressed by run " + claim.RunID + ": " + reason + ". Leaving this open for a person."
			}
			first, third := "Answered by run "+claim.RunID+" (no code change):\n\n> Added tests", "Answered by run "+claim.RunID+" (no code change):\n\n> Checked edge cases"
			if test.newHead {
				first = addressed + "\n\n> Added tests"
				third = addressed + "\n\n> Checked edge cases"
			}
			wantThreads := []string{first + footer + marker("T1"), unaddressed("Needs a decision") + footer + marker("T2")}
			wantConversation := "https://example.com/3\n\n" + third + marker("C3") + "\n\nhttps://example.com/4\n\n" + unaddressed("Needs documentation") + footer + marker("C4")
			if !slices.Equal(reviews.threadBodies, wantThreads) || !slices.Equal(reviews.conversationBodies, []string{wantConversation}) {
				t.Fatalf("threads = %q; conversation = %q; want %q and %q", reviews.threadBodies, reviews.conversationBodies, wantThreads, wantConversation)
			}
			settings := flow.DefaultReviewSettings()
			settings.TrustedBots = []string{"example"}
			counted, err := github.Counted(reviews.activity.Conversation[len(reviews.activity.Conversation)-1], settings, queued, &reviews.activity, nil)
			if err != nil || counted {
				t.Fatal("poller reply counted as new feedback", err)
			}
			wantRecorded(t, poll(), "review-replies", "ready-for-review")
			clock = clock.Add(time.Hour)
			wantRecorded(t, poll())
			after := slice(t, eng)
			if reviews.threadPosts != 2 || reviews.conversationPosts != 1 || len(after.PendingReplies) != 0 || !slices.Contains(after.ReviewHandled, "C3") || after.Status != flow.SliceInReview {
				t.Fatal(reviews, after)
			}
			reviews.activity.Threads[1].Comments = append(reviews.activity.Threads[1].Comments, github.Comment{ID: "C5", Body: "New feedback", Author: author, CreatedAt: clock})
			clock = clock.Add(10 * time.Minute)
			wantRecorded(t, poll(), "review-rework")
		})
	}
}

func TestPollAIReviewerTrustMatrix(t *testing.T) {
	for _, test := range []struct {
		name, authorJSON string
		verdict          github.ReviewState
		trusted          []string
		thread, recover  bool
		want             []string
		status           flow.SliceStatus
		note             string
	}{
		{name: "required AI change request without trust", authorJSON: `{"login":"acme-reviewer","__typename":"Bot"}`, verdict: github.ReviewChangesRequested, status: flow.SliceInReview, note: "change request from acme-reviewer did not pass review trust"},
		{name: "required AI thread without trust", authorJSON: `{"login":"acme-reviewer","__typename":"Bot"}`, thread: true, status: flow.SliceInReview},
		{name: "required AI change request with trust", authorJSON: `{"login":"acme-reviewer","__typename":"Bot"}`, verdict: github.ReviewChangesRequested, trusted: []string{"acme-reviewer"}, want: []string{"changes-requested"}, status: flow.SliceQueued},
		{name: "required AI approval", authorJSON: `{"login":"acme-reviewer","__typename":"Bot"}`, verdict: github.ReviewApproved, status: flow.SliceInReview},
		{name: "trusted bot approval", authorJSON: `{"login":"example[bot]","__typename":"Bot"}`, verdict: github.ReviewApproved, trusted: []string{"example"}, status: flow.SliceInReview},
		{name: "person approval", authorJSON: `{"login":"pat","__typename":"User"}`, verdict: github.ReviewApproved, want: []string{"approved"}, status: flow.SliceApproved},
		{name: "required AI approval on recovered head", authorJSON: `{"login":"acme-reviewer","__typename":"Bot"}`, verdict: github.ReviewApproved, recover: true, want: []string{"rework-fixed"}, status: flow.SliceInReview},
	} {
		t.Run(test.name, func(t *testing.T) {
			var author github.Author
			if err := json.Unmarshal([]byte(test.authorJSON), &author); err != nil {
				t.Fatal(err)
			}
			clock := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
			now := func() time.Time { return clock }
			reviews := &fakeReviews{activity: github.Activity{Visibility: "PRIVATE"}, now: now}
			eng, snap, poll := aiReviewPoller(t, now, reviews, test.trusted)
			if test.recover {
				queueReviewRework(t, eng, snap)
			}
			clock = clock.Add(time.Minute)
			comment := github.Comment{ID: "PRR_1", Author: author, CreatedAt: clock}
			if test.thread {
				comment.ID, comment.Body = "C1", "Add coverage"
				reviews.activity.Threads = []github.Thread{{ID: "T1", Path: "app.go", Line: 7, Comments: []github.Comment{comment}}}
				clock = clock.Add(11 * time.Minute)
			} else {
				if test.verdict == github.ReviewChangesRequested {
					comment.Body = "Add coverage"
				}
				snap.Reviews = []github.Review{{ID: comment.ID, Author: author.Login, State: test.verdict, CommitSHA: snap.HeadSHA, SubmittedAt: comment.CreatedAt}}
				reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: comment, State: test.verdict, CommitSHA: snap.HeadSHA}}
			}
			result := poll()
			wantRecorded(t, result, test.want...)
			if test.note != "" && !strings.Contains(strings.Join(result.Notes, "\n"), test.note) {
				t.Fatal(result.Notes)
			}
			sl := slice(t, eng)
			if sl.Status != test.status {
				t.Fatalf("status = %s, want %s", sl.Status, test.status)
			}
			if test.status == flow.SliceApproved {
				if result.Recorded[0].Request.By != "pat" || sl.PR.ApprovedSHA != snap.HeadSHA {
					t.Fatal(result.Recorded, sl.PR)
				}
			} else if sl.PR.ApprovedSHA != "" {
				t.Fatal(sl.PR)
			}
		})
	}
}

func TestPollSelectsPersonAfterAIApproval(t *testing.T) {
	for _, scenario := range []string{"normal", "recovered rework"} {
		t.Run(scenario, func(t *testing.T) {
			eng, snap, poll := aiReviewPoller(t, time.Now, nil, nil)
			var want []string
			if scenario == "recovered rework" {
				queueReviewRework(t, eng, snap)
				want = append(want, "rework-fixed")
			}
			now := time.Now()
			snap.Reviews = []github.Review{
				{ID: "PRR_1", Author: "acme-reviewer", State: github.ReviewApproved, CommitSHA: snap.HeadSHA, SubmittedAt: now},
				{ID: "PRR_2", Author: "pat", State: github.ReviewApproved, CommitSHA: snap.HeadSHA, SubmittedAt: now.Add(time.Second)},
			}
			result := poll()
			wantRecorded(t, result, append(want, "approved")...)
			if sl := slice(t, eng); result.Recorded[len(want)].Request.By != "pat" || sl.Status != flow.SliceApproved || sl.PR.ApprovedSHA != snap.HeadSHA {
				t.Fatal(result.Recorded, sl.Status, sl.PR)
			}
		})
	}
}

func aiReviewPoller(t *testing.T, now func() time.Time, reviews *fakeReviews, trusted []string) (*flow.Engine, *github.Snapshot, func() github.PollResult) {
	t.Helper()
	ctx := t.Context()
	eng, err := flow.NewEngine(ctx, operatedConfig(), store.NewMemory(), now)
	if err != nil {
		t.Fatal(err)
	}
	submittedSliceWithApprovers(t, eng)
	required := []string{"acme-reviewer"}
	result, err := eng.SetReviewSettings(ctx, "operator", "", "default", flow.PartialReviewSettings{RequiredAIReviewers: &required, TrustedBots: &trusted})
	must(t, result, err)
	snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess}
	if reviews == nil {
		reviews = settledReviews(snap)
	}
	reviews.activity.Viewer = "example[bot]"
	reviews.head = func() string { return snap.HeadSHA }
	poller := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}},
		Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews, Now: now,
	}
	poll := func() github.PollResult {
		t.Helper()
		result, err := poller.Once(ctx)
		if err != nil || len(result.Errors) != 0 {
			t.Fatal(result, err)
		}
		return result
	}
	wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review")
	return eng, snap, poll
}

func queueReviewRework(t *testing.T, eng *flow.Engine, snap *github.Snapshot) {
	t.Helper()
	result, err := eng.PRChangesRequested(t.Context(), "github", "", "I1.1", "pat")
	must(t, result, err)
	if sl := slice(t, eng); sl.Status != flow.SliceQueued || !sl.Rework {
		t.Fatal(sl)
	}
	snap.HeadSHA = "def"
}

func TestPollIncompleteActivityDefersVerdicts(t *testing.T) {
	for _, mode := range []string{"reviewThreads", "comments", "reviews", "graphql", "permission", "bot request"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			author, verdict := "rev", github.ReviewApproved
			if mode == "bot request" {
				author, verdict = "example[bot]", github.ReviewChangesRequested
			}
			submittedSliceWithApprovers(t, eng, author)
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess}
			reviews := settledReviews(snap)
			reviews.activity.Visibility = "PUBLIC"
			poller := github.Poller{Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews}
			res, err := poller.Once(ctx)
			if err != nil || len(res.Errors) != 0 {
				t.Fatal(res, err)
			}
			wantRecorded(t, res, "pr-opened", "checks", "ready-for-review")
			snap.Reviews = []github.Review{{ID: "R1", Author: author, State: verdict, CommitSHA: "abc", SubmittedAt: time.Now()}}
			switch mode {
			case "graphql", "bot request":
				_, reviews.activityErr = github.ParseActivity([]byte(`{"errors":[{"message":"activity unavailable"}]}`))
			case "permission":
				reviews.permissionErr = errors.New("permission unavailable")
			default:
				data := fmt.Sprintf(`{"data":{"repository":{"visibility":"PUBLIC","pullRequest":{%q:{"totalCount":1,"nodes":[]}}}}}`, mode)
				activity, err := github.ParseActivity([]byte(data))
				if err != nil {
					t.Fatal(err)
				}
				reviews.activity = *activity
			}
			if mode != "bot request" {
				reviews.activity.Conversation = []github.Comment{{ID: "C1", Author: github.Author{Login: "pat", Person: true}, Body: "/metronome fix", CreatedAt: time.Now()}}
			} else {
				reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "R1", Author: github.Author{Login: author, Bot: true}}, State: verdict, CommitSHA: "abc"}}
			}
			res, err = poller.Once(ctx)
			if err != nil {
				t.Fatal(err)
			}
			truncated := reviews.activity.Truncated
			if truncated {
				wantRecorded(t, res, "review-command")
			} else {
				wantRecorded(t, res)
			}
			wantError := "I1.1: acme/app#7: incomplete GitHub review data:"
			if mode == "permission" {
				wantError = "I1.1: permission unavailable"
			}
			if len(res.Errors) != 1 || !strings.HasPrefix(res.Errors[0], wantError) || slice(t, eng).Status != flow.SliceInReview {
				t.Fatal(res, slice(t, eng))
			}
			reviews.activity.Truncated, reviews.activityErr, reviews.permissionErr = false, nil, nil
			reviews.activity.Gaps = nil
			reviews.activity.Viewer = "example[bot]"
			res, err = poller.Once(ctx)
			if err != nil || len(res.Errors) != 0 {
				t.Fatal(res, err)
			}
			if mode == "bot request" {
				wantRecorded(t, res)
			} else if truncated {
				wantRecorded(t, res, "review-rework")
			} else {
				wantRecorded(t, res, "review-command", "review-rework")
			}
		})
	}
}

func TestPollMissingReviewThread(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprint(mixed), func(t *testing.T) {
			ctx := t.Context()
			eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			submittedSlice(t, eng)
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess}
			reviews := settledReviews(snap)
			poller := github.Poller{Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews}
			poll := func() github.PollResult {
				t.Helper()
				res, err := poller.Once(ctx)
				if err != nil || len(res.Errors) != 0 {
					t.Fatal(res, err)
				}
				return res
			}
			poll()
			comments := []flow.ReviewComment{{ID: "T1", Kind: "thread"}}
			if mixed {
				comments = append(comments, flow.ReviewComment{ID: "C1", Kind: "conversation"})
			}
			result, err := eng.ReviewRework(ctx, "github", "", "I1.1", "abc", "comments", "pat", comments)
			must(t, result, err)
			result, err = eng.Claim(ctx, "runner", "", "runner", "", "I1.1")
			must(t, result, err)
			claim, ok := flow.ClaimFrom(result)
			if !ok {
				t.Fatal(result)
			}
			result, err = eng.Submit(ctx, "runner", "", claim.RunID, "metronome/I1.1")
			must(t, result, err)
			snap.HeadSHA = "def"
			res := poll()
			if !strings.Contains(strings.Join(res.Notes, "\n"), "review thread no longer available") || len(slice(t, eng).PendingReplies) != 0 || (reviews.conversationPosts == 1) != mixed {
				t.Fatal(res, reviews, slice(t, eng))
			}
			wantRecorded(t, poll())
		})
	}
}

func (f fakeGitHub) PRForBranch(_ context.Context, repo, branch string) (*github.Snapshot, error) {
	if strings.EqualFold(repo, "nobody/app") {
		return nil, &githubapp.NotInstalledError{Owner: "nobody"}
	}
	if branch == "metronome/broken" {
		return nil, errors.New("gh is not signed in")
	}
	return f[repo+" "+branch], nil
}

type missingAdoption struct {
	reads []string
}

func (source *missingAdoption) PR(_ context.Context, repo string, number int) (*github.PullRequest, error) {
	source.reads = append(source.reads, fmt.Sprintf("%s#%d", repo, number))
	if repo == "nobody/app" {
		return nil, &githubapp.NotInstalledError{Owner: "nobody"}
	}
	return nil, fmt.Errorf("unexpected PR read: %s#%d", repo, number)
}

func (source *missingAdoption) LabelledPRs(_ context.Context, repo, label string) ([]github.LabelledPR, error) {
	source.reads = append(source.reads, "labelled "+repo+" "+label)
	if repo == "nobody/app" {
		switch label {
		case "adopt":
			return nil, &githubapp.NotInstalledError{Owner: "nobody"}
		case "example-adopt":
			return []github.LabelledPR{{Number: 8, Labels: []string{label}}}, nil
		}
	}
	return nil, nil
}

func TestPollReportsMissingInstallationOnce(t *testing.T) {
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	r, err := eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "A", Title: "example", Owner: "pat"}, {Ref: "B", Title: "example", Owner: "pat", PRs: []string{"nobody/app#7"}}})
	must(t, r, err)
	r, err = eng.CreateWorkstream(ctx, "pat", "", "example", flow.PartialLimits{})
	must(t, r, err)
	r, err = eng.SetAdoptLabel(ctx, "operator", "", "default", "adopt")
	must(t, r, err)
	r, err = eng.SetAdoptLabel(ctx, "operator", "", "example", "example-adopt")
	must(t, r, err)
	r, err = eng.StartPlan(ctx, "pat", "", "", "")
	must(t, r, err)
	r, err = eng.ProposePlan(ctx, "agent", "", "I1", []flow.SliceSpec{{Title: "a", Repo: "nobody/app"}, {Title: "b", Repo: "nobody/app"}, {Title: "c", Repo: "acme/app"}}, "")
	must(t, r, err)
	r, err = eng.ApprovePlan(ctx, "pat", "", "I1", nil)
	must(t, r, err)
	for index, branch := range []string{"one", "two", "three"} {
		r, err = eng.Claim(ctx, "pat", "", "example", "", "")
		must(t, r, err)
		r, err = eng.Submit(ctx, "pat", "", fmt.Sprintf("R%d", index+1), branch)
		must(t, r, err)
	}
	r, err = eng.AdoptPR(ctx, "pat", "", flow.Adoption{Repo: "nobody/app", Number: 9, HeadRepo: "nobody/app", Branch: "adopted", HeadSHA: "ccc", Author: "pat", Title: "example"})
	must(t, r, err)
	source := &missingAdoption{}
	poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: fakeGitHub{"acme/app three": {Repo: "acme/app", Number: 8, HeadSHA: "bbb", State: github.PROpen, HeadChecks: github.ChecksPending}}, Adopt: source, AdoptRepos: []string{"acme/app", "nobody/app"}}
	for round := 0; round < 2; round++ {
		source.reads = nil
		result, err := poller.Once(ctx)
		if err != nil || len(result.Errors) != 1 || strings.Count(strings.Join(result.Errors, "\n"), "nobody/app") != 1 {
			t.Fatal("wrong missing installation report", result, err)
		}
		if round == 0 && (len(result.Recorded) != 1 || result.Recorded[0].Request.SliceID != "I1.3") {
			t.Fatal("healthy repository did not reconcile", result)
		}
		for _, read := range []string{"nobody/app#7", "labelled nobody/app adopt", "labelled nobody/app example-adopt", "nobody/app#8", "nobody/app#9", "labelled acme/app adopt"} {
			if !slices.Contains(source.reads, read) {
				t.Fatalf("round %d missing read %q: %v", round, read, source.reads)
			}
		}
	}
	source.reads = nil
	result, err := poller.Follow(ctx, "I3.1")
	if err != nil || len(result.Errors) != 1 || !strings.Contains(result.Errors[0], "nobody/app") || strings.Contains(result.Errors[0], "I3.1") || !slices.Equal(source.reads, []string{"nobody/app#9"}) {
		t.Fatal("wrong adopted slice report", result, err, source.reads)
	}
}

type adoptionSource struct {
	prs   map[int]*github.PullRequest
	reads map[int]int
	errs  map[int]error
}

func (source *adoptionSource) PR(_ context.Context, repo string, number int) (*github.PullRequest, error) {
	source.reads[number]++
	return source.prs[number], source.errs[number]
}

func (source *adoptionSource) LabelledPRs(_ context.Context, repo, label string) ([]github.LabelledPR, error) {
	var out []github.LabelledPR
	for _, pr := range source.prs {
		if pr.Repo == repo && pr.State == github.PROpen && slices.Contains(pr.Labels, label) {
			out = append(out, github.LabelledPR{Number: pr.Number, CrossRepository: pr.CrossRepository, Labels: pr.Labels})
		}
	}
	return out, nil
}

func openAdoptionPR(number int, labels ...string) *github.PullRequest {
	return &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: number, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess}, Title: "Export", Author: "pat", HeadRepo: "acme/app", HeadRef: fmt.Sprintf("feature-%d", number), Labels: labels}
}

type adoptionReviews struct {
	fakeReviews
	source *adoptionSource
}

func (reviews *adoptionReviews) Activity(_ context.Context, _ string, number int) (*github.Activity, error) {
	return &github.Activity{Visibility: "PRIVATE", Viewer: "example[bot]", HeadSHA: reviews.source.prs[number].HeadSHA}, nil
}

func adoptionPoller(t *testing.T, source *adoptionSource) (*flow.Engine, *countingTransport, func() github.PollResult) {
	t.Helper()
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := &countingTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
	reviews := &adoptionReviews{source: source}
	poller := github.Poller{Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: transport}}, Source: fakeGitHub{}, Adopt: source, AdoptRepos: []string{"acme/app"}, Reviews: reviews}
	poll := func() github.PollResult {
		t.Helper()
		result, err := poller.Once(t.Context())
		if err != nil || len(result.Errors) > 0 {
			t.Fatal(result, err)
		}
		return result
	}
	return eng, transport, poll
}

func TestLabelAdoptionRefusesForkAndAmbiguity(t *testing.T) {
	fork := openAdoptionPR(12, "adopt")
	fork.CrossRepository = true
	fork.HeadRepo = "other/app"
	ambiguous := openAdoptionPR(13, "adopt", "example-adopt")
	source := &adoptionSource{prs: map[int]*github.PullRequest{12: fork, 13: ambiguous}, reads: map[int]int{}}
	eng, transport, poll := adoptionPoller(t, source)
	result, err := eng.CreateWorkstream(t.Context(), "pat", "", "example", flow.PartialLimits{})
	must(t, result, err)
	result, err = eng.SetAdoptLabel(t.Context(), "operator", "", "default", "adopt")
	must(t, result, err)
	result, err = eng.SetAdoptLabel(t.Context(), "operator", "", "example", "example-adopt")
	must(t, result, err)
	res := pollWithoutWrites(t, eng, transport, poll)
	notes := strings.Join(res.Notes, "\n")
	if !strings.Contains(notes, "acme/app#12 is labelled adopt but comes from a fork") || !strings.Contains(notes, "acme/app#13 has multiple workstream adoption labels") || len(source.reads) != 0 {
		t.Fatal(res, source.reads)
	}
}

func TestPollConfiguredForkAdoptionAndAmbiguity(t *testing.T) {
	cfg := operatedConfig()
	cfg.Forks = map[string]string{"acme/app": "example/app"}
	eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := eng.SetAdoptLabel(t.Context(), "operator", "", "default", "adopt")
	must(t, result, err)
	labelled, linked, wrong, missing, ambiguous, upstream := openAdoptionPR(12, "adopt"), openAdoptionPR(13), openAdoptionPR(14, "adopt"), openAdoptionPR(15, "adopt"), openAdoptionPR(16), openAdoptionPR(17)
	for _, pr := range []*github.PullRequest{labelled, linked, wrong, missing, ambiguous} {
		pr.CrossRepository = true
		pr.HeadRepo = "example/app"
	}
	wrong.HeadRepo, missing.HeadRepo, ambiguous.HeadRepo = "other/app", "", "other/app"
	source := &adoptionSource{prs: map[int]*github.PullRequest{12: labelled, 13: linked, 14: wrong, 15: missing, 16: ambiguous, 17: upstream}, reads: map[int]int{}}
	result, err = eng.IntakeBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Linked", Owner: "pat", PRs: []string{"acme/app#13"}}, {Ref: "ACME-2", Title: "Ambiguous", Owner: "pat", PRs: []string{"acme/app#16", "acme/app#17"}}})
	must(t, result, err)
	poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: fakeGitHub{}, Adopt: source, AdoptRepos: []string{"acme/app"}, Reviews: &adoptionReviews{source: source}}
	res, err := poller.Once(t.Context())
	if err != nil || len(res.Errors) != 0 || !strings.Contains(strings.Join(res.Notes, "\n"), "names 2 open PRs") {
		t.Fatal(res, err)
	}
	eng.View(func(s *flow.State) {
		if len(s.Slices) != 2 {
			t.Fatal(s.Slices)
		}
		for _, sl := range s.Slices {
			if sl.PushRepo != "example/app" || (sl.PR.Number != 12 && sl.PR.Number != 13) {
				t.Fatal(sl)
			}
		}
	})
	if source.reads[14] == 0 || source.reads[15] == 0 || source.reads[16] == 0 || source.reads[17] == 0 {
		t.Fatal(source.reads)
	}
}

func TestLabelAdoptionLifecycleAndCapacity(t *testing.T) {
	pr := openAdoptionPR(12, "adopt")
	source := &adoptionSource{prs: map[int]*github.PullRequest{12: pr}, reads: map[int]int{}}
	eng, transport, poll := adoptionPoller(t, source)
	ctx := t.Context()
	result, err := eng.SetWorkstreamLimits(ctx, "operator", "", "default", flow.PartialLimits{Review: intp(1)})
	must(t, result, err)
	result, err = eng.SetAdoptLabel(ctx, "operator", "", "default", "adopt")
	must(t, result, err)
	wantRecorded(t, poll(), "adopted", "checks", "ready-for-review")
	pollWithoutWrites(t, eng, transport, poll)
	pr.HeadChecks = github.ChecksFailure
	wantRecorded(t, poll(), "checks")
	if sl := slice(t, eng); sl.Status != flow.SliceStalled || !sl.Rework || sl.HoldsExecute || !sl.HoldsReview {
		t.Fatal(sl)
	}
	result, err = eng.Claim(ctx, "agent", "", "example", "default", "I1.1")
	must(t, result, err)
	claim, ok := flow.ClaimFrom(result)
	if !ok {
		t.Fatal(result)
	}
	result, err = eng.Submit(ctx, "agent", "", claim.RunID, pr.HeadRef)
	must(t, result, err)
	pr.HeadSHA = "def"
	pr.HeadChecks = github.ChecksSuccess
	wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review")
	if sl := slice(t, eng); sl.Status != flow.SliceInReview || sl.PR.HeadSHA != "def" || sl.HoldsExecute || sl.Rework {
		t.Fatal(sl)
	}
	pr.Reviews = []github.Review{{ID: "review-1", Author: "sam", State: github.ReviewApproved, CommitSHA: "def", SubmittedAt: time.Now()}}
	wantRecorded(t, poll(), "approved")
	if sl := slice(t, eng); sl.Status != flow.SliceApproved || sl.PR.ApprovedSHA != "def" {
		t.Fatal(sl)
	}
	pr.HeadSHA = "ghi"
	wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review")
	if sl := slice(t, eng); sl.Status != flow.SliceInReview || sl.PR.ApprovedSHA != "" {
		t.Fatal(sl)
	}
	pr.Reviews = append(pr.Reviews, github.Review{ID: "review-2", Author: "sam", State: github.ReviewApproved, CommitSHA: "ghi", SubmittedAt: time.Now().Add(time.Second)})
	wantRecorded(t, poll(), "approved")
	pr.State = github.PRMerged
	pr.MergedBy = "pat"
	wantRecorded(t, poll(), "merged")
	eng.View(func(s *flow.State) {
		if it := s.Items["I1"]; it.Status != flow.ItemDone || s.StageUsage("default") != (flow.StageUsage{}) {
			t.Fatal(it, s.Usage())
		}
	})
	pollWithoutWrites(t, eng, transport, poll)
}

func TestLabelAdoptionWaitsForReviewCapacity(t *testing.T) {
	first := openAdoptionPR(12, "adopt")
	source := &adoptionSource{prs: map[int]*github.PullRequest{12: first}, reads: map[int]int{}}
	eng, _, poll := adoptionPoller(t, source)
	result, err := eng.SetWorkstreamLimits(t.Context(), "operator", "", "default", flow.PartialLimits{Review: intp(1)})
	must(t, result, err)
	result, err = eng.SetAdoptLabel(t.Context(), "operator", "", "default", "adopt")
	must(t, result, err)
	wantRecorded(t, poll(), "adopted", "checks", "ready-for-review")
	second := openAdoptionPR(13, "adopt")
	source.prs[13] = second
	res := poll()
	wantRecorded(t, res)
	if !strings.Contains(strings.Join(res.Notes, "\n"), "Review in workstream default is at its limit of 1; acme/app#13 waits to be adopted") {
		t.Fatal(res)
	}
	first.State = github.PRMerged
	first.MergedBy = "pat"
	wantRecorded(t, poll(), "merged")
	wantRecorded(t, poll(), "adopted", "checks", "ready-for-review")
	eng.View(func(s *flow.State) {
		if s.Items["I1"].Status != flow.ItemDone || s.Slices["I2.1"].PR.Number != 13 || s.StageUsage("default").Review != 1 {
			t.Fatal(s.Usage())
		}
	})
}

func TestSourceAdoptionRefusesFollowedForkAndAmbiguity(t *testing.T) {
	known := openAdoptionPR(12, "adopt")
	fork := openAdoptionPR(13)
	fork.HeadRepo = "other/app"
	source := &adoptionSource{prs: map[int]*github.PullRequest{12: known, 13: fork, 14: openAdoptionPR(14), 15: openAdoptionPR(15)}, reads: map[int]int{}}
	eng, transport, poll := adoptionPoller(t, source)
	result, err := eng.SetAdoptLabel(t.Context(), "operator", "", "default", "adopt")
	must(t, result, err)
	wantRecorded(t, poll(), "adopted", "checks", "ready-for-review")
	items := []flow.BacklogItem{{Ref: "ACME-1", Title: "Known", Owner: "sam", PRs: []string{"acme/app#12"}}, {Ref: "ACME-2", Title: "Fork", Owner: "sam", PRs: []string{"acme/app#13"}}, {Ref: "ACME-3", Title: "Ambiguous", Owner: "sam", PRs: []string{"acme/app#14", "acme/app#15"}}}
	result, err = eng.IntakeBacklog(t.Context(), "sam", "", "default", items)
	must(t, result, err)
	clear(source.reads)
	res := pollWithoutWrites(t, eng, transport, poll)
	if !reflect.DeepEqual(source.reads, map[int]int{12: 1, 13: 1, 14: 1, 15: 1}) {
		t.Fatal(source.reads)
	}
	notes := strings.Join(res.Notes, "\n")
	for _, want := range []string{"acme/app#12, which slice I1.1 already follows", "acme/app#13 comes from a fork", "names 2 open PRs"} {
		if !strings.Contains(notes, want) {
			t.Fatal(res)
		}
	}
	eng.View(func(s *flow.State) {
		if len(s.Items) != 4 || s.StageUsage("default").Ready != 3 || len(s.Slices) != 1 {
			t.Fatal(s.Usage())
		}
	})
}

func TestPollObservesCompleteTakenItems(t *testing.T) {
	for _, state := range []github.PRState{github.PRClosed, github.PROpen} {
		t.Run(string(state), func(t *testing.T) {
			known, other := openAdoptionPR(12, "adopt"), openAdoptionPR(13)
			source := &adoptionSource{prs: map[int]*github.PullRequest{12: known, 13: other}, reads: map[int]int{}}
			eng, transport, poll := adoptionPoller(t, source)
			result, err := eng.SetAdoptLabel(t.Context(), "operator", "", "default", "adopt")
			must(t, result, err)
			wantRecorded(t, poll(), "adopted", "checks", "ready-for-review")
			known.State, known.MergedBy, known.UpdatedAt = github.PRMerged, "pat", time.Now()
			wantRecorded(t, poll(), "merged")
			other.State, other.UpdatedAt = state, known.UpdatedAt
			item := flow.BacklogItem{Ref: "AB#12", Title: "Export", Owner: "pat", PRs: []string{"acme/app#12", "acme/app#13"}, PRsComplete: true, Takeover: &flow.Takeover{Assignee: "pat", State: "Active"}}
			result, err = eng.IntakeBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{item})
			must(t, result, err)
			clear(source.reads)
			transport.posts = 0
			res := poll()
			wantRecorded(t, res)
			if transport.posts != 1 || !reflect.DeepEqual(source.reads, map[int]int{12: 1, 13: 1}) ||
				strings.Contains(strings.Join(res.Notes, "\n"), "already follows; a person must decide") != (state == github.PROpen) {
				t.Fatal(res, source.reads, transport.posts)
			}
			eng.View(func(s *flow.State) {
				got := s.ItemView("I2")
				if got.Status != flow.ItemReady || len(got.PRObserved) != 2 || got.PRObserved[1].State != string(state) || got.EarlierWork != (state == github.PRClosed) {
					t.Fatal(got)
				}
			})
		})
	}
}

func TestPollObservationConflictAndMissing(t *testing.T) {
	for _, scenario := range []string{"retry", "twice", "shelved", "missing", "missing with open sibling", "missing with terminal sibling", "failed", "stale open", "concurrent close"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			eng, err := flow.NewEngine(ctx, operatedConfig(), store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			item := flow.BacklogItem{Ref: "AB#12", Title: "Export", Owner: "pat", PRs: []string{"acme/app#12"}, PRsComplete: true, Takeover: &flow.Takeover{Assignee: "pat", State: "Active"}}
			missing := strings.HasPrefix(scenario, "missing")
			openSibling := scenario == "missing with open sibling"
			terminalSibling := scenario == "missing with terminal sibling"
			if openSibling || terminalSibling {
				item.PRs = append(item.PRs, "acme/app#13")
			}
			result, err := eng.IntakeBacklog(ctx, "pat", "", "default", []flow.BacklogItem{item})
			must(t, result, err)
			pr := openAdoptionPR(12)
			pr.UpdatedAt = time.Now()
			source := &adoptionSource{prs: map[int]*github.PullRequest{12: pr}, reads: map[int]int{}}
			if scenario == "missing" || scenario == "failed" || scenario == "stale open" {
				result, err := eng.ObservePRs(ctx, "github", "", flow.PRObservationRequest{ItemID: "I1", Check: 1,
					Observations: []flow.PRObservation{{Ref: "acme/app#12", State: "MERGED", UpdatedAt: pr.UpdatedAt.Add(time.Minute)}}})
				must(t, result, err)
			}
			if missing {
				delete(source.prs, 12)
			}
			if openSibling || terminalSibling {
				sibling := openAdoptionPR(13)
				sibling.UpdatedAt = pr.UpdatedAt
				if terminalSibling {
					sibling.State = github.PRMerged
				}
				source.prs[13] = sibling
			}
			if scenario == "failed" {
				source.errs = map[int]error{12: errors.New("lookup failed")}
			}
			handler := api.Handler(eng)
			var checks, adoptChecks []int64
			var boards int
			transport := handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/board":
					boards++
				case "/v1/github/observe-prs":
					var req flow.PRObservationRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					checks = append(checks, req.Check)
					if missing && (!req.Unknown || len(req.Observations) != 0) {
						t.Error("expected an unknown marker without observations", req)
					}
					if scenario == "shelved" && len(checks) == 1 {
						result, err := eng.IntakeBacklog(r.Context(), "pat", "", "default", nil)
						must(t, result, err)
					}
					if len(checks) == 1 && (scenario == "retry" || scenario == "twice") {
						_, err := eng.ObservePRs(r.Context(), "other-poller", "", flow.PRObservationRequest{ItemID: "I1", Check: req.Check, Unknown: true})
						if err != nil {
							t.Error(err)
						}
					}
					if len(checks) == 2 && scenario == "twice" {
						w.WriteHeader(http.StatusConflict)
						fmt.Fprint(w, `{"code":"conflict","message":"raced again"}`)
						return
					}
					encoded, _ := json.Marshal(req)
					r.Body = io.NopCloser(bytes.NewReader(encoded))
				case "/v1/github/adopt":
					var req api.AdoptRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					adoptChecks = append(adoptChecks, req.PRCheck)
					encoded, _ := json.Marshal(req)
					r.Body = io.NopCloser(bytes.NewReader(encoded))
					if scenario == "concurrent close" {
						_, err := eng.ObservePRs(r.Context(), "other-poller", "", flow.PRObservationRequest{ItemID: "I1", Check: 1,
							Observations: []flow.PRObservation{{Ref: "acme/app#12", State: "CLOSED", UpdatedAt: pr.UpdatedAt.Add(time.Minute)}}})
						if err != nil {
							t.Error(err)
						}
					}
				}
				handler.ServeHTTP(w, r)
			})}
			poller := github.Poller{Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: transport}}, Adopt: source, Reviews: settledReviews(&pr.Snapshot)}
			res, err := poller.Once(ctx)
			if err != nil || (len(res.Errors) > 0) != (scenario == "failed") {
				t.Fatal(res, err)
			}
			wantChecks := []int64{1}
			var wantAdoptChecks []int64
			wantBoards := 1
			wantStatus := flow.ItemReady
			if scenario == "retry" || scenario == "twice" {
				wantChecks, wantBoards = []int64{1, 2}, 2
			}
			switch scenario {
			case "retry":
				wantAdoptChecks, wantBoards, wantStatus = []int64{2}, 7, flow.ItemExecuting
			case "missing with open sibling":
				wantAdoptChecks, wantBoards, wantStatus = []int64{0}, 6, flow.ItemExecuting
			case "stale open", "concurrent close":
				wantAdoptChecks = []int64{1}
			case "shelved":
				wantBoards, wantStatus = 2, flow.ItemShelved
			}
			notes := strings.Join(res.Notes, "\n")
			if !slices.Equal(checks, wantChecks) || boards != wantBoards || !slices.Equal(adoptChecks, wantAdoptChecks) ||
				strings.Contains(notes, "conflicted twice; adoption skipped this round") != (scenario == "twice") ||
				strings.Contains(notes, "conflicted and the item is no longer Ready") != (scenario == "shelved") ||
				strings.Contains(notes, "could not resolve acme/app#12") != missing ||
				(missing && (strings.Contains(notes, "none of its PRs is open") || strings.Contains(notes, "conflicted"))) {
				t.Fatal(res, checks, boards, adoptChecks)
			}
			eng.View(func(s *flow.State) {
				got := s.ItemView("I1")
				if got.Status != wantStatus || got.EarlierWork != (scenario == "stale open" || scenario == "concurrent close") ||
					got.PRUnknown != (missing || scenario == "failed" || scenario == "twice") {
					t.Fatal(got)
				}
				if openSibling {
					slice := s.Slices["I1.1"]
					if slice == nil || slice.PR == nil || slice.PR.Number != 13 {
						t.Fatal(slice)
					}
				}
			})
		})
	}
}

func must(t *testing.T, _ flow.Result, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func intp(tier int) *int { return &tier }

func submittedSlice(t *testing.T, eng *flow.Engine) {
	t.Helper()
	submittedSliceWithApprovers(t, eng, "rev")
}

func submittedSliceWithApprovers(t *testing.T, eng *flow.Engine, approvers ...string) {
	t.Helper()
	ctx := context.Background()
	r, err := eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Add export", Owner: "pat", PredictedTier: intp(2)}})
	must(t, r, err)
	r, err = eng.StartPlan(ctx, "agent", "", "", "")
	must(t, r, err)
	r, err = eng.ProposePlan(ctx, "agent", "", "I1", []flow.SliceSpec{{Title: "API endpoint", Repo: "acme/app", Approvers: approvers}}, "")
	must(t, r, err)
	r, err = eng.ApprovePlan(ctx, "pat", "", "I1", nil)
	must(t, r, err)
	r, err = eng.Claim(ctx, "laptop", "", "laptop", "", "")
	must(t, r, err)
	r, err = eng.Submit(ctx, "laptop", "", "R1", "metronome/I1.1")
	must(t, r, err)
}

func slice(t *testing.T, eng *flow.Engine) flow.Slice {
	var sl flow.Slice
	eng.View(func(s *flow.State) { sl = *s.Slices["I1.1"] })
	return sl
}

func TestAClosedDependencyPRIsReportedForTheSlicesThatWait(t *testing.T) {
	ctx := context.Background()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Migration", Owner: "pat"}, {Ref: "ACME-2", Title: "Adopt migration", Owner: "pat", After: []string{"ACME-1"}, Slices: []flow.SliceSpec{{Title: "Adopt", Repo: "acme/app"}}}})
	must(t, result, err)
	result, err = eng.StartPlan(ctx, "agent", "", "", "I1")
	must(t, result, err)
	result, err = eng.ProposePlan(ctx, "agent", "", "I1", []flow.SliceSpec{{Title: "Schema", Repo: "acme/app"}, {Title: "Backfill", Repo: "acme/app", After: []int{1}}}, "")
	must(t, result, err)
	result, err = eng.ApprovePlan(ctx, "pat", "", "I1", nil)
	must(t, result, err)
	result, err = eng.StartPlan(ctx, "agent", "", "", "I2")
	must(t, result, err)
	result, err = eng.ApprovePlan(ctx, "pat", "", "I2", nil)
	must(t, result, err)
	result, err = eng.Claim(ctx, "laptop", "", "laptop", "", "")
	must(t, result, err)
	result, err = eng.Submit(ctx, "laptop", "", "R1", "metronome/I1.1")
	must(t, result, err)
	result, err = eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 7, "aaa")
	must(t, result, err)
	snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PRClosed}
	p := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}},
		Source: fakeGitHub{"acme/app metronome/I1.1": snap},
	}
	checkWaiting := func(want []string) {
		t.Helper()
		eng.View(func(s *flow.State) {
			if got := s.Slices["I1.2"].WaitsOn; !slices.Equal(got, want) {
				t.Fatalf("waits_on = %v, want %v", got, want)
			}
		})
	}
	before := len(eng.EventsAfter(0, 0))
	poll, err := p.Once(ctx)
	if err != nil || len(poll.Errors) != 0 || len(poll.Recorded) != 0 || len(eng.EventsAfter(0, 0)) != before || !strings.Contains(strings.Join(poll.Notes, "\n"), "I1.2 cannot be claimed: it waits on I1.1, whose PR acme/app#7 is closed on GitHub but not merged in Metronome; a person must decide") {
		t.Fatalf("closed poll = %+v, err = %v", poll, err)
	}
	if !strings.Contains(strings.Join(poll.Notes, "\n"), "I2.1 cannot be claimed: it waits on item ACME-1, whose slice I1.1 PR acme/app#7 is closed on GitHub but not merged in Metronome; a person must decide") {
		t.Fatal(poll.Notes)
	}
	checkWaiting([]string{"I1.1"})
	snap.State = github.PRMerged
	poll, err = p.Once(ctx)
	if err != nil || len(poll.Errors) != 0 || len(poll.Recorded) != 0 || len(eng.EventsAfter(0, 0)) != before || !strings.Contains(strings.Join(poll.Notes, "\n"), "I1.2 cannot be claimed: it waits on I1.1, whose PR acme/app#7 is merged on GitHub but not merged in Metronome; a person must decide") {
		t.Fatalf("merge without a merger poll = %+v, err = %v", poll, err)
	}
	if !strings.Contains(strings.Join(poll.Notes, "\n"), "I2.1 cannot be claimed: it waits on item ACME-1, whose slice I1.1 PR acme/app#7 is merged on GitHub but not merged in Metronome; a person must decide") {
		t.Fatal(poll.Notes)
	}
	checkWaiting([]string{"I1.1"})
	snap.State, snap.MergedBy = github.PRMerged, "pat"
	poll, err = p.Once(ctx)
	if err != nil || len(poll.Errors) != 0 || len(poll.Recorded) != 1 || poll.Recorded[0].Event != "merged" || strings.Contains(strings.Join(poll.Notes, "\n"), "cannot be claimed") {
		t.Fatalf("merged poll = %+v, err = %v", poll, err)
	}
	checkWaiting(nil)
}

func TestPollingCarriesASliceFromSubmitToMerge(t *testing.T) {
	eng, err := flow.NewEngine(context.Background(), flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, eng)
	gh := fakeGitHub{}
	key := "acme/app metronome/I1.1"
	reviews := settledReviews(&github.Snapshot{})
	reviews.head = func() string { return gh[key].HeadSHA }
	p := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}},
		Source: gh, Reviews: reviews,
	}
	poll := func() github.PollResult {
		t.Helper()
		res, err := p.Once(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Errors) > 0 {
			t.Fatalf("poll errors: %v", res.Errors)
		}
		return res
	}
	if res := poll(); len(res.Recorded) != 0 {
		t.Fatalf("recorded %v with no PR", res.Recorded)
	}

	gh[key] = &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "aaa", Draft: true, State: github.PROpen, HeadChecks: github.ChecksPending}
	poll()
	if sl := slice(t, eng); sl.Status != flow.SlicePROpen || sl.PR.Number != 7 {
		t.Fatalf("after the PR opened: %+v", sl)
	}

	gh[key].HeadChecks = github.ChecksSuccess
	poll()
	if sl := slice(t, eng); sl.Status != flow.SlicePROpen || !sl.PR.ChecksGreen {
		t.Fatalf("a green draft: %+v", sl)
	}

	gh[key].Draft = false
	poll()
	if sl := slice(t, eng); sl.Status != flow.SliceInReview || sl.HoldsExecute {
		t.Fatalf("ready for review: %+v", sl)
	}

	gh[key].Reviews = []github.Review{{ID: "PRR_1", Author: "rev", State: github.ReviewApproved, CommitSHA: "aaa", SubmittedAt: time.Now()}}
	poll()
	if sl := slice(t, eng); sl.Status != flow.SliceApproved {
		t.Fatalf("approved: %+v", sl)
	}

	gh[key].State = github.PRMerged
	res := poll()
	if sl := slice(t, eng); sl.Status != flow.SliceMerged {
		t.Fatalf("merged: %+v", sl)
	}
	if len(res.Recorded) != 1 || res.Recorded[0].Event != "merged" {
		t.Fatalf("last poll recorded %v", res.Recorded)
	}

	before := len(eng.EventsAfter(0, 0))
	if res := poll(); len(res.Recorded) != 0 {
		t.Fatalf("a repeat poll recorded %v", res.Recorded)
	}
	if after := len(eng.EventsAfter(0, 0)); after != before {
		t.Fatalf("a repeat poll added %d events", after-before)
	}
}

func pollingApprovedSlice(t *testing.T) (*flow.Engine, *api.Client, *github.Snapshot, func() github.PollResult) {
	t.Helper()
	return pollingApprovedSliceWithApprovers(t, "rev")
}

func pollingApprovedSliceWithApprovers(t *testing.T, approvers ...string) (*flow.Engine, *api.Client, *github.Snapshot, func() github.PollResult) {
	t.Helper()
	eng, err := flow.NewEngine(context.Background(), operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSliceWithApprovers(t, eng, approvers...)
	snap := &github.Snapshot{
		Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksSuccess,
		Reviews: []github.Review{{ID: "PRR_1", Author: "rev", State: github.ReviewApproved, CommitSHA: "aaa", SubmittedAt: time.Now()}},
	}
	client := &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}
	p := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: settledReviews(snap)}
	poll := func() github.PollResult {
		t.Helper()
		res, err := p.Once(context.Background())
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("poll error: %v, errors: %v", err, res.Errors)
		}
		return res
	}
	poll()
	if sl := slice(t, eng); sl.Status != flow.SliceApproved || sl.PR.ApprovedSHA != "aaa" {
		t.Fatalf("approved slice = %+v, PR = %+v", sl, sl.PR)
	}
	eng.View(func(s *flow.State) {
		if it := s.Items["I1"]; it.Status != flow.ItemReleasing || !it.HoldsRelease {
			t.Fatalf("item = %+v", it)
		}
	})
	return eng, client, snap, poll
}

func wantRecorded(t *testing.T, res github.PollResult, want ...string) {
	t.Helper()
	var got []string
	for _, action := range res.Recorded {
		got = append(got, action.Event)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("recorded = %v, want %v (notes %v)", got, want, res.Notes)
	}
}

func TestAHeadThatMovesAfterApprovalWithdrawsItAndNeedsAFreshApproval(t *testing.T) {
	eng, client, snap, poll := pollingApprovedSlice(t)
	snap.HeadSHA = "bbb"
	res := poll()
	wantRecorded(t, res, "pr-opened", "checks", "ready-for-review")
	if !strings.Contains(strings.Join(res.Notes, "\n"), "withdraws the approval") {
		t.Fatalf("notes = %v", res.Notes)
	}
	if sl := slice(t, eng); sl.Status != flow.SliceInReview || sl.PR.HeadSHA != "bbb" || sl.PR.ApprovedSHA != "" || !sl.HoldsReview || sl.HoldsExecute || !sl.PR.ChecksRecorded || !sl.PR.ChecksGreen {
		t.Fatalf("withdrawn slice = %+v, PR = %+v", sl, sl.PR)
	}
	var board api.Board
	if err := client.Get(context.Background(), "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	if board.Usage.Review != 1 || board.Usage.Release != 0 || board.Usage.PerApprover["rev"] != 1 || board.Items[0].Status != flow.ItemExecuting {
		t.Fatalf("board = %+v", board)
	}
	before := len(eng.EventsAfter(0, 0))
	wantRecorded(t, poll())
	if len(eng.EventsAfter(0, 0)) != before {
		t.Fatal("repeat poll added events")
	}
	snap.Reviews = append(snap.Reviews, github.Review{ID: "PRR_2", Author: "rev", State: github.ReviewApproved, CommitSHA: "bbb", SubmittedAt: snap.Reviews[0].SubmittedAt.Add(time.Minute)})
	wantRecorded(t, poll(), "approved")
	if sl := slice(t, eng); sl.Status != flow.SliceApproved || sl.PR.ApprovedSHA != "bbb" {
		t.Fatalf("fresh approval = %+v, PR = %+v", sl, sl.PR)
	}
	eng.View(func(s *flow.State) {
		if u := s.Usage(); u.Release != 1 || u.Review != 0 || u.PerApprover["rev"] != 0 {
			t.Fatalf("usage = %+v", u)
		}
	})
	snap.State = github.PRMerged
	wantRecorded(t, poll(), "merged")
	if sl := slice(t, eng); sl.Status != flow.SliceMerged {
		t.Fatalf("merged slice = %+v", sl)
	}
}

func TestAMergeAtAHeadOtherThanTheApprovedOneRecordsTheHeadThenTheMerge(t *testing.T) {
	eng, _, snap, poll := pollingApprovedSlice(t)
	snap.State, snap.HeadSHA, snap.MergedBy = github.PRMerged, "bbb", "pat"
	res := poll()
	wantRecorded(t, res, "pr-opened", "merged")
	if res.Recorded[1].Request.By != "pat" {
		t.Fatalf("merge = %+v", res.Recorded[1])
	}
	if sl := slice(t, eng); sl.Status != flow.SliceMerged || sl.PR.HeadSHA != "bbb" || sl.PR.ApprovedSHA != "bbb" || sl.HoldsReview || sl.HoldsExecute {
		t.Fatalf("merged slice = %+v, PR = %+v", sl, sl.PR)
	}
	eng.View(func(s *flow.State) {
		if u := s.Usage(); u.Release != 1 || u.Review != 0 || u.Execute != 0 {
			t.Fatalf("usage = %+v", u)
		}
	})
	before := len(eng.EventsAfter(0, 0))
	wantRecorded(t, poll())
	if len(eng.EventsAfter(0, 0)) != before {
		t.Fatal("repeat poll added events")
	}
}

func TestAFailingLookupIsReportedAndTheRestOfThePollGoesOn(t *testing.T) {
	eng, err := flow.NewEngine(context.Background(), flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r, err := eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "A", Title: "a", Owner: "pat"}})
	must(t, r, err)
	r, err = eng.StartPlan(ctx, "agent", "", "", "")
	must(t, r, err)
	r, err = eng.ProposePlan(ctx, "agent", "", "I1", []flow.SliceSpec{{Title: "a", Repo: "acme/app"}, {Title: "b", Repo: "acme/app"}}, "")
	must(t, r, err)
	r, err = eng.ApprovePlan(ctx, "pat", "", "I1", nil)
	must(t, r, err)
	for i, branch := range []string{"metronome/broken", "metronome/I1.2"} {
		r, err = eng.Claim(ctx, "laptop", "", "laptop", "", "")
		must(t, r, err)
		r, err = eng.Submit(ctx, "laptop", "", []string{"R1", "R2"}[i], branch)
		must(t, r, err)
	}
	gh := fakeGitHub{"acme/app metronome/I1.2": {Repo: "acme/app", Number: 8, HeadSHA: "bbb", State: github.PROpen, HeadChecks: github.ChecksPending}}
	p := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}},
		Source: gh,
	}
	res, err := p.Once(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "not signed in") {
		t.Fatalf("errors = %v", res.Errors)
	}
	if len(res.Recorded) != 1 || res.Recorded[0].Request.SliceID != "I1.2" {
		t.Fatalf("recorded = %v", res.Recorded)
	}
}

func TestAResubmitOnTheSameHeadAfterFailedChecksStillReachesReview(t *testing.T) {
	eng, err := flow.NewEngine(context.Background(), flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, eng)
	key := "acme/app metronome/I1.1"
	gh := fakeGitHub{key: {Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksFailure}}
	p := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}},
		Source: gh, Reviews: settledReviews(gh[key]),
	}
	if _, err := p.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sl := slice(t, eng); sl.Status != flow.SliceStalled || !sl.Rework {
		t.Fatalf("after failed checks: %+v", sl)
	}

	ctx := context.Background()
	r, err := eng.Claim(ctx, "laptop", "", "laptop", "", "")
	must(t, r, err)
	r, err = eng.Submit(ctx, "laptop", "", "R2", "metronome/I1.1")
	must(t, r, err)
	gh[key].HeadChecks = github.ChecksSuccess
	res, err := p.Once(ctx)
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("poll: %v %v", err, res.Errors)
	}
	if sl := slice(t, eng); sl.Status != flow.SliceInReview {
		t.Fatalf("after the resubmit and a green rerun: %+v (recorded %v, notes %v)", sl, res.Recorded, res.Notes)
	}
}

func TestAHeadPushedAwayAndBackInReviewCanStillBeApproved(t *testing.T) {
	eng, err := flow.NewEngine(context.Background(), flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, eng)
	key := "acme/app metronome/I1.1"
	gh := fakeGitHub{key: {Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksSuccess}}
	p := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}},
		Source: gh, Reviews: settledReviews(gh[key]),
	}
	poll := func() github.PollResult {
		t.Helper()
		res, err := p.Once(context.Background())
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("poll: %v %v", err, res.Errors)
		}
		return res
	}
	poll()
	gh[key].HeadSHA = "bbb"
	poll()
	gh[key].HeadSHA = "aaa"
	gh[key].Reviews = []github.Review{{ID: "PRR_1", Author: "rev", State: github.ReviewApproved, CommitSHA: "aaa", SubmittedAt: time.Now()}}
	res := poll()
	if sl := slice(t, eng); sl.Status != flow.SliceApproved || sl.PR.HeadSHA != "aaa" {
		t.Fatalf("after the head came back and was approved: %+v (recorded %v, notes %v)", sl, res.Recorded, res.Notes)
	}
}

func TestASliceInReviewWhoseHeadTurnsRedGoesBackForReworkAndReturnsWhenGreen(t *testing.T) {
	ctx := context.Background()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, eng)
	key := "acme/app metronome/I1.1"
	gh := fakeGitHub{key: {Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksSuccess}}
	p := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}},
		Source: gh, Reviews: settledReviews(gh[key]),
	}
	poll := func() github.PollResult {
		t.Helper()
		res, err := p.Once(ctx)
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("poll: %v %v", err, res.Errors)
		}
		return res
	}
	poll()
	if sl := slice(t, eng); sl.Status != flow.SliceInReview {
		t.Fatalf("slice before red checks = %+v", sl)
	}
	gh[key].HeadChecks = github.ChecksFailure
	wantRecorded(t, poll(), "checks")
	if sl := slice(t, eng); sl.Status != flow.SliceStalled || sl.ReworkReason != flow.ResumeChecksFailed || sl.FailedHead != "aaa" {
		t.Fatalf("slice before rerun = %+v", sl)
	}
	gh[key].HeadChecks, gh[key].HeadAuthor = github.ChecksSuccess, "sam"
	count := len(eng.EventsAfter(0, 0))
	res := poll()
	wantRecorded(t, res, "rework-fixed")
	if res.Recorded[0].Request.By != "" || strings.Contains(strings.Join(res.Notes, "\n"), "who pushed") {
		t.Fatalf("same-head rerun recorded a push: %+v", res)
	}
	if sl := slice(t, eng); sl.Status != flow.SliceInReview || sl.PR.HeadSHA != "aaa" || sl.ReworkBy != "" {
		t.Fatalf("slice after rerun = %+v", sl)
	}
	events := eng.EventsAfter(0, 0)[count:]
	if len(events) != 2 || events[0].Type != flow.EvChecksCompleted || events[1].Type != flow.EvReworkFixed || strings.Contains(string(events[1].Data), `"by"`) {
		t.Fatalf("rerun events = %+v", events)
	}
	wantRecorded(t, poll())
	if len(eng.EventsAfter(0, 0)) != count+2 {
		t.Fatal("repeated poll recorded events")
	}
	gh[key].HeadSHA, gh[key].HeadChecks = "bbb", github.ChecksFailure
	poll()
	if sl := slice(t, eng); sl.Status != flow.SliceStalled || !sl.Rework || !sl.HoldsReview || sl.HoldsExecute || sl.PR.HeadSHA != "bbb" {
		t.Fatalf("slice after red checks = %+v", sl)
	}
	var board api.Board
	if err := p.Client.Get(ctx, "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	if u := board.Usage; u.Execute != 0 || u.Review != 1 || u.PerApprover["rev"] != 0 {
		t.Fatalf("usage after red checks = %+v", u)
	}
	if res := poll(); len(res.Recorded) != 0 {
		t.Fatalf("poll recorded stalled slice: %v", res.Recorded)
	}
	r, err := eng.Claim(ctx, "laptop", "", "laptop", "", "")
	must(t, r, err)
	r, err = eng.Submit(ctx, "laptop", "", "R2", "metronome/I1.1")
	must(t, r, err)
	gh[key].HeadSHA, gh[key].HeadChecks = "ccc", github.ChecksSuccess
	poll()
	if sl := slice(t, eng); sl.Status != flow.SliceInReview || sl.PR.HeadSHA != "ccc" || sl.Rework || !sl.HoldsReview || sl.HoldsExecute {
		t.Fatalf("slice after green checks on fixed head = %+v", sl)
	}
	board = api.Board{}
	if err := p.Client.Get(ctx, "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	if u := board.Usage; u.Execute != 0 || u.Review != 1 || u.PerApprover["rev"] != 1 {
		t.Fatalf("usage back in review = %+v", u)
	}
}

func TestAMergeBeforeApprovalIsRecordedAsApprovedByTheMerger(t *testing.T) {
	eng, err := flow.NewEngine(context.Background(), flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, eng)
	key := "acme/app metronome/I1.1"
	gh := fakeGitHub{key: {Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksPending}}
	p := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}},
		Source: gh,
	}
	if _, err := p.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	gh[key].State, gh[key].MergedBy = github.PRMerged, "pat"
	res, err := p.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sl := slice(t, eng)
	if sl.Status != flow.SliceMerged || sl.PR.ApprovedSHA != "aaa" || sl.HoldsExecute || sl.HoldsReview {
		t.Fatalf("after a merge before approval: %+v (notes %v)", sl, res.Notes)
	}
	if len(res.Recorded) != 1 || res.Recorded[0].String() != "I1.1 merged by pat, who approves it" {
		t.Fatalf("recorded = %v", res.Recorded)
	}
}

func pollWithoutWrites(t *testing.T, eng *flow.Engine, transport *countingTransport, poll func() github.PollResult) github.PollResult {
	t.Helper()
	before := len(eng.EventsAfter(0, 0))
	posts := transport.posts
	res := poll()
	if len(res.Recorded) != 0 || transport.posts != posts || len(eng.EventsAfter(0, 0)) != before {
		t.Fatalf("poll recorded %v, made %d state-changing POSTs and added %d events", res.Recorded, transport.posts-posts, len(eng.EventsAfter(0, 0))-before)
	}
	return res
}

func assertReworkPRNote(t *testing.T, res github.PollResult, outcome string, status flow.SliceStatus) {
	t.Helper()
	if len(res.Notes) != 1 {
		t.Fatalf("notes = %v, want one note", res.Notes)
	}
	for _, want := range []string{"I1.1", "acme/app#7", outcome, string(status) + " for rework", "a person must decide"} {
		if !strings.Contains(res.Notes[0], want) {
			t.Errorf("note %q does not mention %q", res.Notes[0], want)
		}
	}
}

func TestAMergeOfAStalledSlicesPRIsRecorded(t *testing.T) {
	ctx := context.Background()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, eng)
	key := "acme/app metronome/I1.1"
	gh := fakeGitHub{key: {Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksFailure}}
	transport := &countingTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
	p := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: transport}},
		Source: gh,
	}
	poll := func() github.PollResult {
		t.Helper()
		res, err := p.Once(ctx)
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("poll: %v %v", err, res.Errors)
		}
		return res
	}
	poll()
	if sl := slice(t, eng); sl.Status != flow.SliceStalled || !sl.Rework || sl.PR == nil || sl.PR.HeadSHA != "aaa" {
		t.Fatalf("slice after red checks = %+v", sl)
	}
	gh[key].HeadSHA, gh[key].HeadChecks = "bbb", github.ChecksFailure
	gh[key].Reviews = []github.Review{{ID: "PRR_1", Author: "rev", State: github.ReviewApproved, CommitSHA: "bbb", SubmittedAt: time.Now()}}
	if res := pollWithoutWrites(t, eng, transport, poll); len(res.Notes) != 0 {
		t.Fatalf("notes for open stalled PR = %v", res.Notes)
	}
	if sl := slice(t, eng); sl.Status != flow.SliceStalled || sl.PR.HeadSHA != "aaa" || sl.PR.ChecksGreen {
		t.Fatalf("slice with a new red head = %+v", sl)
	}
	gh[key].State, gh[key].MergedBy, gh[key].HeadSHA = github.PRMerged, "pat", "aaa"
	wantRecorded(t, poll(), "merged")
	if sl := slice(t, eng); sl.Status != flow.SliceMerged || sl.PR.HeadSHA != "aaa" || sl.PR.ApprovedSHA != "aaa" || sl.Rework {
		t.Fatalf("slice after the merge = %+v", sl)
	}
	pollWithoutWrites(t, eng, transport, poll)
}

func TestACloseOfAStalledSlicesPRIsReported(t *testing.T) {
	ctx := context.Background()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, eng)
	key := "acme/app metronome/I1.1"
	gh := fakeGitHub{key: {Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksFailure}}
	transport := &countingTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
	p := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: transport}},
		Source: gh,
	}
	poll := func() github.PollResult {
		t.Helper()
		res, err := p.Once(ctx)
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("poll: %v %v", err, res.Errors)
		}
		return res
	}
	poll()
	if sl := slice(t, eng); sl.Status != flow.SliceStalled || !sl.Rework || sl.PR == nil {
		t.Fatalf("slice after red checks = %+v", sl)
	}
	r, err := eng.Claim(ctx, "laptop", "", "laptop", "", "")
	must(t, r, err)
	if sl := slice(t, eng); sl.Status != flow.SliceRunning {
		t.Fatalf("slice after claiming rework = %+v", sl)
	}
	if res := pollWithoutWrites(t, eng, transport, poll); len(res.Notes) != 0 {
		t.Fatalf("notes for running slice = %v", res.Notes)
	}
	r, err = eng.ReleaseRun(ctx, "laptop", "", "R2")
	must(t, r, err)
	if sl := slice(t, eng); sl.Status != flow.SliceStalled || sl.PR == nil || sl.PR.Number != 7 {
		t.Fatalf("slice after releasing rework = %+v", sl)
	}
	gh[key].State = github.PRClosed
	res := pollWithoutWrites(t, eng, transport, poll)
	assertReworkPRNote(t, res, "closed without merging", flow.SliceStalled)
	if sl := slice(t, eng); sl.Status != flow.SliceStalled || sl.PR.HeadSHA != "aaa" {
		t.Fatalf("slice after the close = %+v", sl)
	}
	res = pollWithoutWrites(t, eng, transport, poll)
	assertReworkPRNote(t, res, "closed without merging", flow.SliceStalled)
}

func TestUnrecordableMergesAndClosesDuringReworkAreReported(t *testing.T) {
	ctx := context.Background()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, eng)
	snap := &github.Snapshot{
		Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksSuccess,
		Reviews: []github.Review{{ID: "PRR_1", Author: "rev", State: github.ReviewChangesRequested, CommitSHA: "aaa", SubmittedAt: time.Now()}},
	}
	transport := &countingTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
	p := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: transport}},
		Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: snapshotVerdictReviews{settledReviews(snap), snap},
	}
	poll := func() github.PollResult {
		t.Helper()
		res, err := p.Once(ctx)
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("poll: %v %v", err, res.Errors)
		}
		return res
	}
	assertSlice := func(status flow.SliceStatus) {
		t.Helper()
		if sl := slice(t, eng); sl.Status != status || !sl.Rework || sl.PR == nil || sl.PR.Number != 7 || sl.PR.HeadSHA != "aaa" {
			t.Fatalf("slice = %+v, PR = %+v, want %s with the original PR", sl, sl.PR, status)
		}
	}
	assertQuietPoll := func(status flow.SliceStatus) {
		t.Helper()
		if res := pollWithoutWrites(t, eng, transport, poll); len(res.Notes) != 0 {
			t.Fatalf("notes for open %s PR = %v", status, res.Notes)
		}
		assertSlice(status)
	}

	poll()
	assertSlice(flow.SliceQueued)
	snap.HeadSHA, snap.HeadChecks = "bbb", github.ChecksPending
	snap.Reviews = append(snap.Reviews, github.Review{ID: "PRR_2", Author: "rev", State: github.ReviewApproved, CommitSHA: "bbb", SubmittedAt: snap.Reviews[0].SubmittedAt.Add(time.Minute)})
	assertQuietPoll(flow.SliceQueued)
	snap.State = github.PRMerged
	res := pollWithoutWrites(t, eng, transport, poll)
	assertReworkPRNote(t, res, "who merged", flow.SliceQueued)
	assertSlice(flow.SliceQueued)
	if repeat := pollWithoutWrites(t, eng, transport, poll); !slices.Equal(repeat.Notes, res.Notes) {
		t.Fatalf("repeat notes = %v, want %v", repeat.Notes, res.Notes)
	}

	snap.State, snap.MergedBy = github.PROpen, ""
	r, err := eng.Claim(ctx, "laptop", "", "laptop", "", "")
	must(t, r, err)
	snap.HeadChecks = github.ChecksSuccess
	assertQuietPoll(flow.SliceRunning)
	snap.State = github.PRClosed
	res = pollWithoutWrites(t, eng, transport, poll)
	assertReworkPRNote(t, res, "closed without merging", flow.SliceRunning)
	assertSlice(flow.SliceRunning)

	snap.State = github.PROpen
	r, err = eng.FlagRun(ctx, "laptop", "", "R2", flow.AskAnswer, "CSV or JSON?", "")
	must(t, r, err)
	assertQuietPoll(flow.SliceFlagged)
	snap.State, snap.MergedBy = github.PRMerged, "pat"
	res = pollWithoutWrites(t, eng, transport, poll)
	assertReworkPRNote(t, res, "merged by pat", flow.SliceFlagged)
	assertSlice(flow.SliceFlagged)
}

type recordedPRSource struct {
	*adoptionSource
	err error
}

func (source recordedPRSource) PR(ctx context.Context, repo string, number int) (*github.PullRequest, error) {
	if repo != "acme/app" || number != 7 {
		return nil, fmt.Errorf("unexpected PR lookup: %s#%d", repo, number)
	}
	if source.err != nil {
		return nil, source.err
	}
	return source.adoptionSource.PR(ctx, repo, number)
}

type mergeRetryTransport struct {
	handlerTransport
	posts     int
	failFirst bool
	requests  []string
}

func (transport *mergeRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		transport.posts++
		if req.URL.Path == "/v1/github/merged" {
			transport.requests = append(transport.requests, req.Header.Get(api.HeaderRequestID))
			if transport.failFirst && len(transport.requests) == 1 {
				return nil, errors.New("temporary POST failure")
			}
		}
	}
	return transport.handlerTransport.RoundTrip(req)
}

func TestPollRecordsQueuedAndRunningReworkMergesAndRecovers(t *testing.T) {
	for _, scenario := range []string{"queued unchanged", "running new green head", "missing branch PR", "number lookup error", "competing PR and POST retry"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			submittedSlice(t, eng)
			const key = "acme/app metronome/I1.1"
			snap := &github.Snapshot{
				Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksSuccess,
				Reviews: []github.Review{{ID: "r1", Author: "rev", State: github.ReviewChangesRequested, CommitSHA: "aaa"}},
			}
			branch := fakeGitHub{key: snap}
			transport := &mergeRetryTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
			p := github.Poller{
				Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: transport}},
				Source: branch, Reviews: snapshotVerdictReviews{settledReviews(snap), snap},
			}
			poll := func() github.PollResult {
				t.Helper()
				res, err := p.Once(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review", "changes-requested")
			if sl := slice(t, eng); sl.Status != flow.SliceQueued || !sl.Rework {
				t.Fatal(sl)
			}
			snap.State, snap.MergedBy, snap.HeadAuthor = github.PRMerged, "pat", "sam"
			snap.MergeCommit, snap.MergedAt = strings.Repeat("a", 40), time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
			var runID string
			if scenario == "running new green head" {
				result, err := eng.Claim(ctx, "laptop", "", "laptop", "", "")
				must(t, result, err)
				claim, ok := flow.ClaimFrom(result)
				if !ok {
					t.Fatal(result)
				}
				runID, snap.HeadSHA = claim.RunID, "bbb"
			}
			numberSource := &adoptionSource{prs: map[int]*github.PullRequest{7: {Snapshot: *snap}}, reads: map[int]int{}}
			switch scenario {
			case "missing branch PR", "running new green head":
				delete(branch, key)
				p.Adopt = recordedPRSource{adoptionSource: numberSource}
			case "number lookup error", "competing PR and POST retry":
				snap.HeadSHA = "bbb"
				numberSource.prs[7].Snapshot = *snap
				branch[key] = &github.Snapshot{Repo: "acme/app", Number: 8, HeadSHA: "ccc", State: github.PROpen, HeadChecks: github.ChecksSuccess}
				if scenario == "number lookup error" {
					p.Adopt = recordedPRSource{adoptionSource: numberSource, err: &githubapp.NotInstalledError{Owner: "acme"}}
					posts := transport.posts
					before := slice(t, eng)
					res := poll()
					if !slices.Equal(res.Errors, []string{"acme/app: GitHub App is not installed for acme; skipped this round"}) || len(res.Recorded) != 0 || transport.posts != posts || !reflect.DeepEqual(slice(t, eng), before) {
						t.Fatal(res, slice(t, eng))
					}
					return
				}
				p.Adopt = recordedPRSource{adoptionSource: numberSource, err: errors.New("gh pr view: exit status 1: injected recorded PR lookup failure")}
				posts := transport.posts
				before := slice(t, eng)
				eventsBefore := len(eng.EventsAfter(0, 0))
				res := poll()
				if !slices.Equal(res.Errors, []string{"I1.1 acme/app#7: gh pr view: exit status 1: injected recorded PR lookup failure"}) || len(res.Recorded) != 0 || transport.posts != posts || len(eng.EventsAfter(0, 0)) != eventsBefore || !reflect.DeepEqual(slice(t, eng), before) {
					t.Fatal(res, slice(t, eng))
				}
				p.Adopt = recordedPRSource{adoptionSource: numberSource}
				transport.failFirst = true
				res = poll()
				if len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "temporary POST failure") || len(res.Recorded) != 0 || !reflect.DeepEqual(slice(t, eng), before) {
					t.Fatal(res, slice(t, eng))
				}
			}
			res := poll()
			if len(res.Errors) != 0 {
				t.Fatal(res.Errors)
			}
			wantRecorded(t, res, "merged")
			if sl := slice(t, eng); sl.Status != flow.SliceMerged || sl.RunID != "" || sl.PR.Repo != "acme/app" || sl.PR.Number != 7 || sl.PR.HeadSHA != snap.HeadSHA || sl.PR.ApprovedSHA != snap.HeadSHA || sl.PR.MergeCommit != snap.MergeCommit || !sl.PR.MergedAt.Equal(snap.MergedAt) {
				t.Fatal(sl, sl.PR)
			}
			if runID != "" {
				eng.View(func(s *flow.State) {
					if run := s.Runs[runID]; !run.Closed || run.ClosedReason != flow.CloseSuperseded {
						t.Fatal(run)
					}
				})
				if _, err := eng.Submit(ctx, "laptop", "late-submit", runID, "example"); flow.CodeOf(err) != flow.CodeConflict || slice(t, eng).Status != flow.SliceMerged {
					t.Fatal(err, slice(t, eng))
				}
			}
			posts := transport.posts
			if res := poll(); len(res.Recorded) != 0 || len(res.Errors) != 0 || transport.posts != posts {
				t.Fatal(res)
			}
			if (scenario == "missing branch PR" || runID != "") && numberSource.reads[7] != 1 {
				t.Fatal(numberSource.reads)
			}
			if transport.failFirst && (numberSource.reads[7] != 2 || len(transport.requests) != 2 || transport.requests[0] == "" || transport.requests[0] != transport.requests[1]) {
				t.Fatal(numberSource.reads, transport.requests)
			}
		})
	}
}

func TestReworkFixedOutsideARun(t *testing.T) {
	for _, scenario := range []string{"stalled", "queued", "merged between polls", "running", "command"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			submittedSlice(t, eng)
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksSuccess}
			transport := &countingTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
			p := github.Poller{
				Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: transport}},
				Source: fakeGitHub{"acme/app metronome/I1.1": snap},
			}
			reviews := settledReviews(snap)
			p.Reviews = reviews
			poll := func() github.PollResult {
				t.Helper()
				res, err := p.Once(ctx)
				if err != nil || len(res.Errors) != 0 {
					t.Fatalf("poll: %v, errors %v", err, res.Errors)
				}
				return res
			}
			wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review")
			if scenario == "command" {
				reviews.activity.Conversation = []github.Comment{{ID: "A", Author: github.Author{Login: "rev", Person: true}, Body: "/metronome fix\nUpdate tests", CreatedAt: time.Now()}}
				wantRecorded(t, poll(), "review-command", "review-rework")
			} else if scenario == "queued" {
				snap.Reviews = []github.Review{{ID: "r1", Author: "rev", State: github.ReviewChangesRequested, CommitSHA: "aaa"}}
				p.Reviews = snapshotVerdictReviews{reviews, snap}
				wantRecorded(t, poll(), "changes-requested")
			} else {
				snap.HeadSHA, snap.HeadChecks = "bbb", github.ChecksFailure
				wantRecorded(t, poll(), "pr-opened", "checks")
			}
			waiting := slice(t, eng).Status
			if scenario == "stalled" {
				for _, checks := range []github.Checks{github.ChecksPending, github.ChecksFailure, github.ChecksNone} {
					snap.HeadSHA, snap.HeadChecks = "ccc", checks
					res := pollWithoutWrites(t, eng, transport, poll)
					if checks == github.ChecksNone && !strings.Contains(strings.Join(res.Notes, "\n"), "no checks reported") {
						t.Fatal(res.Notes)
					}
					if sl := slice(t, eng); sl.Status != waiting || sl.PR.HeadSHA != "bbb" || !sl.Rework {
						t.Fatalf("slice with %s checks = %+v", checks, sl)
					}
				}
			}
			if scenario == "running" {
				r, err := eng.Claim(ctx, "laptop", "", "laptop", "", "")
				must(t, r, err)
			}
			snap.HeadSHA, snap.HeadChecks, snap.HeadAuthor = "ccc", github.ChecksSuccess, "sam"
			switch scenario {
			case "running":
				pollWithoutWrites(t, eng, transport, poll)
				if sl := slice(t, eng); sl.Status != flow.SliceRunning || sl.PR.HeadSHA != "bbb" || !sl.Rework {
					t.Fatal(sl)
				}
				r, err := eng.Submit(ctx, "laptop", "", "R2", "metronome/I1.1")
				must(t, r, err)
				wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review")
			case "queued":
				snap.Reviews = append(snap.Reviews, github.Review{ID: "r2", Author: "rev", State: github.ReviewApproved, CommitSHA: "ccc", SubmittedAt: time.Now()})
				wantRecorded(t, poll(), "rework-fixed", "approved")
				if sl := slice(t, eng); sl.Status != flow.SliceApproved || sl.PR.ApprovedSHA != "ccc" || sl.Rework {
					t.Fatal(sl)
				}
				return
			case "merged between polls":
				snap.State, snap.MergedBy = github.PRMerged, "pat"
				wantRecorded(t, poll(), "merged")
				if sl := slice(t, eng); sl.Status != flow.SliceMerged || sl.PR.HeadSHA != "ccc" || sl.PR.ApprovedSHA != "ccc" {
					t.Fatal(sl)
				}
				if !slices.ContainsFunc(eng.EventsAfter(0, 0), func(event flow.Event) bool {
					return event.Type == flow.EvReworkFixed && strings.Contains(string(event.Data), `"by":"sam"`)
				}) {
					t.Fatal("missing rework_fixed by sam")
				}
				pollWithoutWrites(t, eng, transport, poll)
				return
			default:
				wantRecorded(t, poll(), "rework-fixed")
				events := eng.EventsAfter(0, 0)
				last := events[len(events)-1]
				if last.Type != flow.EvReworkFixed || !strings.Contains(string(last.Data), `"by":"sam"`) {
					t.Fatal(last)
				}
			}
			if sl := slice(t, eng); sl.Status != flow.SliceInReview || sl.PR.HeadSHA != "ccc" || sl.Rework || sl.FailedHead != "" {
				t.Fatal(sl)
			}
			eng.View(func(s *flow.State) {
				if u := s.Usage(); u.Execute != 0 || u.Review != 1 || u.PerApprover["rev"] != 1 {
					t.Fatal(u)
				}
			})
			pollWithoutWrites(t, eng, transport, poll)
			r, err := eng.Claim(ctx, "laptop", "", "laptop", "", "")
			if flow.CodeOf(err) != flow.CodeNoWork || len(r.Events) != 0 {
				t.Fatalf("claim: %+v, %v", r, err)
			}
			snap.State, snap.MergedBy = github.PRMerged, "pat"
			wantRecorded(t, poll(), "merged")
			if sl := slice(t, eng); sl.Status != flow.SliceMerged || sl.PR.ApprovedSHA != "ccc" {
				t.Fatal(sl)
			}
		})
	}
}

func TestPollAdoptedForkReworkMerge(t *testing.T) {
	for _, state := range []string{"queued", "stalled", "running"} {
		t.Run(state, func(t *testing.T) {
			cfg := flow.DefaultConfig()
			cfg.Forks = map[string]string{"acme/app": "example/app"}
			eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			result, err := eng.AdoptPR(t.Context(), "github", "", flow.Adoption{Repo: "acme/app", Number: 7, HeadRepo: "example/app", Branch: "topic", HeadSHA: "abc", Author: "pat", Title: "Example"})
			must(t, result, err)
			result, err = eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "abc", false)
			must(t, result, err)
			var run flow.Claim
			if state != "queued" {
				result, err = eng.Claim(t.Context(), "runner", "", "runner", "", "I1.1")
				must(t, result, err)
				var ok bool
				run, ok = flow.ClaimFrom(result)
				if !ok {
					t.Fatal(result)
				}
				if state == "stalled" {
					result, err = eng.ReleaseRun(t.Context(), "runner", "", run.RunID)
					must(t, result, err)
				}
			}
			pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "def", State: github.PRMerged, MergedBy: "pat", MergeCommit: strings.Repeat("a", 40), MergedAt: time.Now()}, HeadRepo: "example/app", HeadRef: "topic"}
			source := &forkDiscoverySource{adoptionSource: adoptionSource{prs: map[int]*github.PullRequest{7: pr}, reads: map[int]int{}}}
			poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: source, Adopt: source}
			res, err := poller.Once(t.Context())
			if err != nil || len(res.Errors) != 0 || slice(t, eng).Status != flow.SliceMerged || slice(t, eng).PR.Number != 7 || source.reads[7] != 1 || len(source.forkReads) != 0 || len(source.legacy) != 0 {
				t.Fatal(res, err, slice(t, eng), source)
			}
			if state == "running" {
				result, err = eng.Submit(t.Context(), "runner", "", run.RunID, "topic")
				if err == nil || len(result.Events) != 0 {
					t.Fatal("superseded runner could submit", result, err)
				}
			}
		})
	}
}

func TestPollForkRecordedMergeAfterBranchChange(t *testing.T) {
	for _, ordered := range []bool{false, true} {
		for _, method := range []string{"once", "follow"} {
			for _, headRepo := range []string{"example/app", "other/app", ""} {
				t.Run(fmt.Sprintf("ordered=%t/%s/head=%s", ordered, method, headRepo), func(t *testing.T) {
					cfg := flow.DefaultConfig()
					cfg.Forks = map[string]string{"acme/app": "example/app"}
					cfg.WorkstreamDefaults.Merge.LandOlderFirst = &ordered
					eng := discoveryEngineWithConfig(t, cfg, nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
					check := func(result flow.Result, err error) { t.Helper(); must(t, result, err) }
					check(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "abc"))
					oldBranch := slice(t, eng).Branch
					check(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "abc", false))
					check(eng.Claim(t.Context(), "laptop", "", "laptop", "", "I1.1"))
					check(eng.Submit(t.Context(), "laptop", "", "R2", "new-topic"))
					before := slice(t, eng)
					pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PRMerged, MergedBy: "pat", MergedAt: time.Now(), MergeCommit: strings.Repeat("a", 40)}, HeadRepo: headRepo, HeadRef: oldBranch}
					source := &forkDiscoverySource{pr: &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 8, State: github.PROpen}, HeadRepo: "example/app", HeadRef: "new-topic"}, adoptionSource: adoptionSource{prs: map[int]*github.PullRequest{7: pr}, reads: map[int]int{}}}
					poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: source, Adopt: source}
					var res github.PollResult
					var err error
					if method == "once" {
						res, err = poller.Once(t.Context())
					} else {
						res, err = poller.Follow(t.Context(), "I1.1")
					}
					if err != nil {
						t.Fatal(err)
					}
					if headRepo == "example/app" {
						if sl := slice(t, eng); len(res.Errors) != 0 || sl.Status != flow.SliceMerged || sl.PR.Number != 7 {
							t.Fatalf("recorded merge rejected after branch change: %+v; %+v", sl, res)
						}
					} else if len(res.Errors) != 1 || len(res.Recorded) != 0 || !reflect.DeepEqual(slice(t, eng), before) {
						t.Fatalf("invalid recorded head accepted: %+v; %+v", slice(t, eng), res)
					}
					if source.reads[7] != 1 || len(source.forkReads) != 0 || len(source.legacy) != 0 || len(source.discovered) != 0 {
						t.Fatalf("recorded merge used replacement lookup: %+v", source)
					}
				})
			}
		}
	}
}

func TestPollDroppedRetainedPRMerge(t *testing.T) {
	for _, parent := range []string{"executing", "dropped", "done"} {
		t.Run(parent, func(t *testing.T) {
			specs := []flow.SliceSpec{{Title: "Dropped", Repo: "acme/app"}}
			if parent != "dropped" {
				specs = append(specs, flow.SliceSpec{Title: "Survivor", Repo: "acme/app", Approvers: []string{"sam"}})
			}
			eng := discoveryEngine(t, specs...)
			r, err := eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 57, "abc")
			must(t, r, err)
			transport := &countingTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
			client := &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: &http.Client{Transport: transport}}
			var dropped flow.Result
			if err := client.Post(t.Context(), "/v1/slices/I1.1/drop", "drop", api.SliceDropRequest{Reason: "Refile"}, &dropped); err != nil {
				t.Fatal(err)
			}
			if len(dropped.Notes) != 1 || !strings.Contains(dropped.Notes[0], "acme/app#57") {
				t.Fatal(dropped)
			}
			if parent == "done" {
				r, err = eng.PROpened(t.Context(), "github", "", "I1.2", "acme/app", 58, "abc")
				must(t, r, err)
				r, err = eng.ChecksCompleted(t.Context(), "github", "", "I1.2", "abc", true)
				must(t, r, err)
				r, err = eng.ReadyForReview(t.Context(), "github", "", "I1.2")
				must(t, r, err)
				r, err = eng.PRApproved(t.Context(), "github", "", "I1.2", "abc", "sam")
				must(t, r, err)
				r, err = eng.PRMerged(t.Context(), "github", "", "I1.2", "sam")
				must(t, r, err)
			}
			var before flow.Item
			eng.View(func(s *flow.State) {
				before = *s.Items["I1"]
				before.DroppedSlices = slices.Clone(before.DroppedSlices)
				if string(before.Status) != parent {
					t.Fatal(before)
				}
			})
			source := &adoptionSource{prs: map[int]*github.PullRequest{57: {Snapshot: github.Snapshot{Repo: "acme/app", Number: 57, State: github.PROpen}}}, reads: map[int]int{}}
			client.Actor = "github"
			poller := github.Poller{Client: client, Adopt: source, Source: fakeGitHub{}}
			for index, state := range []github.PRState{github.PROpen, github.PRClosed, github.PRMerged, github.PRMerged} {
				source.prs[57].State = state
				seq := eng.LastSeq()
				reads, posts := source.reads[57], transport.posts
				res, err := poller.Follow(t.Context(), "I1.1")
				if err != nil || len(res.Errors) > 0 || len(res.Recorded) > 0 {
					t.Fatal(res, err)
				}
				if index == 2 && (len(res.Notes) != 1 || source.reads[57] != reads+1) {
					t.Fatal(res, source.reads)
				}
				if index == 3 && (len(res.Notes) != 0 || source.reads[57] != reads || transport.posts != posts || eng.LastSeq() != seq) {
					t.Fatal(res, source.reads)
				}
				if state != github.PRMerged && eng.LastSeq() != seq {
					t.Fatal("unmerged PR wrote events")
				}
			}
			var flag flow.Flag
			eng.View(func(s *flow.State) {
				for _, f := range s.Flags {
					if !f.Closed && f.Subject.Kind == flow.SubjectItem {
						flag = *f
					}
				}
				if s.Items["I1"].Status != before.Status || !reflect.DeepEqual(s.Items["I1"].DroppedSlices, before.DroppedSlices) {
					t.Fatal(s.Items["I1"])
				}
				if s.Slices["I1.1"].DroppedPRMerged == nil {
					t.Fatal("missing merge observation")
				}
				if s.Slices["I1.1"].Status != flow.SliceDropped || s.Slices["I1.1"].PR.Number != 57 {
					t.Fatal(s.Slices["I1.1"])
				}
			})
			if !strings.Contains(flag.Question, "I1.1") || !strings.Contains(flag.Question, "acme/app#57") {
				t.Fatal(flag)
			}
			r, err = eng.ResolveFlag(t.Context(), "pat", "", flag.ID, "Reconciled")
			must(t, r, err)
			seq := eng.LastSeq()
			reads, posts := source.reads[57], transport.posts
			res, err := poller.Once(t.Context())
			if err != nil || len(res.Errors) > 0 || eng.LastSeq() != seq || len(res.Notes) != 0 || source.reads[57] != reads || transport.posts != posts {
				t.Fatal(res, err)
			}
		})
	}
}

func TestPollReviewRequestAlreadyActedOnAfterRename(t *testing.T) {
	for _, test := range []struct{ fallback, renamed bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
		t.Run(fmt.Sprintf("fallback=%t/renamed=%t", test.fallback, test.renamed), func(t *testing.T) {
			ctx := t.Context()
			clock := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
			now := func() time.Time { return clock }
			eng := discoveryEngineWithConfig(t, operatedConfig(), now, flow.SliceSpec{Title: "Example", Repo: "acme/app", Approvers: []string{"pat", "sam"}})
			ok := func(result flow.Result, err error) { must(t, result, err) }
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess}
			source := fakeGitHub{"acme/app metronome/I1.1": snap}
			reviews := snapshotVerdictReviews{fakeReviews: settledReviews(snap), snap: snap}
			reviews.now = now
			poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: source, Reviews: reviews, Now: now}
			poll := func() github.PollResult {
				t.Helper()
				result, err := poller.Once(ctx)
				if err != nil || len(result.Errors) != 0 {
					t.Fatal(result, err)
				}
				return result
			}
			wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review")
			required := []string{"example-ai"}
			ok(eng.SetReviewSettings(ctx, "operator", "settings", "default", flow.PartialReviewSettings{RequiredAIReviewers: &required}))
			ok(eng.HumanReviewNeeded(ctx, "github", "review-ask", flow.HumanReviewRaise{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: "abc", Reviewers: required}))
			var askID string
			eng.View(func(s *flow.State) {
				for id, flag := range s.Flags {
					if !flag.Closed && flag.Ask == flow.AskReview {
						askID = id
					}
				}
			})
			if askID == "" {
				t.Fatal("review ask did not open")
			}
			clock = clock.Add(time.Minute)
			snap.Reviews = []github.Review{{ID: "R1", Author: "pat", State: github.ReviewChangesRequested, CommitSHA: "abc", SubmittedAt: clock}}
			wantRecorded(t, poll(), "changes-requested")
			eng.View(func(s *flow.State) {
				if !s.Flags[askID].Closed {
					t.Fatal("review ask remained open")
				}
			})
			ids := slices.Clone(slice(t, eng).ReviewRequestIDs)
			if len(ids) != 1 || ids[0] != "github:I1.1:acme/app#7:review:R1/1" {
				t.Fatal(ids)
			}
			ok(eng.Claim(ctx, "laptop", "", "laptop", "", "I1.1"))
			clock = clock.Add(time.Minute)
			ok(eng.Submit(ctx, "laptop", "", "R2", "metronome/I1.1"))
			poll()
			before := slice(t, eng)
			if before.Status != flow.SliceInReview {
				t.Fatal(before.Status)
			}
			if test.renamed {
				ok(eng.RenameRepo(ctx, "operator", "rename", "acme/app", "Acme/NewApp"))
				snap.Repo = "Acme/NewApp"
				delete(source, "acme/app metronome/I1.1")
				source["Acme/NewApp metronome/I1.1"] = snap
			}
			clock = clock.Add(time.Minute)
			snap.Reviews = append(snap.Reviews, github.Review{ID: "R2", Author: "sam", State: github.ReviewApproved, CommitSHA: "abc", SubmittedAt: clock})
			if test.fallback {
				poller.Reviews = nil
			}
			for range 2 {
				seq := eng.LastSeq()
				result := poll()
				for _, action := range result.Recorded {
					if action.Event == "changes-requested" || action.Event == "review-rework" || action.Event == "approved" {
						t.Fatal("outstanding change request did not hold review", action)
					}
				}
				for _, event := range eng.EventsAfter(seq, 0) {
					if event.Type == flow.EvPRChangesRequested || event.Type == flow.EvReviewReworkRequested || event.Type == flow.EvPRApproved {
						t.Fatal("unexpected review event", event)
					}
				}
				after := slice(t, eng)
				if after.Status != flow.SliceInReview || !after.ReworkAt.Equal(before.ReworkAt) || !slices.Equal(after.ReviewRequestIDs, ids) {
					t.Fatal(after.Status, after.ReworkAt, after.ReviewRequestIDs)
				}
			}
			clock = clock.Add(time.Minute)
			snap.Reviews = append(snap.Reviews, github.Review{ID: "R3", Author: "sam", State: github.ReviewChangesRequested, CommitSHA: "abc", SubmittedAt: clock})
			wantRecorded(t, poll(), "changes-requested")
			if slice(t, eng).Status != flow.SliceQueued {
				t.Fatal("fresh review did not queue rework")
			}
		})
	}
}

func TestPollLeavesASliceWithoutAPRWhenBranchDiscoveryFindsOnlyAStaleMerge(t *testing.T) {
	eng := discoveryEngine(t, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
	before := slice(t, eng)
	stale := &github.StaleBranchPRError{Repo: "acme/app", Branch: before.Branch, Stale: []github.StalePR{{Number: 7, Reason: "merged long ago"}}}
	source := &discoverySource{lookup: func(_, _ string) (*github.PullRequest, error) { return nil, stale }}
	transport, poll := discoveryPoll(t, eng, source)
	status, usage := discoveryItemState(eng)
	res := poll()
	if len(res.Recorded) != 0 || !reflect.DeepEqual(slice(t, eng), before) {
		t.Fatal("a stale merge changed the slice", res.Recorded, slice(t, eng))
	}
	if len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "I1.1: not adopting stale merged PR acme/app#7") {
		t.Fatal(res.Notes)
	}
	if afterStatus, afterUsage := discoveryItemState(eng); afterStatus != status || afterUsage != usage || before.PR != nil {
		t.Fatal(afterStatus, afterUsage)
	}
	_ = transport
	if len(source.scopes) != 1 || !source.scopes[0].Since.Equal(before.ClaimedAt()) || source.scopes[0].Since.IsZero() {
		t.Fatalf("discovery was not scoped to the claim time: %+v", source.scopes)
	}
}
