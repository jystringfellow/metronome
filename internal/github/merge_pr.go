package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

type PRMerger interface {
	MergePreview(context.Context, MergeTarget) (MergePreview, error)
	PutMerge(context.Context, MergeTarget, string) (MergeOutcome, error)
}

var ErrMergeRefused = errors.New("merge refused")

func mergeRefusal(message string) error { return fmt.Errorf("%w: %s", ErrMergeRefused, message) }
func MergeHost() string {
	if host := os.Getenv("GH_HOST"); host != "" {
		return host
	}
	return "github.com"
}

type MergeTarget struct {
	RequireChecksRead bool
	Host, Repo, Head  string
	Number            int
	Delegates         []string
	Approvers         []string
	RequiredAI        []string
	RequiredAIAliases map[string][]string
	ClassicProtection string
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
	mergeRefused  = regexp.MustCompile(`(?m)\(HTTP (403|405|409|422)\)[ \t]*$`)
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
	const fields = "number,headRefOid,isDraft,state,mergeable,mergeStateStatus,reviewDecision,title,baseRefName,reviews"
	data, err := g.call(ctx, target.Repo, "pr", "view", strconv.Itoa(target.Number), "--repo", target.Host+"/"+target.Repo, "--json", fields)
	if err != nil {
		return MergePreview{}, err
	}
	var pr struct {
		ghPR
		Title   string `json:"title"`
		Base    string `json:"baseRefName"`
		IsDraft *bool  `json:"isDraft"`
	}
	if err := json.Unmarshal(data, &pr); err != nil {
		return MergePreview{}, fmt.Errorf("cannot read the GitHub PR: %w", err)
	}
	if pr.Number != target.Number || pr.HeadRefOid != target.Head {
		return MergePreview{}, mergeRefusal("the GitHub PR number or head differs from the recorded PR")
	}
	if pr.Base == "" || pr.Base == "." || pr.Base == ".." || pr.Title == "" {
		return MergePreview{}, errors.New("the GitHub PR title or base is unavailable")
	}
	if pr.IsDraft == nil || pr.ReviewDecision == nil {
		return MergePreview{}, errors.New("the GitHub PR draft or review status is unavailable")
	}
	pr.ghPR.IsDraft = *pr.IsDraft
	if target.RequireChecksRead && len(pr.Reviews) >= 100 {
		return MergePreview{}, mergeRefusal("PR snapshot reviews may be truncated")
	}
	snap := snapshotOf(target.Repo, pr.ghPR)
	if snap.State != PROpen || snap.Draft {
		return MergePreview{}, mergeRefusal("PR is not open and ready for review")
	}
	if snap.Mergeable != "MERGEABLE" || snap.MergeState != "CLEAN" {
		return MergePreview{}, mergeRefusal("GitHub must report MERGEABLE and CLEAN")
	}
	policy, err := g.readMergePolicy(ctx, target, pr.Base)
	if err != nil {
		return MergePreview{}, err
	}
	if err := g.manualMergeChecks(ctx, target, snap, policy.Checks); err != nil {
		return MergePreview{}, err
	}
	if err := g.manualMergeReviews(ctx, target, snap, policy.Approvals); err != nil {
		return MergePreview{}, err
	}
	return MergePreview{Repo: target.Repo, Number: target.Number, Title: pr.Title, Base: pr.Base, Head: target.Head, Method: policy.Method}, nil
}

func (g GH) manualMergeChecks(ctx context.Context, target MergeTarget, snap *Snapshot, required []mergeRequiredCheck) error {
	query := requiredChecksQuery
	if slices.ContainsFunc(required, func(check mergeRequiredCheck) bool { return check.IntegrationID != 0 }) {
		query = mergeChecksQuery
	}
	obs, err := g.readRequiredChecks(ctx, target.Host, snap, query)
	if err != nil {
		return errors.New("required checks are unavailable for the current head")
	}
	snap.applyRequiredChecks(obs)
	if snap.HeadChecks == ChecksFailure {
		return mergeRefusal("required checks failed")
	}
	if snap.HeadChecks != ChecksSuccess {
		return mergeRefusal("required checks are not green")
	}
	for _, requirement := range required {
		var matching []checkObs
		for _, check := range obs {
			if check.label() == requirement.Context && (requirement.IntegrationID == 0 || check.appID == requirement.IntegrationID) {
				matching = append(matching, check)
			}
		}
		state, _, _, _ := foldChecks(latestChecks(matching), func(check checkObs) bool { return check.required })
		if state != ChecksSuccess {
			return fmt.Errorf("%w: required check %q has no complete green evidence on the current head", ErrMergeRefused, requirement.Context)
		}
	}
	return nil
}

