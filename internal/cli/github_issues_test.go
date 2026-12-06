package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

const issuesJSON = `[
 {"number":1,"title":"Import","body":null,"created_at":"2026-11-25T09:00:00Z","assignees":[]},
 {"number":2,"title":"Export","body":"Metronome: MET-17\nExport records.\n## Acceptance criteria\n- CSV\n  with headers","created_at":"2026-11-26T09:00:00Z","assignees":[{"login":"rev"}],"labels":[{"name":"tier:0"}]},
 {"number":3,"title":"PR","pull_request":{"url":"https://example.com/pr/3"}}
]`

const projectJSON = `{"data":{"repositoryOwner":{"projectV2":{"field":{"__typename":"ProjectV2Field","dataType":"NUMBER"},"items":{"pageInfo":{"hasNextPage":false},"nodes":[{"content":{"__typename":"Issue","number":2,"repository":{"nameWithOwner":"acme/app"}},"fieldValueByName":{"__typename":"ProjectV2ItemFieldNumberValue","number":1}}]}}}}}`

const linkedJSON = `{"data":{"repository":{"issues":{"pageInfo":{"hasNextPage":false},"nodes":[{"number":2,"closedByPullRequestsReferences":{"totalCount":1,"nodes":[{"number":12,"repository":{"nameWithOwner":"acme/app"}}]}}]}}}}`

const planIssueDetails = "Exports have two problems:\n\n- Rows lack headers.\n- Dates are ambiguous.\n\n## Proposal\nUse ISO dates and include headers.\n\n```json\n{\"date\":\"2026-01-01\"}\n```"
const planIssueBody = planIssueDetails + "\n\n## Acceptance criteria\n- CSV has headers\n- Dates use ISO format"
const noLinkedIssues = `{"data":{"repository":{"issues":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}`

func runGitHubIssues(t *testing.T, issues []map[string]any, links string, flags ...string) (string, string, int) {
	t.Helper()
	data, err := json.Marshal(issues)
	if err != nil {
		t.Fatal(err)
	}
	gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		switch args[1] {
		case "graphql":
			return []byte(links), nil
		case "--paginate":
			if strings.Contains(args[len(args)-1], "/comments") {
				t.Fatalf("default intake requested comments: %q", args)
			}
			return data, nil
		default:
			t.Fatalf("unexpected gh args: %q", args)
			return nil, nil
		}
	}}
	var out, stderr bytes.Buffer
	args := append([]string{"github", "issues", "--repo", "acme/app", "--owner", "pat"}, flags...)
	code := cli.RunWithDeps(t.Context(), args, &out, &stderr, cli.Deps{Issues: gh})
	return out.String(), stderr.String(), code
}

func goldenGitHubIssues() []map[string]any {
	return []map[string]any{
		{"number": 1, "title": "Import", "comments": 2},
		{"number": 2, "title": "Export", "body": "Metronome: ACME-2\nPR: acme/app#13\n\n" + planIssueBody,
			"assignees": []map[string]string{{"login": "rev"}}, "labels": []map[string]string{{"name": "tier:0"}, {"name": "metronome:claimed:example"}}},
		{"number": 3, "title": "Report", "body": "After: #2\n\nSummarize exports."},
	}
}

func TestGitHubIssuesDefaultOutputGolden(t *testing.T) {
	out, stderr, code := runGitHubIssues(t, goldenGitHubIssues(), linkedJSON)
	if code != 0 || stderr != "" {
		t.Fatal(code, stderr)
	}
	const path = "testdata/github_issues_default.golden.json"
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if out != string(want) {
		t.Fatalf("default output changed:\n%s\nwant:\n%s", out, want)
	}
}

