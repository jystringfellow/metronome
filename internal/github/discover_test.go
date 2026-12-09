package github

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestForkPRExactHeadAcrossPages(t *testing.T) {
	var entries []string
	for number := 1; number <= 100; number++ {
		entries = append(entries, fmt.Sprintf(`{"number":%d,"state":"open","head":{"ref":"topic/x","repo":{"full_name":"example/other"}}}`, number))
	}
	pages := "[" + strings.Join(entries, ",") + "]\n" + `[{"number":101,"state":"open","head":{"ref":"topic/x","repo":{"full_name":"example/app"}}}]`
	gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/pulls?head=example%3Atopic%2Fx&per_page=100&state=all"}) {
			return []byte(pages), nil
		}
		if len(args) == 7 && slices.Equal(args[:6], []string{"pr", "view", "101", "--repo", "acme/app", "--json"}) {
			return []byte(`{"number":101,"state":"OPEN","headRefName":"topic/x","headRepository":{"name":"app"},"headRepositoryOwner":{"login":"example"},"isCrossRepository":true}`), nil
		}
		t.Fatalf("unexpected lookup: %v", args)
		return nil, nil
	}}
	pr, err := gh.ForkPR(t.Context(), "acme/app", "example/app", "topic/x", false, BranchPRScope{})
	if err != nil || pr == nil || pr.Number != 101 {
		t.Fatal(pr, err)
	}
}

func TestForkPROpenerCandidatesAndDetail(t *testing.T) {
	for _, mode := range []string{"open", "closed", "merged", "missing repo", "wrong branch", "wrong number"} {
		t.Run(mode, func(t *testing.T) {
			state, detailState, ref, owner := "closed", "CLOSED", "topic", "example"
			number := 8
			if mode == "wrong number" {
				number = 9
			}
			if mode == "open" || mode == "missing repo" || mode == "wrong branch" {
				state, detailState = "open", "OPEN"
			}
			if mode == "merged" {
				detailState = "MERGED"
			}
			if mode == "missing repo" {
				owner = ""
			}
			if mode == "wrong branch" {
				ref = "Topic"
			}
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				if args[0] == "api" {
					return []byte(fmt.Sprintf(`[{"number":9,"state":"closed","head":{"ref":"topic","repo":{"full_name":"example/app"}}},{"number":8,"state":%q,"updated_at":"2026-12-05T00:00:00Z","head":{"ref":"topic","repo":{"full_name":"example/app"}}}]`, state)), nil
				}
				if args[2] != "8" {
					t.Fatal(args)
				}
				return []byte(fmt.Sprintf(`{"number":%d,"state":%q,"headRefName":%q,"headRepository":{"name":"app"},"headRepositoryOwner":{"login":%q}}`, number, detailState, ref, owner)), nil
			}}
			pr, err := gh.ForkPR(t.Context(), "acme/app", "example/app", "topic", true, BranchPRScope{})
			if mode == "missing repo" || mode == "wrong branch" || mode == "wrong number" {
				if err == nil || pr != nil {
					t.Fatal(pr, err)
				}
			} else if err != nil || pr == nil || string(pr.State) != detailState {
				t.Fatal(pr, err)
			}
		})
	}
}