func (g GH) manualMergeReviews(ctx context.Context, target MergeTarget, snap *Snapshot, requiredApprovals int) error {
	g.reviewHost = target.Host
	read := ReadReviewActivity(ctx, g, snap)
	if complete, _ := ReviewActivityComplete(snap, read); complete.Readiness != ReadinessReady {
		return errors.New(complete.Reason)
	}
	if snap.ReviewDecision != "APPROVED" && (snap.ReviewDecision != "" || requiredApprovals > 0) {
		return mergeRefusal("GitHub has not approved the required reviews")
	}
	activity := read.Activity
	for _, thread := range activity.Threads {
		if !thread.Resolved {
			return mergeRefusal("a review thread is unresolved")
		}
	}
	var reviews []Review
	people := map[string]bool{}
	for _, review := range activity.ReviewBodies {
		if review.State == ReviewApproved || review.State == ReviewChangesRequested || review.State == ReviewDismissed {
			if review.Author.Login == "" || review.CreatedAt.IsZero() || (review.State == ReviewApproved && review.CommitSHA == "") {
				return errors.New("review verdict evidence is incomplete")
			}
		}
		people[review.Author.Login] = review.Author.Person
		reviews = append(reviews, review.verdict())
	}
	peopleCount := 0
	eligible := false
	for _, review := range latestVerdicts(reviews, nil) {
		if review.State == ReviewChangesRequested {
			return mergeRefusal("a reviewer has requested changes")
		}
		if review.State == ReviewApproved && review.CommitSHA == snap.HeadSHA && people[review.Author] {
			peopleCount++
		}
	}

	snap.Reviews = reviews
	if blocker := snap.reviewBlocker(target.Approvers); blocker != "" {
		return errors.New(blocker)
	}
	for _, review := range latestVerdicts(reviews, target.Approvers) {
		if review.State == ReviewApproved && review.CommitSHA == snap.HeadSHA && (people[review.Author] || slices.Contains(target.Delegates, flow.NormalizeBotLogin(review.Author))) {
			eligible = true
		}
	}
	if peopleCount < requiredApprovals || !eligible {
		return mergeRefusal("not enough current-head approvals")
	}
	required := flow.ReviewSettings{RequiredAIReviewers: target.RequiredAI, AIReviewerAliases: target.RequiredAIAliases}
	for _, login := range target.RequiredAI {
		if !slices.ContainsFunc(activity.ReviewBodies, func(review ReviewBody) bool {
			return qualifyingAIReview(review, required.RequiredAIReviewerLogins(login), snap.HeadSHA)
		}) {
			return fmt.Errorf("waiting for %s to review the current head", login)
		}
	}
	return nil
}

type mergeBranchRule struct {
	Type       string `json:"type"`
	Parameters struct {
		AllowedMethods    []string             `json:"allowed_merge_methods"`
		RequiredApprovals *int                 `json:"required_approving_review_count"`
		RequiredChecks    []mergeRequiredCheck `json:"required_status_checks"`
	} `json:"parameters"`
}

type mergeRequiredCheck struct {
	Context       string `json:"context"`
	IntegrationID int64  `json:"integration_id"`
}

type mergePolicy struct {
	Method    string
	Approvals int
	Checks    []mergeRequiredCheck
}