func TestGitHubIssuesPlan(t *testing.T) {
	issues := goldenGitHubIssues()
	out, stderr, code := runGitHubIssues(t, issues, linkedJSON, "--plan")
	if code != 0 || stderr != "" {
		t.Fatal(code, stderr)
	}
	var planned api.BacklogRequest
	decoder := json.NewDecoder(strings.NewReader(out))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&planned); err != nil || len(planned.Items) != len(issues) {
		t.Fatal(out, err)
	}
	var raw struct{ Items []map[string]json.RawMessage }
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile("testdata/github_issues_default.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var authored api.BacklogRequest
	if err := json.Unmarshal(golden, &authored); err != nil {
		t.Fatal(err)
	}
	for index, item := range planned.Items {
		if _, ok := raw.Items[index]["slices"]; ok {
			t.Fatal("unexpected slices", out)
		}
		want := authored.Items[index]
		if criteria := want.Slices[0].Criteria; len(criteria) > 0 {
			want.Criteria = criteria
		} else if _, ok := raw.Items[index]["criteria"]; ok {
			t.Fatal("unexpected empty criteria key", out)
		}
		want.Slices = nil
		if !reflect.DeepEqual(item, want) {
			t.Fatalf("plan item = %+v, want %+v", item, want)
		}
	}
}

func TestGitHubIssuesPlanTooManyCriteria(t *testing.T) {
	issues := []map[string]any{
		{"number": 1, "title": "Import"},
		{"number": 2, "title": "Export", "body": "## Acceptance criteria\n" + strings.Repeat("- CSV\n", 51)},
	}
	out, stderr, code := runGitHubIssues(t, issues, noLinkedIssues, "--plan")
	if code != 1 || out != "" || !strings.Contains(stderr, "acme/app#2 has 51 acceptance criteria; --plan allows at most 50") {
		t.Fatal(code, out, stderr)
	}
	out, stderr, code = runGitHubIssues(t, issues, noLinkedIssues)
	var req api.BacklogRequest
	if err := json.Unmarshal([]byte(out), &req); code != 0 || err != nil || len(req.Items) != 2 || len(req.Items[1].Slices) != 1 || len(req.Items[1].Slices[0].Criteria) != 51 {
		t.Fatal(code, stderr, out, err)
	}
}

func (e *env) intakeGitHubIssues(number int, body, links string, flags ...string) string {
	e.t.Helper()
	out, stderr, code := runGitHubIssues(e.t, []map[string]any{{"number": number, "title": "Export", "body": body}}, links, flags...)
	if code != 0 || stderr != "" {
		e.t.Fatal(code, stderr)
	}
	path := filepath.Join(e.dir, "github-issues.json")
	if err := os.WriteFile(path, []byte(out), 0o600); err != nil {
		e.t.Fatal(err)
	}
	return e.ok("pat", "intake", "--workstream", "default", "--", "cat", path)
}

func TestGitHubIssuesPlanIntakeAndPlanningBrief(t *testing.T) {
	e := newEnv(t)
	e.intakeGitHubIssues(2, planIssueBody, noLinkedIssues, "--plan")
	args := []string{"--request-id", "planning-brief", "next", "--stage", "plan", "--runner", "laptop"}
	brief := decodeBrief(t, e.ok("planner", append(args, "--json")...))
	if brief["claim"]["item_id"] != "I1" || brief["item"]["details"] != planIssueDetails || !reflect.DeepEqual(brief["item"]["criteria"], []any{"CSV has headers", "Dates use ISO format"}) {
		t.Fatal(brief)
	}
	text := e.ok("planner", args...)
	for _, want := range []string{"claimed item I1 for planning", "details:\n> Exports have two problems:", "> - Rows lack headers.", "> - Dates are ambiguous.", "> Use ISO dates and include headers.", "> ```json\n> {\"date\":\"2026-01-01\"}\n> ```", "criteria:\n> CSV has headers\n> Dates use ISO format"} {
		if !strings.Contains(text, want) {
			t.Fatal(want, text)
		}
	}
}

func TestGitHubIssuesPlanKeepsAuthoredSlice(t *testing.T) {
	e := newEnv(t)
	e.intakeGitHubIssues(2, planIssueBody, noLinkedIssues)
	before := e.board().Items[0]
	if before.Status != flow.ItemReady || len(before.PlannedSlices) != 1 || !reflect.DeepEqual(before.PlannedSlices[0].Criteria, []string{"CSV has headers", "Dates use ISO format"}) {
		t.Fatal(before)
	}
	result := e.intakeGitHubIssues(2, "Include stable identifiers.\n\n## Acceptance criteria\n- CSV has IDs", noLinkedIssues, "--plan")
	after := e.board().Items[0]
	if after.ID != before.ID || after.Status != flow.ItemReady || after.Details != "Include stable identifiers." || !reflect.DeepEqual(after.Criteria, []string{"CSV has IDs"}) || !reflect.DeepEqual(after.PlannedSlices, before.PlannedSlices) {
		t.Fatal(before, after)
	}
	if !strings.Contains(result, "item_updated") || !strings.Contains(result, "source changed value, tier or slices") {
		t.Fatal(result)
	}
}

