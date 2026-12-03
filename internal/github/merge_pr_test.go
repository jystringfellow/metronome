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
	for _, test := range []struct {
		name, fixture, from, to, method, refusal string
		readError, noNamedApprovers, fallback    bool
	}{
		{name: "ready despite optional failure", method: "merge"},
		{name: "optional failure counts in fallback", fallback: true, refusal: "no longer ready: checks failed"},
		{name: "any approver at head", noNamedApprovers: true, method: "merge"},
		{name: "no approval without named approvers", noNamedApprovers: true, fixture: "pr_view", from: `"APPROVED"`, to: `"COMMENTED"`, refusal: "no approving review"},
		{name: "reviewer outside named approvers", fixture: "pr_view", from: `"login": "rev"`, to: `"login": "other"`, refusal: "no approving review"},
		{name: "head changed", fixture: "pr_view", from: mergeFixtureHead, to: strings.Repeat("1", 40), refusal: "differs"},
		{name: "failed checks", fixture: "graphql_required_checks", from: `"SUCCESS"`, to: `"FAILURE"`, refusal: "checks failed"},
		{name: "pending checks", fixture: "graphql_required_checks", from: `"status": "COMPLETED", "conclusion": "SUCCESS"`, to: `"status": "IN_PROGRESS", "conclusion": null`, refusal: "not green"},
		{name: "no review at head", fixture: "pr_view", from: `{"oid": "` + mergeFixtureHead, to: `{"oid": "` + strings.Repeat("1", 40), refusal: "no approving review"},
		{name: "unknown mergeability", fixture: "pr_view", from: `"MERGEABLE"`, to: `"UNKNOWN"`, refusal: "still computing mergeability"},
		{name: "blocked", fixture: "pr_view", from: `"UNSTABLE"`, to: `"BLOCKED"`, refusal: "blocks the merge"},
		{name: "queue", fixture: "rules_branches", from: "[[]]", to: `[[{"type":"creation"}],[{"type":"merge_queue"}]]`, refusal: "merge queue"},
		{name: "classic protection", fixture: "branches", from: "false", to: "true", refusal: "classic branch protection"},
		{name: "missing classic protection", fixture: "branches", from: `"enabled":false`, to: `"other":false`, refusal: "unknown merge queue status"},
		{name: "unreadable classic protection", fixture: "branches", readError: true, refusal: "unknown merge queue status"},
		{name: "method intersection", fixture: "rules_branches", from: "[[]]", to: `[[{"type":"pull_request","parameters":{"allowed_merge_methods":["merge","squash"]}},{"type":"pull_request","parameters":{"allowed_merge_methods":["squash","rebase"]}}]]`, method: "squash"},
		{name: "omitted methods", fixture: "rules_branches", from: "[[]]", to: `[[{"type":"pull_request","parameters":{"required_approving_review_count":1}}]]`, method: "merge"},
		{name: "null methods", fixture: "rules_branches", from: "[[]]", to: `[[{"type":"pull_request","parameters":{"allowed_merge_methods":null}},{"type":"pull_request","parameters":{"allowed_merge_methods":["squash"]}}]]`, method: "squash"},
		{name: "empty methods", fixture: "rules_branches", from: "[[]]", to: `[[{"type":"pull_request","parameters":{"allowed_merge_methods":[]}}]]`, refusal: "no merge method"},
		{name: "disjoint methods", fixture: "rules_branches", from: "[[]]", to: `[[{"type":"pull_request","parameters":{"allowed_merge_methods":["merge"]}},{"type":"pull_request","parameters":{"allowed_merge_methods":["squash"]}}]]`, refusal: "no merge method"},
		{name: "repo disallows method", fixture: "graphql_merge_flags", from: `"mergeCommitAllowed":true`, to: `"mergeCommitAllowed":false`, method: "squash"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mutation [][]string
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				var fixture string
				switch {
				case args[0] == "pr":
					fixture = "pr_view"
				case slices.Contains(args, "query="+requiredChecksQuery):
					want := []string{"api", "graphql", "--hostname", "github.com", "--paginate", "-f", "query=" + requiredChecksQuery, "-f", "owner=acme", "-f", "name=app", "-F", "number=7"}
					if !slices.Equal(args, want) {
						t.Fatalf("required-check args: %q", args)
					}
					if test.fallback {
						return []byte(`{"errors":[{"message":"unavailable"}]}`), nil
					}
					fixture = "graphql_required_checks"
				case slices.Contains(args, "graphql"):
					fixture = "graphql_merge_flags"
				case slices.Contains(args, "repos/acme/app/rules/branches/trunk"):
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
				if fixture == test.fixture {
					if test.readError {
						return nil, errors.New("read failed")
					}
					data = []byte(strings.ReplaceAll(string(data), test.from, test.to))
				}
				return data, nil
			}}
			target := MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: mergeFixtureHead, Approvers: []string{"rev"}}
			if test.noNamedApprovers {
				target.Approvers = nil
			}
			preview, err := gh.MergePreview(t.Context(), target)
			if test.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), test.refusal) || len(mutation) != 0 {
					t.Fatalf("refusal: %v, mutations: %q, want %q", err, mutation, test.refusal)
				}
				return
			}
			if err != nil || preview.Method != test.method || preview.Base != "trunk" || preview.Head != target.Head || preview.Title != "Export records" {
				t.Fatalf("preview = %+v, %v", preview, err)
			}
			out, err := gh.MergePR(t.Context(), target, preview.Method)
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
			out, err := gh.MergePR(t.Context(), MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: mergeFixtureHead}, "merge")
			if err != nil || out.Merged || out.Unknown != test.unknown {
				t.Fatalf("merge = %+v, %v", out, err)
			}
		})
	}
}