func mergePolicyReadFailure(reason string, err error) error {
	if err == nil {
		return errors.New(reason)
	}
	status := mergeRefused.FindStringSubmatch(err.Error())
	if status != nil && status[1] == "403" && !updateRateLimit.MatchString(err.Error()) {
		return fmt.Errorf("%w: %s: %w", ErrMergeRefused, reason, err)
	}
	return fmt.Errorf("%s: %w", reason, err)
}

func (g GH) readMergePolicy(ctx context.Context, target MergeTarget, base string) (mergePolicy, error) {
	branch := url.PathEscape(base)
	data, err := g.call(ctx, target.Repo, "api", "--hostname", target.Host, "--paginate", "--slurp", "repos/"+target.Repo+"/rules/branches/"+branch)
	var pages [][]mergeBranchRule
	if err != nil || json.Unmarshal(data, &pages) != nil || len(pages) == 0 {
		return mergePolicy{}, mergePolicyReadFailure("unknown merge queue status: cannot read the base branch rules; use GitHub", err)
	}
	methods := slices.Clone(mergeMethods)
	var policy mergePolicy
	for _, rules := range pages {
		if rules == nil {
			return mergePolicy{}, errors.New("unknown merge queue status: missing base branch rules; use GitHub")
		}
		for _, rule := range rules {
			switch rule.Type {
			case "":
				return mergePolicy{}, errors.New("unknown merge queue status: an unreadable base branch rule; use GitHub")
			case "merge_queue":
				return mergePolicy{}, mergeRefusal("this base branch uses a merge queue; use GitHub")
			case "creation", "deletion", "non_fast_forward":
			case "pull_request":
				if rule.Parameters.RequiredApprovals == nil || *rule.Parameters.RequiredApprovals < 0 {
					return mergePolicy{}, errors.New("required review rules are incomplete")
				}
				policy.Approvals = max(policy.Approvals, *rule.Parameters.RequiredApprovals)
				if allowed := rule.Parameters.AllowedMethods; allowed != nil {
					methods = slices.DeleteFunc(methods, func(method string) bool { return !slices.Contains(allowed, method) })
				}
			case "required_status_checks":
				checks := rule.Parameters.RequiredChecks
				if checks == nil || slices.ContainsFunc(checks, func(check mergeRequiredCheck) bool {
					return strings.TrimSpace(check.Context) == "" || check.IntegrationID < 0
				}) {
					return mergePolicy{}, errors.New("required status check rules are incomplete")
				}
				policy.Checks = append(policy.Checks, checks...)
			default:
				return mergePolicy{}, mergeRefusal("unsupported base branch rule; use GitHub")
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
		return mergePolicy{}, mergePolicyReadFailure("unknown merge queue status: cannot read classic branch protection; use GitHub", err)
	}
	if *branchInfo.Protection.Enabled {
		if !(flow.MergeSettings{ClassicProtection: target.ClassicProtection}).EvaluatesClassicProtection() {
			return mergePolicy{}, mergeRefusal(classicProtectionRefusal)
		}
		if err := g.applyClassicProtection(ctx, target, branch, &policy, &methods); err != nil {
			return mergePolicy{}, err
		}
	}
	owner, name, _ := strings.Cut(target.Repo, "/")
	data, err = g.call(ctx, target.Repo, "api", "graphql", "--hostname", target.Host,
		"-f", "query="+repositoryMergeQuery, "-f", "owner="+owner, "-f", "name="+name)
	if err != nil {
		return mergePolicy{}, mergePolicyReadFailure("cannot read the repository's GitHub merge methods", err)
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
		return mergePolicy{}, errors.New("cannot read the repository's GitHub merge methods")
	}
	repo := settings.Data.Repository
	if repo.Merge == nil || repo.Squash == nil || repo.Rebase == nil {
		return mergePolicy{}, errors.New("the repository's GitHub merge methods are incomplete")
	}
	allowed := map[string]bool{"merge": *repo.Merge, "squash": *repo.Squash, "rebase": *repo.Rebase}
	for _, method := range methods {
		if allowed[method] {
			policy.Method = method
			return policy, nil
		}
	}
	return mergePolicy{}, mergeRefusal("no merge method is allowed by both the branch rules and repository settings")
}

const classicProtectionRefusal = "classic branch protection is enabled; use GitHub"

var protectionGone = regexp.MustCompile(`(?m)\(HTTP (403|404)\)[ \t]*$`)

type classicEnabled struct {
	Enabled *bool `json:"enabled"`
}

type classicProtection struct {
	StatusChecks *struct {
		Strict   bool      `json:"strict"`
		Contexts *[]string `json:"contexts"`
		Checks   *[]struct {
			Context string `json:"context"`
			AppID   *int64 `json:"app_id"`
		} `json:"checks"`
	} `json:"required_status_checks"`
	Reviews *struct {
		DismissStale     bool `json:"dismiss_stale_reviews"`
		CodeOwners       bool `json:"require_code_owner_reviews"`
		LastPushApproval bool `json:"require_last_push_approval"`
		Approvals        *int `json:"required_approving_review_count"`
	} `json:"required_pull_request_reviews"`
	LinearHistory          *classicEnabled `json:"required_linear_history"`
	ConversationResolution *classicEnabled `json:"required_conversation_resolution"`
	Signatures             *classicEnabled `json:"required_signatures"`
	LockBranch             *classicEnabled `json:"lock_branch"`
	Restrictions           json.RawMessage `json:"restrictions"`
}

var classicProtectionFields = map[string][]string{
	"": {"url", "enforce_admins", "allow_force_pushes", "allow_deletions", "block_creations", "allow_fork_syncing",
		"required_status_checks", "required_pull_request_reviews", "required_linear_history", "required_conversation_resolution",
		"required_signatures", "lock_branch", "restrictions"},
	"required_status_checks":           {"url", "contexts_url", "enforcement_level", "strict", "contexts", "checks"},
	"required_status_checks.checks":    {"context", "app_id"},
	"required_pull_request_reviews":    {"url", "dismissal_restrictions", "bypass_pull_request_allowances", "dismiss_stale_reviews", "require_code_owner_reviews", "required_approving_review_count", "require_last_push_approval"},
	"required_linear_history":          {"enabled"},
	"required_conversation_resolution": {"enabled"},
	"required_signatures":              {"url", "enabled"},
	"lock_branch":                      {"enabled"},
}

func unknownClassicField(data json.RawMessage, path string) string {
	var object map[string]json.RawMessage
	if json.Unmarshal(data, &object) != nil {
		if path == "required_status_checks.checks" {
			var list []json.RawMessage
			_ = json.Unmarshal(data, &list)
			for _, entry := range list {
				if name := unknownClassicField(entry, path); name != "" {
					return name
				}
			}
		}
		return ""
	}
	keys := slices.Sorted(maps.Keys(object))
	for _, key := range keys {
		if !slices.Contains(classicProtectionFields[path], key) {
			return strings.TrimPrefix(path+"."+key, ".")
		}
	}
	for _, key := range keys {
		child := strings.TrimPrefix(path+"."+key, ".")
		if _, nested := classicProtectionFields[child]; nested {
			if name := unknownClassicField(object[key], child); name != "" {
				return name
			}
		}
	}
	return ""
}

func (g GH) applyClassicProtection(ctx context.Context, target MergeTarget, branch string, policy *mergePolicy, methods *[]string) error {
	data, err := g.call(ctx, target.Repo, "api", "--hostname", target.Host, "repos/"+target.Repo+"/branches/"+branch+"/protection")
	if err != nil {
		if protectionGone.MatchString(err.Error()) && !updateRateLimit.MatchString(err.Error()) {
			return fmt.Errorf("%w: %s: %w", ErrMergeRefused, classicProtectionRefusal, err)
		}
		return fmt.Errorf("cannot read classic branch protection: %w", err)
	}
	var protection classicProtection
	if json.Unmarshal(data, &protection) != nil {
		return mergeRefusal(classicProtectionRefusal)
	}
	var checks []mergeRequiredCheck
	if rule := protection.StatusChecks; rule != nil {
		if rule.Contexts == nil && rule.Checks == nil {
			return mergeRefusal(classicProtectionRefusal)
		}
		if rule.Contexts != nil {
			for _, name := range *rule.Contexts {
				checks = append(checks, mergeRequiredCheck{Context: name})
			}
		}
		if rule.Checks != nil {
			for _, check := range *rule.Checks {
				required := mergeRequiredCheck{Context: check.Context}
				if check.AppID != nil {
					if *check.AppID < -1 {
						return mergeRefusal(classicProtectionRefusal)
					}
					required.IntegrationID = max(*check.AppID, 0)
				}
				checks = append(checks, required)
			}
		}
		if slices.ContainsFunc(checks, func(check mergeRequiredCheck) bool { return strings.TrimSpace(check.Context) == "" }) {
			return mergeRefusal(classicProtectionRefusal)
		}
	}
	if protection.Reviews != nil && (protection.Reviews.Approvals == nil || *protection.Reviews.Approvals < 0) {
		return mergeRefusal(classicProtectionRefusal)
	}
	if name := unknownClassicField(data, ""); name != "" {
		return mergeRefusal("classic branch protection has unrecognised field " + name + "; use GitHub")
	}
	enabled := func(rule *classicEnabled) bool { return rule != nil && rule.Enabled != nil && *rule.Enabled }
	for _, unsupported := range []struct {
		on   bool
		rule string
	}{
		{protection.Reviews != nil && protection.Reviews.CodeOwners, "code owner review"},
		{protection.Reviews != nil && protection.Reviews.LastPushApproval, "last push approval"},
		{enabled(protection.Signatures), "signed commits"},
		{enabled(protection.LockBranch), "a locked branch"},
		{len(protection.Restrictions) != 0 && string(protection.Restrictions) != "null", "push restrictions"},
	} {
		if unsupported.on {
			return mergeRefusal("classic branch protection requires " + unsupported.rule + "; use GitHub")
		}
	}
	if protection.Reviews != nil {
		policy.Approvals = max(policy.Approvals, *protection.Reviews.Approvals)
	}
	policy.Checks = append(policy.Checks, checks...)
	if enabled(protection.LinearHistory) {
		*methods = slices.DeleteFunc(*methods, func(method string) bool { return method == "merge" })
	}
	return nil
}

func (g GH) MergePR(ctx context.Context, target MergeTarget, expected MergePreview) (MergeOutcome, error) {
	current, err := g.MergePreview(ctx, target)
	if err != nil {
		return MergeOutcome{}, err
	}
	if current != expected {
		return MergeOutcome{}, errors.New("the confirmed GitHub PR or merge method changed")
	}
	return g.putMerge(ctx, target, current.Method)
}

func (g GH) PutMerge(ctx context.Context, target MergeTarget, method string) (MergeOutcome, error) {
	if err := target.validate(); err != nil {
		return MergeOutcome{}, err
	}
	if !slices.Contains(mergeMethods, method) {
		return MergeOutcome{}, errors.New("invalid merge method")
	}
	return g.putMerge(ctx, target, method)
}

func (g GH) putMerge(ctx context.Context, target MergeTarget, method string) (MergeOutcome, error) {
	data, err := g.call(ctx, target.Repo, "api", "--hostname", target.Host, "-X", "PUT",
		fmt.Sprintf("repos/%s/pulls/%d/merge", target.Repo, target.Number), "-f", "sha="+target.Head, "-f", "merge_method="+method)
	if err != nil {
		if mergeRefused.MatchString(err.Error()) && !updateRateLimit.MatchString(err.Error()) {
			return MergeOutcome{Message: err.Error()}, nil
		}
		return MergeOutcome{Unknown: true}, nil
	}
	var result struct {
		SHA     string `json:"sha"`
		Message string `json:"message"`
		Merged  *bool  `json:"merged"`
	}
	if json.Unmarshal(data, &result) != nil || result.Merged == nil || (*result.Merged && !mergeHeadSHA.MatchString(result.SHA)) {
		return MergeOutcome{Unknown: true}, nil
	}
	return MergeOutcome{SHA: result.SHA, Message: result.Message, Merged: *result.Merged}, nil
}