func TestGitHubIssuesPrintsAfterAndDependencyNotes(t *testing.T) {
	gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if args[1] == "graphql" {
			return []byte(linkedJSON), nil
		}
		return []byte(`[{"number":1,"title":"Adoption","body":"After: #2\nAfter: #9\nAfter: example/lib#4"},{"number":2,"title":"Library","body":"Metronome: ACME-2"}]`), nil
	}}
	var out, stderr bytes.Buffer
	code := cli.RunWithDeps(t.Context(), []string{"github", "issues", "--repo", "acme/app", "--owner", "pat"}, &out, &stderr, cli.Deps{Issues: gh})
	var req api.IntakeRequest
	if err := json.Unmarshal(out.Bytes(), &req); code != 0 || err != nil || req.Items == nil || len(*req.Items) != 2 || !reflect.DeepEqual((*req.Items)[0].After, []string{"ACME-2", "acme/app#9"}) || !strings.Contains(stderr.String(), "acme/app#1: After: example/lib#4 is not an open labelled issue here; not carried") {
		t.Fatal(code, out.String(), stderr.String(), err)
	}
}

func TestGitHubIssuesIntakeSkipsForeignClaim(t *testing.T) {
	e := newEnv(t)
	gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if args[1] == "graphql" {
			return []byte(linkedJSON), nil
		}
		if len(args) != 3 || args[0] != "api" || args[1] != "--paginate" {
			t.Fatal(args)
		}
		return []byte(`[{"number":7,"title":"Export","labels":[{"name":"metronome:claimed:laptop-b"}]}]`), nil
	}}
	var out, notes bytes.Buffer
	args := []string{"github", "issues", "--repo", "acme/app", "--owner", "pat", "--instance", "laptop-a"}
	if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{Issues: gh}); code != 0 {
		t.Fatal(code, notes.String())
	}
	if result := e.ok("pat", "intake", "--workstream", "default", "--", "echo", out.String()); !strings.Contains(result, "claimed by laptop-b") || len(e.board().Items) != 0 {
		t.Fatal(result)
	}
	if code := cli.RunWithDeps(t.Context(), append(args, "--instance", "Bad"), &out, &notes, cli.Deps{Issues: gh}); code != 2 {
		t.Fatal(code, notes.String())
	}
}

func TestGitHubIssuesPublisherAssignee(t *testing.T) {
	for _, test := range []struct {
		name      string
		flags     []string
		loginErr  error
		wantCalls int
		wantCode  int
		want      string
	}{
		{"signed-in login", []string{"--instance", "laptop-a"}, nil, 1, 0, "pat"},
		{"login unavailable", []string{"--instance", "laptop-a"}, errors.New("login unavailable"), 1, 1, "give --assignee LOGIN"},
		{"explicit", []string{"--instance", "laptop-a", "--assignee", "bot"}, nil, 0, 0, "pat"},
		{"missing instance", []string{"--assignee", "bot"}, nil, 0, 2, "--assignee requires --instance"},
		{"empty assignee", []string{"--instance", "laptop-a", "--assignee", ""}, nil, 0, 2, "--assignee must be nonempty"},
		{"foreign marker", []string{"--instance", "hosted"}, nil, 0, 0, "bot"},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				switch args[1] {
				case "user":
					calls++
					return []byte("bot\n"), test.loginErr
				case "graphql":
					return []byte(linkedJSON), nil
				case "--paginate":
					return []byte(`[{"number":1,"title":"Export","assignees":[{"login":"bot"}],"labels":[{"name":"metronome:claimed:laptop-a"}]},{"number":2,"title":"Import","assignees":[{"login":"bot"}],"labels":[{"name":"metronome:claimed:laptop-a"}]}]`), nil
				default:
					t.Fatalf("unexpected gh args: %q", args)
					return nil, nil
				}
			}}
			var out, notes bytes.Buffer
			args := append([]string{"github", "issues", "--repo", "acme/app", "--owner", "pat"}, test.flags...)
			if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{Issues: gh}); code != test.wantCode || calls != test.wantCalls {
				t.Fatal(code, calls, out.String(), notes.String())
			}
			if test.wantCode != 0 {
				if out.Len() != 0 || !strings.Contains(notes.String(), test.want) {
					t.Fatal(out.String(), notes.String())
				}
				return
			}
			var req api.BacklogRequest
			if err := json.Unmarshal(out.Bytes(), &req); err != nil || len(req.Items) != 2 {
				t.Fatal(out.String(), err)
			}
			for _, item := range req.Items {
				if item.Owner != test.want || item.OwnerDefaulted != (test.want == "pat") {
					t.Fatal(item)
				}
			}
		})
	}
}

