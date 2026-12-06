package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
)

type BranchPRFinder interface {
	BranchPR(ctx context.Context, repo, branch string) (*PullRequest, error)
}

type ForkPRFinder interface {
	ForkPR(ctx context.Context, repo, pushRepo, branch string, includeClosed bool) (*PullRequest, error)
}

func (g GH) ForkPR(ctx context.Context, repo, pushRepo, branch string, includeClosed bool) (*PullRequest, error) {
	owner, _, _ := strings.Cut(pushRepo, "/")
	query := url.Values{"head": {owner + ":" + branch}, "state": {"all"}, "per_page": {"100"}}
	data, err := g.call(ctx, repo, "api", "--paginate", "repos/"+repo+"/pulls?"+query.Encode())
	if err != nil {
		return nil, err
	}
	candidates, err := ParseBranchPRCandidates(data)
	if err != nil {
		return nil, err
	}
	number, ok := ChooseBranchPR(pushRepo, branch, candidates)
	if includeClosed {
		var best BranchPRCandidate
		for _, candidate := range candidates {
			if candidate.HeadRef != branch || !strings.EqualFold(candidate.HeadRepo, pushRepo) || (candidate.State != "open" && candidate.State != "closed") {
				continue
			}
			if best.Number == 0 || (candidate.State == "open" && best.State != "open") || (candidate.State == best.State && (candidate.UpdatedAt.After(best.UpdatedAt) || (candidate.UpdatedAt.Equal(best.UpdatedAt) && candidate.Number > best.Number))) {
				best = candidate
			}
		}
		number, ok = best.Number, best.Number != 0
	}
	if !ok {
		return nil, nil
	}
	pr, err := g.PR(ctx, repo, number)
	if err != nil || pr == nil {
		return nil, err
	}
	if err := CheckForkHead(pr, repo, pushRepo, branch); err != nil {
		return nil, err
	}
	if !includeClosed && pr.State == PRClosed {
		return nil, nil
	}
	return pr, nil
}

func CheckForkHead(pr *PullRequest, repo, pushRepo, branch string) error {
	// Repo is supplied by the lookup; a returned URL must independently agree with it.
	if pr.URL != "" {
		link, err := url.Parse(pr.URL)
		path := fmt.Sprintf("/%s/pull/%d", repo, pr.Number)
		if err != nil || link.Host == "" || (link.Scheme != "https" && link.Scheme != "http") || !strings.EqualFold(link.Path, path) {
			return fmt.Errorf("%s URL %q does not match its upstream repository and number", FormatPRRef(repo, pr.Number), pr.URL)
		}
	}
	if !strings.EqualFold(pr.Repo, repo) || !strings.EqualFold(pr.HeadRepo, pushRepo) || pr.HeadRef != branch {
		return fmt.Errorf("%s head does not match %s:%s", FormatPRRef(repo, pr.Number), pushRepo, branch)
	}
	return nil
}

type BranchRepoMismatchError struct {
	Repo, Branch string
	Found        []string
}

func (e *BranchRepoMismatchError) Error() string {
	return fmt.Sprintf("no PR on branch %s in %s; PRs on that branch come from %s; if the repository was renamed or transferred, a person must update it; nothing recorded", e.Branch, e.Repo, strings.Join(e.Found, ", "))
}

type BranchPRCandidate struct {
	Number              int
	State               string
	UpdatedAt, MergedAt time.Time
	HeadRef, HeadRepo   string
}

func ParseBranchPRCandidates(data []byte) ([]BranchPRCandidate, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	candidates := []BranchPRCandidate{}
	for page := 0; ; page++ {
		var entries []struct {
			Number    int
			State     string
			UpdatedAt time.Time `json:"updated_at"`
			MergedAt  time.Time `json:"merged_at"`
			Head      struct {
				Ref  string
				Repo struct {
					FullName string `json:"full_name"`
				}
			}
		}
		err := decoder.Decode(&entries)
		if err == io.EOF && page > 0 {
			return candidates, nil
		}
		if err != nil {
			return nil, fmt.Errorf("gh api pulls output: %w", err)
		}
		if entries == nil {
			return nil, fmt.Errorf("gh api pulls output: expected an array")
		}
		for _, entry := range entries {
			if entry.Number <= 0 {
				return nil, fmt.Errorf("gh api pulls output: expected a positive PR number")
			}
			candidates = append(candidates, BranchPRCandidate{
				Number: entry.Number, State: entry.State, UpdatedAt: entry.UpdatedAt, MergedAt: entry.MergedAt,
				HeadRef: entry.Head.Ref, HeadRepo: entry.Head.Repo.FullName,
			})
		}
	}
}

func ChooseBranchPR(repo, branch string, candidates []BranchPRCandidate) (number int, ok bool) {
	var bestTime time.Time
	var bestOpen bool
	for _, candidate := range candidates {
		if candidate.HeadRef != branch || !strings.EqualFold(candidate.HeadRepo, repo) {
			continue
		}
		open := candidate.State == "open"
		when := candidate.UpdatedAt
		if !open {
			if candidate.State != "closed" || candidate.MergedAt.IsZero() {
				continue
			}
			when = candidate.MergedAt
		}
		if !ok || (open && !bestOpen) || (open == bestOpen &&
			(when.After(bestTime) || (when.Equal(bestTime) && candidate.Number > number))) {
			number, ok, bestOpen, bestTime = candidate.Number, true, open, when
		}
	}
	return number, ok
}

func otherHeadRepos(repo, branch string, candidates []BranchPRCandidate) []string {
	found := map[string]struct{}{}
	for _, candidate := range candidates {
		if candidate.HeadRef != branch || candidate.HeadRepo == "" || strings.EqualFold(candidate.HeadRepo, repo) {
			continue
		}
		if candidate.State == "open" || (candidate.State == "closed" && !candidate.MergedAt.IsZero()) {
			found[candidate.HeadRepo] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(found))
}

func (g GH) BranchPR(ctx context.Context, repo, branch string) (*PullRequest, error) {
	owner, _, _ := strings.Cut(repo, "/")
	query := url.Values{"head": {owner + ":" + branch}, "state": {"all"}, "per_page": {"100"}}
	data, err := g.call(ctx, repo, "api", "--paginate", "repos/"+repo+"/pulls?"+query.Encode())
	if err != nil {
		return nil, err
	}
	candidates, err := ParseBranchPRCandidates(data)
	if err != nil {
		return nil, err
	}
	number, ok := ChooseBranchPR(repo, branch, candidates)
	if !ok {
		if found := otherHeadRepos(repo, branch, candidates); len(found) > 0 {
			return nil, &BranchRepoMismatchError{Repo: repo, Branch: branch, Found: found}
		}
		return nil, nil
	}
	pr, err := g.PR(ctx, repo, number)
	if err != nil || pr == nil {
		return nil, err
	}
	if pr.HeadRef != branch || !strings.EqualFold(pr.HeadRepo, repo) || pr.CrossRepository {
		return nil, fmt.Errorf("%s head changed between listing and fetch", FormatPRRef(repo, number))
	}
	if pr.State == PRClosed {
		return nil, nil
	}
	return pr, nil
}
