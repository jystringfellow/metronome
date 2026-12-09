package github

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const mergeFixtureHead = "c93d9229bbee5cda699d19a474b5eaaef95f77d3"

func TestMergePRLiveGate(t *testing.T) {
	const appRule = `[[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"Build","integration_id":123}]}}]]`
	for _, test := range []struct {
		name, fixture, from, to, method, refusal, rules string
		readError, noNamedApprovers, fallback           bool
		afterPreview, appSource                         bool
	}{
		{name: "ready despite optional failure", method: "merge"},
		{name: "required context present", rules: `[[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"Build"}]}}]]`, method: "merge"},
		{name: "required context on later page absent", rules: `[[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"Build"}]}}],[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"Security"}]}}]]`, refusal: `required check "Security"`},
		{name: "green optional context is not evidence", rules: `[[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"lint"}]}}]]`, fixture: "graphql_required_checks", from: `"FAILURE"`, to: `"SUCCESS"`, refusal: `required check "lint"`},
		{name: "green legacy status context", rules: `[[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"Build"}]}}]]`, fixture: "graphql_required_checks", from: `"CheckRun", "name": "Build", "status": "COMPLETED", "conclusion": "SUCCESS"`, to: `"StatusContext", "context": "Build", "state": "SUCCESS"`, method: "merge"},
		{name: "required app present", rules: appRule, appSource: true, method: "merge"},
		{name: "required app differs", rules: strings.Replace(appRule, "123", "456", 1), appSource: true, refusal: `required check "Build"`},
		{name: "required app cannot be verified", rules: appRule, refusal: `required check "Build"`},
		{name: "missing rule parameters", rules: `[[{"type":"required_status_checks"}]]`, refusal: "required status check rules are incomplete"},
		{name: "missing rule context", rules: `[[{"type":"required_status_checks","parameters":{"required_status_checks":[{}]}}]]`, refusal: "required status check rules are incomplete"},
		{name: "required checks unavailable", fallback: true, refusal: "required checks are unavailable"},
		{name: "any approver at head", noNamedApprovers: true, method: "merge"},
		{name: "no approval without named approvers", noNamedApprovers: true, fixture: "review_activity", from: `"state": "APPROVED"`, to: `"state": "COMMENTED"`, refusal: "no approving review"},
		{name: "reviewer outside named approvers", fixture: "review_activity", from: `"login": "rev"`, to: `"login": "other"`, refusal: "no approving review"},
		{name: "head changed", fixture: "pr_view", from: mergeFixtureHead, to: strings.Repeat("1", 40), refusal: "differs"},
		{name: "failed checks", fixture: "graphql_required_checks", from: `"SUCCESS"`, to: `"FAILURE"`, refusal: "checks failed"},
		{name: "pending checks", fixture: "graphql_required_checks", from: `"status": "COMPLETED", "conclusion": "SUCCESS"`, to: `"status": "IN_PROGRESS", "conclusion": null`, refusal: "not green"},
		{name: "no review at head", fixture: "review_activity", from: `{"oid": "` + mergeFixtureHead, to: `{"oid": "` + strings.Repeat("1", 40), refusal: "no approving review"},
		{name: "unknown mergeability", fixture: "pr_view", from: `"MERGEABLE"`, to: `"UNKNOWN"`, refusal: "MERGEABLE and CLEAN"},
		{name: "unstable", fixture: "pr_view", from: `"CLEAN"`, to: `"UNSTABLE"`, refusal: "MERGEABLE and CLEAN"},
		{name: "stale activity", fixture: "review_activity", from: `"headRefOid": "` + mergeFixtureHead, to: `"headRefOid": "` + strings.Repeat("1", 40), refusal: "not for the current head"},
		{name: "incomplete activity", fixture: "review_activity", from: `"comments": { "totalCount": 0, "nodes": [] }`, to: `"comments": null`, refusal: "review activity"},
		{name: "changes requested", fixture: "review_activity", from: `"state": "APPROVED"`, to: `"state": "CHANGES_REQUESTED"`, refusal: "requested changes"},
		{name: "unresolved thread", fixture: "review_activity", from: `"reviewThreads": { "totalCount": 0, "nodes": [] }`, to: `"reviewThreads": { "totalCount": 1, "nodes": [{"id":"example","isResolved":false,"comments":{"totalCount":0,"nodes":[]}}] }`, refusal: "unresolved"},
		{name: "not enough approvals", fixture: "rules_branches", from: "[[]]", to: `[[{"type":"pull_request","parameters":{"required_approving_review_count":2}}]]`, refusal: "not enough current-head approvals"},
		{name: "AI review missing", refusal: "waiting for review-bot"},
		{name: "head drift before PUT", afterPreview: true, fixture: "pr_view", from: mergeFixtureHead, to: strings.Repeat("1", 40), refusal: "differs"},
		{name: "checks drift before PUT", afterPreview: true, fixture: "graphql_required_checks", from: `"SUCCESS"`, to: `"FAILURE"`, refusal: "checks failed"},
		{name: "method drift before PUT", afterPreview: true, fixture: "graphql_merge_flags", from: `"mergeCommitAllowed":true`, to: `"mergeCommitAllowed":false`, refusal: "merge method changed"},
		{name: "review drift before PUT", afterPreview: true, fixture: "review_activity", from: `"state": "APPROVED"`, to: `"state": "CHANGES_REQUESTED"`, refusal: "requested changes"},
		{name: "missing draft status", fixture: "pr_view", from: `"isDraft": false`, to: `"isDraft": null`, refusal: "draft or review status is unavailable"},
		{name: "missing review status", fixture: "pr_view", from: `"reviewDecision": "APPROVED"`, to: `"other": "APPROVED"`, refusal: "draft or review status is unavailable"},
		{name: "unsupported rule after preview", afterPreview: true, fixture: "rules_branches", from: "[[]]", to: `[[{"type":"example_new_rule"}]]`, refusal: "unsupported base branch rule"},
		{name: "missing approval count", rules: `[[{"type":"pull_request","parameters":{"allowed_merge_methods":["merge"]}}]]`, refusal: "required review rules are incomplete"},
		{name: "queue", fixture: "rules_branches", from: "[[]]", to: `[[{"type":"creation"}],[{"type":"merge_queue"}]]`, refusal: "merge queue"},
		{name: "classic protection", fixture: "branches", from: "false", to: "true", refusal: "classic branch protection"},
		{name: "missing classic protection", fixture: "branches", from: `"enabled":false`, to: `"other":false`, refusal: "unknown merge queue status"},
		{name: "unreadable classic protection", fixture: "branches", readError: true, refusal: "unknown merge queue status"},
		{name: "method intersection", rules: `[[{"type":"pull_request","parameters":{"required_approving_review_count":1,"allowed_merge_methods":["merge","squash"]}},{"type":"pull_request","parameters":{"required_approving_review_count":1,"allowed_merge_methods":["squash","rebase"]}}]]`, method: "squash"},
		{name: "omitted methods", fixture: "rules_branches", from: "[[]]", to: `[[{"type":"pull_request","parameters":{"required_approving_review_count":1}}]]`, method: "merge"},
		{name: "null methods", rules: `[[{"type":"pull_request","parameters":{"required_approving_review_count":1,"allowed_merge_methods":null}},{"type":"pull_request","parameters":{"required_approving_review_count":1,"allowed_merge_methods":["squash"]}}]]`, method: "squash"},
		{name: "empty methods", rules: `[[{"type":"pull_request","parameters":{"required_approving_review_count":1,"allowed_merge_methods":[]}}]]`, refusal: "no merge method"},
		{name: "disjoint methods", rules: `[[{"type":"pull_request","parameters":{"required_approving_review_count":1,"allowed_merge_methods":["merge"]}},{"type":"pull_request","parameters":{"required_approving_review_count":1,"allowed_merge_methods":["squash"]}}]]`, refusal: "no merge method"},
		{name: "repo disallows method", fixture: "graphql_merge_flags", from: `"mergeCommitAllowed":true`, to: `"mergeCommitAllowed":false`, method: "squash"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mutation [][]string
			afterPreview := false
			query := requiredChecksQuery
			if strings.Contains(test.rules, `"integration_id"`) {
				query = mergeChecksQuery
			}
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				var fixture string
				switch {
				case args[0] == "pr":
					fixture = "pr_view"
				case slices.Contains(args, "query="+query):
					want := []string{"api", "graphql", "--hostname", "github.com", "--paginate", "-f", "query=" + query, "-f", "owner=acme", "-f", "name=app", "-F", "number=7"}
					if !slices.Equal(args, want) {
						t.Fatalf("required-check args: %q", args)
					}
					if test.fallback {
						return []byte(`{"errors":[{"message":"unavailable"}]}`), nil
					}
					fixture = "graphql_required_checks"
				case slices.Contains(args, "query="+activityQuery):
					fixture = "review_activity"
				case slices.Contains(args, "graphql"):
					fixture = "graphql_merge_flags"
				case slices.Contains(args, "repos/acme/app/rules/branches/trunk"):
					if test.rules != "" {
						return []byte(test.rules), nil
					}
					fixture = "rules_branches"
				case slices.Contains(args, "repos/acme/app/branches/trunk"):
					fixture = "branches"
				case slices.Contains(args, "PUT"):
					mutation = append(mutation, slices.Clone(args))
					fixture = "merge_put"
				default:
					t.Fatalf("unexpected gh args %q", args)
				}
				data, err := os.ReadFile(filepath.Join("testdata", "merge", fixture+".json"))
				if err != nil {
					t.Fatal(err)
				}
				if fixture == "graphql_required_checks" && test.appSource {
					data = []byte(strings.Replace(string(data), `"checkSuite": {`, `"checkSuite": {"app": {"databaseId": 123}, `, 1))
				}
				if fixture == test.fixture && (!test.afterPreview || afterPreview) {
					if test.readError {
						return nil, errors.New("read failed")
					}
					data = []byte(strings.ReplaceAll(string(data), test.from, test.to))
				}
				return data, nil
			}}
			target := MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: mergeFixtureHead, Approvers: []string{"rev"}}
			if test.name == "AI review missing" {
				target.RequiredAI = []string{"review-bot"}
			}
			if test.noNamedApprovers {
				target.Approvers = nil
			}
			preview, err := gh.MergePreview(t.Context(), target)
			if test.afterPreview {
				if err != nil {
					t.Fatal(err)
				}
				afterPreview = true
				_, err = gh.MergePR(t.Context(), target, preview)
			}
			if test.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), test.refusal) || len(mutation) != 0 {
					t.Fatalf("refusal: %v, mutations: %q, want %q", err, mutation, test.refusal)
				}
				return
			}
			if err != nil || preview.Method != test.method || preview.Base != "trunk" || preview.Head != target.Head || preview.Title != "Export records" {
				t.Fatalf("preview = %+v, %v", preview, err)
			}
			out, err := gh.MergePR(t.Context(), target, preview)
			want := []string{"api", "--hostname", "github.com", "-X", "PUT", "repos/acme/app/pulls/7/merge", "-f", "sha=" + target.Head, "-f", "merge_method=" + test.method}
			if err != nil || !out.Merged || out.SHA != "ca8061f07b5114e99b114023e6bf6e0b97a5ad06" || len(mutation) != 1 || !slices.Equal(mutation[0], want) {
				t.Fatalf("merge = %+v, %v, mutations = %q", out, err, mutation)
			}
		})
	}
}

func TestMergePROutcome(t *testing.T) {
	for _, test := range []struct {
		name, body, failure string
		unknown             bool
	}{
		{name: "lost response", failure: "connection reset", unknown: true},
		{name: "server error", failure: "gh: server error (HTTP 500)", unknown: true},
		{name: "no SHA", body: `{"merged":true}`, unknown: true},
		{name: "no verdict", body: `{"sha":"abc"}`, unknown: true},
		{name: "outdated head", failure: "gh: Head branch was modified (HTTP 409)"},
		{name: "not merged", body: `{"merged":false,"message":"cannot merge"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			gh := GH{Run: func(context.Context, ...string) ([]byte, error) {
				if test.failure != "" {
					return nil, errors.New(test.failure)
				}
				return []byte(test.body), nil
			}}
			out, err := gh.putMerge(t.Context(), MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: mergeFixtureHead}, "merge")
			if err != nil || out.Merged || out.Unknown != test.unknown {
				t.Fatalf("merge = %+v, %v", out, err)
			}
		})
	}
}