func TestGitHubIssuesPrintsABacklogForIntake(t *testing.T) {
	e := newEnv(t)
	var calls [][]string
	gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, args)
		if args[1] == "graphql" {
			if strings.Contains(args[4], "closedByPullRequestsReferences") {
				return []byte(linkedJSON), nil
			}
			return []byte(projectJSON), nil
		}
		return []byte(issuesJSON), nil
	}}
	var out, stderr bytes.Buffer
	code := cli.RunWithDeps(context.Background(), []string{"github", "issues", "--repo", "acme/app", "--project", "acme/3", "--rank-field", "Rank", "--owner", "pat"}, &out, &stderr, cli.Deps{HTTP: e.http, Issues: gh})
	if code != 0 || stderr.Len() != 0 {
		t.Fatal(code, stderr.String())
	}
	var req api.IntakeRequest
	dec := json.NewDecoder(bytes.NewReader(out.Bytes()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Items == nil || len(*req.Items) != 2 {
		t.Fatal(out.String(), err)
	}
	items := *req.Items
	if items[0].Details != "Export records." || items[1].Details != "" {
		t.Fatalf("unexpected issue details: %q, %q", items[0].Details, items[1].Details)
	}
	if items[0].Ref != "MET-17" || items[1].Ref != "acme/app#1" || items[0].Owner != "rev" || items[1].Owner != "pat" || items[0].PredictedTier == nil || *items[0].PredictedTier != 0 || !reflect.DeepEqual(items[0].Slices[0].Criteria, []string{"CSV with headers"}) {
		t.Fatal(items)
	}
	if len(calls) != 3 || !reflect.DeepEqual(calls[0], []string{"api", "--paginate", "repos/acme/app/issues?direction=asc&labels=metronome&per_page=100&sort=created&state=open"}) || len(calls[2]) != 11 || !reflect.DeepEqual(calls[2][:4], []string{"api", "graphql", "--paginate", "-f"}) || !strings.HasPrefix(calls[2][4], "query=") || !reflect.DeepEqual(calls[2][5:], []string{"-f", "owner=acme", "-F", "number=3", "-f", "field=Rank"}) || !reflect.DeepEqual(items[0].PRs, []string{"acme/app#12"}) {
		t.Fatal(calls)
	}
	file := filepath.Join(e.dir, "issues.json")
	if err := os.WriteFile(file, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"intake", "--workstream", "default", "--", "cat", file}
	if result := e.ok("pat", args...); strings.Count(result, "item_added") != 2 {
		t.Fatal(result)
	}
	if result := e.ok("pat", args...); !strings.Contains(result, "no change") {
		t.Fatal(result)
	}
	board := e.board()
	if len(board.Items) != 2 || board.Items[0].Ref != "MET-17" || board.Items[0].Details != "Export records." || board.Items[1].Ref != "acme/app#1" {
		t.Fatal(board.Items)
	}
}

func TestGitHubIssuesWithoutProjectAndFailures(t *testing.T) {
	for _, test := range []struct {
		name, data, owner, message string
		failure                    bool
		want                       []string
	}{
		{"oldest", issuesJSON, "pat", "", false, []string{"acme/app#1", "MET-17"}},
		{"empty", `[]`, "", "", false, []string{}},
		{"no owner", issuesJSON, "", "has no assignee", false, nil},
		{"gh fails", "", "", "gh failed", true, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				calls++
				if args[1] == "graphql" {
					return []byte(linkedJSON), nil
				}
				if args[1] != "--paginate" {
					t.Fatal(args)
				}
				if test.failure {
					return nil, errors.New("gh failed")
				}
				return []byte(test.data), nil
			}}
			var out, stderr bytes.Buffer
			code := cli.RunWithDeps(context.Background(), []string{"github", "issues", "--repo", "acme/app", "--owner", test.owner}, &out, &stderr, cli.Deps{Issues: gh})
			if (test.failure && calls != 1) || (!test.failure && calls != 2) {
				t.Fatal(calls)
			}
			if test.message != "" {
				if code != 1 || out.Len() != 0 || !strings.Contains(stderr.String(), test.message) {
					t.Fatal(code, out.String(), stderr.String())
				}
				return
			}
			var req api.IntakeRequest
			if err := json.Unmarshal(out.Bytes(), &req); code != 0 || err != nil || req.Items == nil {
				t.Fatal(code, out.String(), stderr.String(), err)
			}
			refs := []string{}
			for _, item := range *req.Items {
				refs = append(refs, item.Ref)
			}
			if !reflect.DeepEqual(refs, test.want) {
				t.Fatal(refs)
			}
		})
	}
}