func TestParseBranchPRCandidates(t *testing.T) {
	data := `[{"number":1,"state":"open","updated_at":"2026-11-26T12:00:00Z","merged_at":null,"head":{"ref":"topic","repo":null}}]
[{"number":2,"state":"closed","merged_at":"2026-11-26T12:00:00Z","head":{"ref":"topic","repo":{"full_name":"acme/app"}}}][]`
	got, err := ParseBranchPRCandidates([]byte(data))
	want := []BranchPRCandidate{
		{Number: 1, State: "open", UpdatedAt: t0, HeadRef: "topic"},
		{Number: 2, State: "closed", MergedAt: t0, HeadRef: "topic", HeadRepo: "acme/app"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal(got, err)
	}
	for _, data := range []string{"", "{}", "null", "[] garbage", `[{"number":0}]`} {
		if _, err := ParseBranchPRCandidates([]byte(data)); err == nil {
			t.Errorf("accepted %q", data)
		}
	}
}

func TestChooseBranchPR(t *testing.T) {
	open := BranchPRCandidate{Number: 1, State: "open", UpdatedAt: t0, HeadRef: "metronome/I1.1", HeadRepo: "ACME/App"}
	later := t0.Add(time.Hour)
	merged := BranchPRCandidate{Number: 2, State: "closed", UpdatedAt: later, MergedAt: later, HeadRef: open.HeadRef, HeadRepo: open.HeadRepo}
	closed := merged
	closed.MergedAt = time.Time{}
	for _, tt := range []struct {
		name       string
		candidates []BranchPRCandidate
		want       int
	}{
		{"exact head", []BranchPRCandidate{
			{Number: 3, State: "open", UpdatedAt: later, HeadRef: open.HeadRef + "0", HeadRepo: open.HeadRepo},
			{Number: 4, State: "open", UpdatedAt: later, HeadRef: "Metronome/I1.1", HeadRepo: open.HeadRepo},
			{Number: 5, State: "open", UpdatedAt: later, HeadRef: open.HeadRef, HeadRepo: "other/app"},
			{Number: 6, State: "open", UpdatedAt: later, HeadRef: open.HeadRef}, open,
		}, 1},
		{"closed only", []BranchPRCandidate{closed}, 0},
		{"open beats merged regardless of order", []BranchPRCandidate{merged, open, merged}, 1},
		{"open recency then number", []BranchPRCandidate{
			{Number: 9, State: "open", UpdatedAt: t0, HeadRef: open.HeadRef, HeadRepo: open.HeadRepo},
			{Number: 4, State: "open", UpdatedAt: later, HeadRef: open.HeadRef, HeadRepo: open.HeadRepo},
			{Number: 3, State: "open", UpdatedAt: later, HeadRef: open.HeadRef, HeadRepo: open.HeadRepo},
		}, 4},
		{"merged recency then number", []BranchPRCandidate{
			{Number: 9, State: "closed", UpdatedAt: later.Add(time.Hour), MergedAt: t0, HeadRef: open.HeadRef, HeadRepo: open.HeadRepo},
			{Number: 4, State: "closed", MergedAt: later, HeadRef: open.HeadRef, HeadRepo: open.HeadRepo}, merged,
		}, 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if number, ok := ChooseBranchPR("acme/app", open.HeadRef, tt.candidates); number != tt.want || ok != (tt.want != 0) {
				t.Fatalf("got %d, %t; want %d", number, ok, tt.want)
			}
		})
	}
}

func TestOtherHeadRepos(t *testing.T) {
	const branch = "topic"
	candidates := []BranchPRCandidate{
		{State: "open", HeadRef: branch, HeadRepo: "acme/renamed"},
		{State: "open", HeadRef: branch, HeadRepo: "acme/renamed"},
		{State: "closed", HeadRef: branch, HeadRepo: "acme/moved", MergedAt: t0},
		{State: "open", HeadRef: branch, HeadRepo: "ACME/App"},
		{State: "open", HeadRef: "Topic", HeadRepo: "acme/wrong-branch"},
		{State: "closed", HeadRef: branch, HeadRepo: "acme/unmerged"},
		{State: "open", HeadRef: branch},
	}
	if got := otherHeadRepos("acme/app", branch, candidates); !slices.Equal(got, []string{"acme/moved", "acme/renamed"}) {
		t.Fatal(got)
	}
}

func TestGHBranchPRRepoMismatch(t *testing.T) {
	gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] != "api" {
			t.Fatalf("unexpected GitHub command: %v", args)
		}
		return []byte(`[{"number":1,"state":"open","head":{"ref":"topic","repo":{"full_name":"acme/renamed"}}}]`), nil
	}}
	pr, err := gh.BranchPR(t.Context(), "acme/app", "topic", BranchPRScope{})
	var mismatch *BranchRepoMismatchError
	if pr != nil || !errors.As(err, &mismatch) || mismatch.Repo != "acme/app" || mismatch.Branch != "topic" || !slices.Equal(mismatch.Found, []string{"acme/renamed"}) {
		t.Fatal(pr, err)
	}
}

