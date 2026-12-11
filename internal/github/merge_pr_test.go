package github

import (
	"context"
	"encoding/json"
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
		name, fixture, from, to, method, refusal, rules, classic string
		readError, noNamedApprovers, fallback                    bool
		afterPreview, appSource                                  bool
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
		{name: "pending approval gate", fixture: "graphql_required_checks", from: `{"__typename": "CheckRun", "name": "Build"`, to: `{"__typename": "StatusContext", "context": "Approval count", "state": "PENDING", "createdAt": "2026-12-01T17:06:52Z", "isRequired": true}, {"__typename": "CheckRun", "name": "Build"`, refusal: "not green"},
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
		{name: "classic protection refuse", classic: "refuse", fixture: "branches", from: "false", to: "true", refusal: "classic branch protection is enabled; use GitHub"},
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
			target := MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: mergeFixtureHead, Approvers: []string{"rev"}, ClassicProtection: test.classic}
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

func TestMergeClassicProtection(t *testing.T) {
	const reviews = `"required_approving_review_count": 1,`
	const contexts = `"contexts": ["Build"],`
	const unresolved = `"reviewThreads": { "totalCount": 1, "nodes": [{"id":"example","isResolved":false,"comments":{"totalCount":0,"nodes":[]}}] }`
	ruleset := func(rules string) string { return "[[" + rules + "]]" }
	for _, test := range []struct {
		name, from, to, body, readError, rules, fixture, fixtureFrom, fixtureTo, method, refusal string
		appSource, unprotected, retryable                                                        bool
	}{
		{name: "approvals met", method: "merge"},
		{name: "strict with clean head", method: "merge"},
		{name: "stale dismissal and conversation resolution", method: "merge"},
		{name: "neutral fields accepted", from: `"allow_fork_syncing": {"enabled": false}`, to: `"allow_fork_syncing": {"enabled": true}, "allow_force_pushes": {"enabled": true}`, method: "merge"},
		{name: "checks from an app source", from: `"app_id": null`, to: `"app_id": 123`, appSource: true, method: "merge"},
		{name: "checks from any source", from: `"app_id": null`, to: `"app_id": -1`, method: "merge"},
		{name: "legacy contexts only", body: `{"required_status_checks": {"strict": false, "contexts": ["Build"]}}`, method: "merge"},
		{name: "linear history picks squash", from: `"required_linear_history": {"enabled": false}`, to: `"required_linear_history": {"enabled": true}`, method: "squash"},
		{name: "protection disabled is never read", unprotected: true, method: "merge"},
		{name: "code owners", from: `"require_code_owner_reviews": false`, to: `"require_code_owner_reviews": true`, refusal: "classic branch protection requires code owner review; use GitHub"},
		{name: "last push approval", from: `"require_last_push_approval": false`, to: `"require_last_push_approval": true`, refusal: "classic branch protection requires last push approval; use GitHub"},
		{name: "signatures", from: `/required_signatures", "enabled": false`, to: `/required_signatures", "enabled": true`, refusal: "classic branch protection requires signed commits; use GitHub"},
		{name: "lock branch", from: `"lock_branch": {"enabled": false}`, to: `"lock_branch": {"enabled": true}`, refusal: "classic branch protection requires a locked branch; use GitHub"},
		{name: "restrictions", from: `"lock_branch"`, to: `"restrictions": {"users": [], "teams": [], "apps": []}, "lock_branch"`, refusal: "classic branch protection requires push restrictions; use GitHub"},
		{name: "unknown top-level field", from: `"lock_branch"`, to: `"future_rule": {"enabled": false}, "lock_branch"`, refusal: "classic branch protection has unrecognised field future_rule; use GitHub"},
		{name: "unknown nested field", from: reviews, to: reviews + ` "require_future_review": false,`, refusal: "classic branch protection has unrecognised field required_pull_request_reviews.require_future_review; use GitHub"},
		{name: "unknown check field", from: `"app_id": null`, to: `"app_id": null, "future": 1`, refusal: "unrecognised field required_status_checks.checks.future"},
		{name: "too few approvals", from: reviews, to: `"required_approving_review_count": 2,`, refusal: "not enough current-head approvals"},
		{name: "missing check", from: contexts, to: `"contexts": ["Build", "Security"],`, refusal: `required check "Security"`},
		{name: "unresolved thread", fixture: "review_activity", fixtureFrom: `"reviewThreads": { "totalCount": 0, "nodes": [] }`, fixtureTo: unresolved, refusal: "unresolved"},
		{name: "strict with behind head", fixture: "pr_view", fixtureFrom: `"CLEAN"`, fixtureTo: `"BEHIND"`, refusal: "MERGEABLE and CLEAN"},
		{name: "403", readError: "gh: Must have admin rights to Repository. (HTTP 403)", refusal: classicProtectionRefusal},
		{name: "404", readError: "gh: Branch not protected (HTTP 404)", refusal: classicProtectionRefusal},
		{name: "malformed body", body: `{"required_status_checks": [`, refusal: classicProtectionRefusal},
		{name: "missing approval count", from: reviews, to: "", refusal: classicProtectionRefusal},
		{name: "status checks without contexts or checks", body: `{"required_status_checks": {"strict": true}}`, refusal: classicProtectionRefusal},
		{name: "blank context", body: `{"required_status_checks": {"contexts": [" "]}}`, refusal: classicProtectionRefusal},
		{name: "invalid app id", from: `"app_id": null`, to: `"app_id": -2`, refusal: classicProtectionRefusal},
		{name: "rate-limit 403", readError: "gh: API rate limit exceeded (HTTP 403)", refusal: "cannot read classic branch protection", retryable: true},
		{name: "500", readError: "gh: server error (HTTP 500)", refusal: "cannot read classic branch protection", retryable: true},
		{name: "ruleset approvals above classic", rules: ruleset(`{"type":"pull_request","parameters":{"required_approving_review_count":2}}`), refusal: "not enough current-head approvals"},
		{name: "classic approvals above ruleset", rules: ruleset(`{"type":"pull_request","parameters":{"required_approving_review_count":1}}`), from: reviews, to: `"required_approving_review_count": 2,`, refusal: "not enough current-head approvals"},
		{name: "ruleset and classic checks green", rules: ruleset(`{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"Build"}]}}`), method: "merge"},
		{name: "ruleset check missing", rules: ruleset(`{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"Security"}]}}`), refusal: `required check "Security"`},
		{name: "classic check missing beside ruleset check", rules: ruleset(`{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"Build"}]}}`), from: contexts, to: `"contexts": ["Security"],`, refusal: `required check "Security"`},
		{name: "ruleset merge queue", rules: ruleset(`{"type":"merge_queue"}`), refusal: "merge queue"},
		{name: "ruleset unsupported rule", rules: ruleset(`{"type":"example_new_rule"}`), refusal: "unsupported base branch rule"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mutation [][]string
			protectionReads := 0
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				var fixture string
				switch {
				case args[0] == "pr":
					fixture = "pr_view"
				case slices.Contains(args, "query="+requiredChecksQuery), slices.Contains(args, "query="+mergeChecksQuery):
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
					if test.unprotected {
						return []byte(`{"protection":{"enabled":false}}`), nil
					}
					return []byte(`{"protection":{"enabled":true}}`), nil
				case slices.Equal(args, []string{"api", "--hostname", "github.com", "repos/acme/app/branches/trunk/protection"}):
					protectionReads++
					if test.unprotected {
						t.Fatal("read protection while it is disabled")
					}
					if test.readError != "" {
						return nil, errors.New(test.readError)
					}
					if test.body != "" {
						return []byte(test.body), nil
					}
					fixture = "branch_protection"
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
				body := string(data)
				switch fixture {
				case "branch_protection":
					if test.from != "" {
						if !strings.Contains(body, test.from) {
							t.Fatalf("fixture lacks %q", test.from)
						}
						body = strings.Replace(body, test.from, test.to, 1)
					}
				case "graphql_required_checks":
					if test.appSource {
						body = strings.Replace(body, `"checkSuite": {`, `"checkSuite": {"app": {"databaseId": 123}, `, 1)
					}
				}
				if fixture == test.fixture {
					body = strings.ReplaceAll(body, test.fixtureFrom, test.fixtureTo)
				}
				return []byte(body), nil
			}}
			target := MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: mergeFixtureHead, Approvers: []string{"rev"}, ClassicProtection: "evaluate"}
			preview, err := gh.MergePreview(t.Context(), target)
			if test.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), test.refusal) || errors.Is(err, ErrMergeRefused) == test.retryable || len(mutation) != 0 {
					t.Fatalf("refusal: %v, mutations: %q, want %q", err, mutation, test.refusal)
				}
				return
			}
			if err != nil || preview.Method != test.method {
				t.Fatalf("preview = %+v, %v", preview, err)
			}
			if out, err := gh.MergePR(t.Context(), target, preview); err != nil || !out.Merged || len(mutation) != 1 || !slices.Contains(mutation[0], "merge_method="+test.method) {
				t.Fatalf("merge = %+v, %v, mutations = %q", out, err, mutation)
			}
			if test.unprotected != (protectionReads == 0) {
				t.Fatalf("protection reads = %d", protectionReads)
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

func TestAutomatedPutMergeClassificationAndHost(t *testing.T) {
	for _, test := range []struct {
		name, body, message string
		unknown, merged     bool
	}{
		{name: "403 permission", message: "forbidden (HTTP 403)"},
		{name: "405", message: "refused (HTTP 405)"},
		{name: "409", message: "head changed (HTTP 409)"},
		{name: "422", message: "validation (HTTP 422)"},
		{name: "rate limited 403", message: "API rate limit exceeded (HTTP 403)", unknown: true},
		{name: "secondary limit", message: "secondary rate limit (HTTP 403)", unknown: true},
		{name: "429", message: "too many requests (HTTP 429)", unknown: true},
		{name: "500", message: "failed (HTTP 500)", unknown: true},
		{name: "timeout", message: "context deadline exceeded", unknown: true},
		{name: "malformed", body: `{}`, unknown: true},
		{name: "missing sha", body: `{"merged":true}`, unknown: true},
		{name: "invalid sha", body: `{"merged":true,"sha":"example-sha"}`, unknown: true},
		{name: "success", body: `{"merged":true,"sha":"` + mergeFixtureHead + `"}`, merged: true},
		{name: "refused body", body: `{"merged":false,"message":"refused"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			g := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				calls++
				if !slices.Equal(args, []string{"api", "--hostname", "git.example.com", "-X", "PUT", "repos/acme/app/pulls/7/merge", "-f", "sha=" + mergeFixtureHead, "-f", "merge_method=squash"}) {
					t.Fatal(args)
				}
				if test.message != "" {
					return nil, errors.New(test.message)
				}
				return []byte(test.body), nil
			}}
			out, err := g.PutMerge(t.Context(), MergeTarget{Host: "git.example.com", Repo: "acme/app", Number: 7, Head: mergeFixtureHead}, "squash")
			if err != nil || out.Unknown != test.unknown || out.Merged != test.merged || calls != 1 {
				t.Fatal(out, err, calls)
			}
		})
	}
}
func TestAutomatedPutMergeValidatesBeforeWrite(t *testing.T) {
	for _, mode := range []string{"host", "repo", "head", "number", "method"} {
		t.Run(mode, func(t *testing.T) {
			target := MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: mergeFixtureHead}
			method := "merge"
			switch mode {
			case "host":
				target.Host = "bad/host"
			case "repo":
				target.Repo = "bad"
			case "head":
				target.Head = "short"
			case "number":
				target.Number = 0
			case "method":
				method = "bad"
			}
			g := GH{Run: func(context.Context, ...string) ([]byte, error) { t.Fatal("unexpected PUT"); return nil, nil }}
			if _, err := g.PutMerge(t.Context(), target, method); err == nil {
				t.Fatal("invalid target accepted")
			}
		})
	}
}
func TestMergeHostUsesConfiguredGHES(t *testing.T) {
	t.Setenv("GH_HOST", "git.example.com")
	if MergeHost() != "git.example.com" {
		t.Fatal(MergeHost())
	}
	t.Setenv("GH_HOST", "")
	if MergeHost() != "github.com" {
		t.Fatal(MergeHost())
	}
}

func TestAutoMergePreviewStrictReads(t *testing.T) {
	for _, mode := range []string{"100 reviews", "checks unavailable"} {
		t.Run(mode, func(t *testing.T) {
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				fixture := ""
				switch {
				case args[0] == "pr":
					fixture = "pr_view"
				case slices.Contains(args, "query="+requiredChecksQuery):
					return nil, errors.New("unavailable")
				case slices.Contains(args, "graphql"):
					fixture = "graphql_merge_flags"
				case slices.Contains(args, "repos/acme/app/rules/branches/trunk"):
					fixture = "rules_branches"
				case slices.Contains(args, "repos/acme/app/branches/trunk"):
					fixture = "branches"
				default:
					t.Fatalf("unexpected call %q", args)
				}
				data, err := os.ReadFile(filepath.Join("testdata", "merge", fixture+".json"))
				if err != nil {
					t.Fatal(err)
				}
				if fixture == "pr_view" && mode == "100 reviews" {
					var pr map[string]json.RawMessage
					if err := json.Unmarshal(data, &pr); err != nil {
						t.Fatal(err)
					}
					pr["reviews"] = json.RawMessage("[" + strings.TrimSuffix(strings.Repeat(`{},`, 100), ",") + "]")
					data, err = json.Marshal(pr)
				}
				return data, err
			}}
			_, err := gh.MergePreview(t.Context(), MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: mergeFixtureHead, RequireChecksRead: true})
			if err == nil || errors.Is(err, ErrMergeRefused) != (mode == "100 reviews") {
				t.Fatal("wrong failure classification", err)
			}
		})
	}
}

func TestAutoMergePreviewReviewDecision(t *testing.T) {
	for _, tc := range []struct {
		name, snapshot, activity string
		allowed, refused         bool
	}{
		{"approved", `"APPROVED"`, `"APPROVED"`, true, false},
		{"explicit empty", `""`, `""`, true, false},
		{"review required", `"REVIEW_REQUIRED"`, `"REVIEW_REQUIRED"`, false, true},
		{"changes requested", `"CHANGES_REQUESTED"`, `"CHANGES_REQUESTED"`, false, true},
		{"unknown decision", `"FUTURE"`, `"FUTURE"`, false, true},
		{"missing snapshot", "", `"APPROVED"`, false, false},
		{"null snapshot", `null`, `"APPROVED"`, false, false},
		{"missing activity", `"APPROVED"`, "", false, false},
		{"null activity disagrees", `"APPROVED"`, `null`, false, false},
		{"activity requires review", `"APPROVED"`, `"REVIEW_REQUIRED"`, false, false},
		{"snapshot requires review", `"REVIEW_REQUIRED"`, `"APPROVED"`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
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
				data, err := os.ReadFile(filepath.Join("testdata", "merge", fixture+".json"))
				if err != nil {
					t.Fatal(err)
				}
				if fixture == "pr_view" || fixture == "review_activity" {
					var body map[string]any
					if err := json.Unmarshal(data, &body); err != nil {
						t.Fatal(err)
					}
					pr := body
					decision := tc.snapshot
					if fixture == "review_activity" {
						pr = body["data"].(map[string]any)["repository"].(map[string]any)["pullRequest"].(map[string]any)
						decision = tc.activity
					}
					delete(pr, "reviewDecision")
					if decision != "" {
						pr["reviewDecision"] = json.RawMessage(decision)
					}
					return json.Marshal(body)
				}
				return data, nil
			}}
			_, err := g.MergePreview(t.Context(), MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: mergeFixtureHead, RequireChecksRead: true})
			if (err == nil) != tc.allowed || errors.Is(err, ErrMergeRefused) != tc.refused {
				t.Fatal("incorrect review decision outcome", err)
			}
		})
	}
}