func TestGitHubIssuesUsage(t *testing.T) {
	for _, args := range [][]string{
		{}, {"--repo", "acme"}, {"--repo", "acme/app/x"}, {"--repo", "acme/app", "--project", "acme"}, {"--repo", "acme/app", "--project", "acme/0"}, {"--repo", "acme/app", "--rank-field", "Rank"}, {"--repo", "acme/app", "--label", ""}, {"--repo", "acme/app", "--label", "a,b"}, {"--repo", "acme/app", "extra"},
	} {
		var out, stderr bytes.Buffer
		gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
			t.Fatalf("unexpected gh call: %v", args)
			return nil, nil
		}}
		code := cli.RunWithDeps(context.Background(), append([]string{"github", "issues"}, args...), &out, &stderr, cli.Deps{Issues: gh})
		if code != 2 || out.Len() != 0 {
			t.Fatal(args, code, out.String(), stderr.String())
		}
	}
	var out, stderr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"help"}, &out, &stderr); code != 0 || !strings.Contains(out.String()+stderr.String(), "[--instance NAME [--assignee LOGIN]] [--plan]") {
		t.Fatal(code, out.String(), stderr.String())
	}
}

func TestGitHubIssuesRunsGHFromPath(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$2\" in\n  graphql) if [ \"${11}\" = field=Rank ]; then printf '%s\\n' '" + projectJSON + "'; else printf '%s\\n' '" + linkedJSON + "'; fi;;\n  --paginate) printf '%s\\n' '" + issuesJSON + "';;\n  *) exit 1;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out, stderr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"github", "issues", "--repo", "acme/app", "--project", "acme/3", "--owner", "pat"}, &out, &stderr); code != 0 || !strings.Contains(out.String(), "MET-17") {
		t.Fatal(code, out.String(), stderr.String())
	}
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\necho 'permission denied' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	stderr.Reset()
	if code := cli.Run(context.Background(), []string{"github", "issues", "--repo", "acme/app", "--owner", "pat"}, &out, &stderr); code != 1 || out.Len() != 0 || !strings.Contains(stderr.String(), "permission denied") {
		t.Fatal(code, out.String(), stderr.String())
	}
}