func TestGHBranchPR(t *testing.T) {
	const endpoint = "repos/acme/app/pulls?head=acme%3Ametronome%2FI1.1&per_page=100&state=all"
	const pages = `[{"number":1,"state":"closed","merged_at":"2026-11-25T12:00:00Z","head":{"ref":"metronome/I1.1","repo":{"full_name":"acme/app"}}}]
[{"number":2,"state":"closed","merged_at":"2026-11-26T12:00:00Z","head":{"ref":"metronome/I1.1","repo":{"full_name":"acme/app"}}}]`
	const view = `{"number":2,"state":"MERGED","headRefOid":"abc","headRefName":"metronome/I1.1","headRepository":{"name":"app"},"headRepositoryOwner":{"login":"acme"},"mergedBy":{"login":"pat"},"mergeCommit":{"oid":"def"},"mergedAt":"2026-11-26T12:00:00Z"}`
	lookupErr := errors.New("lookup failed")
	for _, tt := range []struct {
		name, list, view string
		listErr, viewErr error
		wantErr          string
		wantPR           bool
	}{
		{name: "second page winner", list: pages, view: view, wantPR: true},
		{name: "ref changed", list: pages, view: strings.Replace(view, "metronome/I1.1", "topic", 1), wantErr: "head changed"},
		{name: "fork", list: pages, view: strings.Replace(view, `"login":"acme"`, `"login":"other"`, 1), wantErr: "head changed"},
		{name: "cross repository", list: pages, view: `{"isCrossRepository":true,` + view[1:], wantErr: "head changed"},
		{name: "closed", list: pages, view: strings.Replace(view, "MERGED", "CLOSED", 1)},
		{name: "missing", list: pages, viewErr: errors.New("Could not resolve to a PullRequest with the number of 2.")},
		{name: "list error", listErr: lookupErr, wantErr: lookupErr.Error()},
		{name: "no matches", list: `[]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				calls++
				if calls == 1 && slices.Equal(args, []string{"api", "--paginate", endpoint}) {
					return []byte(tt.list), tt.listErr
				}
				if calls == 2 && tt.list == pages && len(args) == 7 && slices.Equal(args[:6], []string{"pr", "view", "2", "--repo", "acme/app", "--json"}) {
					return []byte(tt.view), tt.viewErr
				}
				t.Fatalf("unexpected call %d: %v", calls, args)
				return nil, nil
			}}
			pr, err := gh.BranchPR(t.Context(), "acme/app", "metronome/I1.1", BranchPRScope{})
			if (tt.wantErr == "" && err != nil) || (tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr))) || (tt.listErr != nil && err != tt.listErr) {
				t.Fatalf("error = %v, want %q", err, tt.wantErr)
			}
			if (tt.wantPR != (pr != nil)) || (pr != nil && (pr.Number != 2 || pr.MergedBy != "pat" || pr.MergeCommit != "def" || !pr.MergedAt.Equal(t0))) {
				t.Fatalf("unexpected PR: %+v", pr)
			}
			if tt.list == pages && calls != 2 {
				t.Fatalf("got %d calls, want listing and view", calls)
			}
		})
	}
}

func TestChooseBranchPRScope(t *testing.T) {
	const branch, repo = "metronome/I1.1", "acme/app"
	claimed := t0.Add(24 * time.Hour)
	merged := func(number int, at time.Time, head string) BranchPRCandidate {
		return BranchPRCandidate{Number: number, State: "closed", UpdatedAt: at, MergedAt: at, HeadRef: branch, HeadRepo: repo, HeadSHA: head}
	}
	open := BranchPRCandidate{Number: 3, State: "open", UpdatedAt: t0, HeadRef: branch, HeadRepo: repo, HeadSHA: "other"}
	for _, tt := range []struct {
		name       string
		scope      BranchPRScope
		candidates []BranchPRCandidate
		want       int
		stale      []int
	}{
		{"merged before the claim is stale", BranchPRScope{Since: claimed}, []BranchPRCandidate{merged(1, t0, "aaa")}, 0, []int{1}},
		{"merged after the claim is adopted", BranchPRScope{Since: claimed}, []BranchPRCandidate{merged(1, claimed.Add(time.Hour), "aaa")}, 1, nil},
		{"merged at another head is stale", BranchPRScope{Head: "bbb"}, []BranchPRCandidate{merged(1, claimed, "aaa")}, 0, []int{1}},
		{"merged at the submitted head is adopted", BranchPRScope{Since: claimed, Head: "AAA"}, []BranchPRCandidate{merged(1, claimed.Add(time.Hour), "aaa")}, 1, nil},
		{"an open PR always counts", BranchPRScope{Since: claimed, Head: "bbb"}, []BranchPRCandidate{merged(1, t0, "aaa"), open}, 3, []int{1}},
		{"the fresh merge beats a stale one", BranchPRScope{Since: claimed}, []BranchPRCandidate{merged(2, claimed.Add(time.Hour), "aaa"), merged(9, t0, "old")}, 2, []int{9}},
		{"no scope keeps the earlier behaviour", BranchPRScope{}, []BranchPRCandidate{merged(1, t0, "aaa")}, 1, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			number, ok, stale := chooseBranchPR(repo, branch, tt.candidates, tt.scope)
			var got []int
			for _, entry := range stale {
				got = append(got, entry.Number)
			}
			if number != tt.want || ok != (tt.want != 0) || !slices.Equal(got, tt.stale) {
				t.Fatalf("got %d %t %v, want %d %v", number, ok, got, tt.want, tt.stale)
			}
		})
	}
}

func TestGHBranchPRReportsAStaleMerge(t *testing.T) {
	const list = `[{"number":5,"state":"closed","merged_at":"2026-01-01T00:00:00Z","head":{"ref":"metronome/I1.1","sha":"aaa","repo":{"full_name":"acme/app"}}}]`
	calls := 0
	gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		calls++
		return []byte(list), nil
	}}
	pr, err := gh.BranchPR(t.Context(), "acme/app", "metronome/I1.1", BranchPRScope{Since: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)})
	var stale *StaleBranchPRError
	if pr != nil || !errors.As(err, &stale) || len(stale.Stale) != 1 || stale.Stale[0].Number != 5 || !strings.Contains(err.Error(), "acme/app#5") || calls != 1 {
		t.Fatal(pr, err, calls)
	}
}
