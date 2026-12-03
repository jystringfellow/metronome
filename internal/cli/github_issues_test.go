package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/github"
)

const issuesJSON = `[
 {"number":1,"title":"Import","body":null,"created_at":"2026-11-25T09:00:00Z","assignees":[]},
 {"number":2,"title":"Export","body":"Metronome: MET-17\nExport records.\n## Acceptance criteria\n- CSV\n  with headers","created_at":"2026-11-26T09:00:00Z","assignees":[{"login":"rev"}],"labels":[{"name":"tier:0"}]},
 {"number":3,"title":"PR","pull_request":{"url":"https://example.com/pr/3"}}
]`

const projectJSON = `{"data":{"repositoryOwner":{"projectV2":{"field":{"__typename":"ProjectV2Field","dataType":"NUMBER"},"items":{"pageInfo":{"hasNextPage":false},"nodes":[{"content":{"__typename":"Issue","number":2,"repository":{"nameWithOwner":"acme/app"}},"fieldValueByName":{"__typename":"ProjectV2ItemFieldNumberValue","number":1}}]}}}}}`

const linkedJSON = `{"data":{"repository":{"issues":{"pageInfo":{"hasNextPage":false},"nodes":[{"number":2,"closedByPullRequestsReferences":{"totalCount":1,"nodes":[{"number":12,"repository":{"nameWithOwner":"acme/app"}}]}}]}}}}`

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
	if code := cli.Run(context.Background(), []string{"help"}, &out, &stderr); code != 0 || !strings.Contains(out.String()+stderr.String(), "github issues --repo OWNER/NAME") {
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