func TestGitHubIssuesCommentIdentity(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		flags                  []string
		author, instance, want string
		users                  int
		fail                   bool
	}{
		{"default ignores comments", nil, "other", "a", "", 0, false},
		{"foreign", []string{"--claim-comments", "--instance=b"}, "pat", "a", "a", 0, false},
		{"assignee", []string{"--claim-comments", "--instance=a", "--assignee=PAT"}, "pat", "a", "", 0, false},
		{"explicit login wins", []string{"--claim-comments", "--instance=a", "--assignee=other", "--claim-login=PAT"}, "pat", "a", "", 0, false},
		{"explicit login only", []string{"--claim-comments", "--instance=a", "--claim-login=PAT"}, "pat", "a", "", 0, false},
		{"different author", []string{"--claim-comments", "--instance=a", "--assignee=other"}, "pat", "a", "a@pat", 0, false},
		{"automatic login", []string{"--claim-comments", "--instance=a"}, "PAT", "a", "", 1, false},
		{"login failure", []string{"--claim-comments", "--instance=a"}, "PAT", "a", "", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			users, reads := 0, 0
			gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				switch {
				case args[1] == "user":
					users++
					if tc.users == 0 {
						t.Fatal("unexpected api user")
					}
					if tc.fail {
						return nil, errors.New("no user")
					}
					return []byte("pat"), nil
				case args[1] == "graphql":
					return []byte(noLinkedIssues), nil
				case strings.Contains(args[len(args)-1], "/comments?"):
					reads++
					return []byte(fmt.Sprintf(`[{"body":"/metronome claim %s","user":{"login":%q}}]`, tc.instance, tc.author)), nil
				default:
					return []byte(`[{"number":1,"title":"Example","comments":1},{"number":2,"title":"Another example","comments":1}]`), nil
				}
			}}
			var out, notes bytes.Buffer
			args := append([]string{"github", "issues", "--repo=acme/app", "--owner=pat"}, tc.flags...)
			code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{Issues: gh})
			wantReads := 0
			if len(tc.flags) > 0 {
				wantReads = 2
				if tc.fail {
					wantReads = 1
				}
			}
			if users != tc.users || reads != wantReads {
				t.Fatal(users, reads)
			}
			if tc.fail {
				if code != 1 || out.Len() != 0 {
					t.Fatal(code, out.String(), notes.String())
				}
				return
			}
			var req api.BacklogRequest
			if err := json.Unmarshal(out.Bytes(), &req); code != 0 || err != nil || len(req.Items) != 2 {
				t.Fatal(code, out.String(), notes.String(), err)
			}
			for _, item := range req.Items {
				if item.ClaimedBy != tc.want {
					t.Fatal(item)
				}
			}
		})
	}
}

func TestGitHubCommentReadFailureAndCounts(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		count      int
		fail       bool
	}{
		{"no comments", "", 0, false},
		{"released claim", `[{"body":"/metronome unclaim a","user":{"login":"pat"}}]`, 1, false},
		{"missing author", `[{"body":"/metronome claim a"}]`, 1, true},
		{"null later page", `[]null`, 1, true},
		{"failed read", "", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				if args[1] == "user" {
					t.Fatal("released claims must not resolve login")
				}
				if args[1] == "graphql" {
					return []byte(noLinkedIssues), nil
				}
				if strings.Contains(args[len(args)-1], "/comments?") {
					reads++
					if tc.data == "" {
						return nil, errors.New("comments unavailable")
					}
					return []byte(tc.data), nil
				}
				return []byte(fmt.Sprintf(`[{"number":1,"title":"Example","comments":%d}]`, tc.count)), nil
			}}
			var out, notes bytes.Buffer
			code := cli.RunWithDeps(t.Context(), []string{"github", "issues", "--repo=acme/app", "--owner=pat", "--instance=a", "--claim-comments"}, &out, &notes, cli.Deps{Issues: gh})
			if tc.fail && (code != 1 || out.Len() != 0) || !tc.fail && code != 0 || reads != tc.count {
				t.Fatal(code, reads, out.String(), notes.String())
			}
		})
	}
}

func TestGitHubIssuesCombinesLabelAndCommentClaims(t *testing.T) {
	gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		switch {
		case args[1] == "graphql":
			return []byte(noLinkedIssues), nil
		case strings.Contains(args[len(args)-1], "/comments?"):
			return []byte(`[{"body":"/metronome claim b","user":{"login":"other"}},{"body":"/metronome claim a","user":{"login":"PAT"}},{"body":"/metronome claim a","user":{"login":"Other"}}]`), nil
		case args[1] == "--paginate":
			return []byte(`[{"number":1,"title":"Example","comments":3,"labels":[{"name":"metronome:claimed:b"}],"assignees":[{"login":"human"}]}]`), nil
		default:
			t.Fatalf("unexpected gh request: %q", args)
			return nil, nil
		}
	}}
	var out, notes bytes.Buffer
	code := cli.RunWithDeps(t.Context(), []string{"github", "issues", "--repo=acme/app", "--owner=pat", "--instance=a", "--assignee=pat", "--claim-comments"}, &out, &notes, cli.Deps{Issues: gh})
	var req api.BacklogRequest
	if err := json.Unmarshal(out.Bytes(), &req); code != 0 || err != nil || len(req.Items) != 1 || req.Items[0].ClaimedBy != "a@Other,b" || req.Items[0].Owner != "human" || req.Items[0].OwnerDefaulted {
		t.Fatal(code, out.String(), notes.String(), err)
	}
}
