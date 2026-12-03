package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type MergeTarget struct {
	Host, Repo, Head string
	Number           int
	Approvers        []string
}

type MergePreview struct {
	Repo                      string
	Number                    int
	Title, Base, Head, Method string
}

type MergeOutcome struct {
	SHA     string
	Message string
	Merged  bool
	Unknown bool
}

var (
	mergeHostname = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*$`)
	mergeHeadSHA  = regexp.MustCompile(`^[a-fA-F0-9]{40}$`)
	mergeRefused  = regexp.MustCompile(`(?m)\(HTTP (405|409|422)\)[ \t]*$`)
	mergeMethods  = []string{"merge", "squash", "rebase"}
)

const repositoryMergeQuery = `query($owner: String!, $name: String!) { repository(owner: $owner, name: $name) { mergeCommitAllowed squashMergeAllowed rebaseMergeAllowed } }`

func (target MergeTarget) validate() error {
	if !ValidRepo(target.Repo) || target.Number <= 0 || !mergeHeadSHA.MatchString(target.Head) || !mergeHostname.MatchString(target.Host) {
		return errors.New("invalid GitHub host, repository, PR number or recorded head SHA")
	}
	return nil
}

func (g GH) MergePreview(ctx context.Context, target MergeTarget) (MergePreview, error) {
	if err := target.validate(); err != nil {
		return MergePreview{}, err
	}
	data, err := g.call(ctx, target.Repo, "pr", "view", strconv.Itoa(target.Number), "--repo", target.Host+"/"+target.Repo, "--json", prFields+",title,baseRefName")
	if err != nil {
		return MergePreview{}, err
	}
	var pr struct {
		ghPR
		Title string `json:"title"`
		Base  string `json:"baseRefName"`
	}
	if err := json.Unmarshal(data, &pr); err != nil {
		return MergePreview{}, fmt.Errorf("cannot read the GitHub PR: %w", err)
	}
	if pr.Number != target.Number || pr.HeadRefOid != target.Head {
		return MergePreview{}, errors.New("the GitHub PR number or head differs from the recorded PR")
	}
	if pr.Base == "" || pr.Base == "." || pr.Base == ".." || pr.Title == "" {
		return MergePreview{}, errors.New("the GitHub PR title or base is unavailable")
	}
	snap := snapshotOf(target.Repo, pr.ghPR)
	if snap.State == PROpen {
		_ = g.requiredChecks(ctx, target.Host, snap)
	}
	if readiness := snap.mergeReadiness(target.Approvers); readiness.Readiness != ReadinessReady {
		return MergePreview{}, errors.New(readiness.Reason)
	}
	method, err := g.mergeMethod(ctx, target, pr.Base)
	if err != nil {
		return MergePreview{}, err
	}
	return MergePreview{Repo: target.Repo, Number: target.Number, Title: pr.Title, Base: pr.Base, Head: target.Head, Method: method}, nil
}

type mergeBranchRule struct {
	Type       string `json:"type"`
	Parameters struct {
		AllowedMethods []string `json:"allowed_merge_methods"`
	} `json:"parameters"`
}

func (g GH) mergeMethod(ctx context.Context, target MergeTarget, base string) (string, error) {
	branch := url.PathEscape(base)
	data, err := g.call(ctx, target.Repo, "api", "--hostname", target.Host, "--paginate", "--slurp", "repos/"+target.Repo+"/rules/branches/"+branch)
	var pages [][]mergeBranchRule
	if err != nil || json.Unmarshal(data, &pages) != nil || len(pages) == 0 {
		return "", errors.New("unknown merge queue status: cannot read the base branch rules; use GitHub")
	}
	methods := slices.Clone(mergeMethods)
	for _, rules := range pages {
		if rules == nil {
			return "", errors.New("unknown merge queue status: missing base branch rules; use GitHub")
		}
		for _, rule := range rules {
			switch rule.Type {
			case "":
				return "", errors.New("unknown merge queue status: an unreadable base branch rule; use GitHub")
			case "merge_queue":
				return "", errors.New("this base branch uses a merge queue; use GitHub")
			case "pull_request":
				if allowed := rule.Parameters.AllowedMethods; allowed != nil {
					methods = slices.DeleteFunc(methods, func(method string) bool { return !slices.Contains(allowed, method) })
				}
			}
		}
	}
	data, err = g.call(ctx, target.Repo, "api", "--hostname", target.Host, "repos/"+target.Repo+"/branches/"+branch)
	var branchInfo struct {
		Protection struct {
			Enabled *bool `json:"enabled"`
		} `json:"protection"`
	}
	if err != nil || json.Unmarshal(data, &branchInfo) != nil || branchInfo.Protection.Enabled == nil {
		return "", errors.New("unknown merge queue status: cannot read classic branch protection; use GitHub")
	}
	if *branchInfo.Protection.Enabled {
		return "", errors.New("classic branch protection is enabled; use GitHub")
	}
	owner, name, _ := strings.Cut(target.Repo, "/")
	data, err = g.call(ctx, target.Repo, "api", "graphql", "--hostname", target.Host,
		"-f", "query="+repositoryMergeQuery, "-f", "owner="+owner, "-f", "name="+name)
	if err != nil {
		return "", err
	}
	var settings struct {
		Errors []json.RawMessage `json:"errors"`
		Data   struct {
			Repository struct {
				Merge  *bool `json:"mergeCommitAllowed"`
				Squash *bool `json:"squashMergeAllowed"`
				Rebase *bool `json:"rebaseMergeAllowed"`
			} `json:"repository"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &settings) != nil || len(settings.Errors) != 0 {
		return "", errors.New("cannot read the repository's GitHub merge methods")
	}
	repo := settings.Data.Repository
	if repo.Merge == nil || repo.Squash == nil || repo.Rebase == nil {
		return "", errors.New("the repository's GitHub merge methods are incomplete")
	}
	allowed := map[string]bool{"merge": *repo.Merge, "squash": *repo.Squash, "rebase": *repo.Rebase}
	for _, method := range methods {
		if allowed[method] {
			return method, nil
		}
	}
	return "", errors.New("no merge method is allowed by both the branch rules and repository settings")
}

func (g GH) MergePR(ctx context.Context, target MergeTarget, method string) (MergeOutcome, error) {
	if err := target.validate(); err != nil {
		return MergeOutcome{}, err
	}
	if !slices.Contains(mergeMethods, method) {
		return MergeOutcome{}, errors.New("invalid GitHub merge method")
	}
	data, err := g.call(ctx, target.Repo, "api", "--hostname", target.Host, "-X", "PUT",
		fmt.Sprintf("repos/%s/pulls/%d/merge", target.Repo, target.Number), "-f", "sha="+target.Head, "-f", "merge_method="+method)
	if err != nil {
		if mergeRefused.MatchString(err.Error()) {
			return MergeOutcome{Message: err.Error()}, nil
		}
		return MergeOutcome{Unknown: true}, nil
	}
	var result struct {
		SHA     string `json:"sha"`
		Message string `json:"message"`
		Merged  *bool  `json:"merged"`
	}
	if json.Unmarshal(data, &result) != nil || result.Merged == nil || (*result.Merged && strings.TrimSpace(result.SHA) == "") {
		return MergeOutcome{Unknown: true}, nil
	}
	return MergeOutcome{SHA: result.SHA, Message: result.Message, Merged: *result.Merged}, nil
}
