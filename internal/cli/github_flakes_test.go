package cli_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

const flakeCLIResponse = `{"number":12,"node_id":"issue","html_url":"https://example.com/acme/app/issues/12","created_at":"2026-12-01T13:00:00Z","assignees":[{"login":"pat"}],"labels":[{"name":"metronome"}]}`

func TestGitHubManagerHelpDescriptions(t *testing.T) {
	env := newEnv(t)
	out, _ := env.run("pat", "--help")
	lines := strings.Split(out, "\n")
	for _, entry := range []struct{ command, description string }{
		{"github follow-ups", "file marked Open bullets as issues under a backlog manager; see docs/manager.md"},
		{"github flakes", "file suspected flaky Actions checks as issues under a backlog manager; see docs/manager.md"},
	} {
		index := slices.IndexFunc(lines, func(line string) bool {
			return strings.HasPrefix(strings.TrimSpace(line), entry.command+" ")
		})
		if index < 0 || index+1 >= len(lines) || strings.TrimSpace(lines[index+1]) != entry.description {
			t.Errorf("expected %q followed by %q", entry.command, entry.description)
		}
	}
}

func TestGitHubFlakesManagerAndIssuesIntake(t *testing.T) {
	env := newEnv(t)
	for _, name := range []string{"ID", "INSTALLATION_ID", "PRIVATE_KEY", "PRIVATE_KEY_FILE"} {
		t.Setenv("METRONOME_GITHUB_APP_"+name, "")
	}
	t.Setenv("METRONOME_CONTEXT", "")
	t.Setenv("METRONOME_TEST_HELPER", "1")
	t.Setenv("PATH", env.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FLAKE_TEST_DIR", env.dir)
	t.Setenv("FLAKE_WORKFLOW", "ci")
	t.Setenv("FLAKE_PATH", ".github/workflows/ci.yml")
	t.Setenv("FLAKE_FAILURE", "")
	t.Setenv("FLAKE_PROJECT_NODES", "[]")
	const marker = "<!-- metronome:flake "
	fixture := `#!/bin/sh
printf '%s\n' "$1 $2" >> "$FLAKE_TEST_DIR/calls"
case "$*" in
  'api repos/acme/app/labels/metronome'|'api repos/acme/app/assignees/pat') exit 0;;
  'api --paginate repos/acme/app/actions/runs?'*)
    printf '{"total_count":2,"workflow_runs":['
    for id in 1 2; do
      [ "$id" = 1 ] || printf ','
      printf '{"id":%d,"name":"%s","path":"%s","head_sha":"%040d","run_attempt":2,"html_url":"https://example.com/acme/app/actions/runs/%d"}' "$id" "$FLAKE_WORKFLOW" "$FLAKE_PATH" "$id" "$id"
    done
    echo ']}';;
  'api --paginate repos/acme/app/actions/runs/'*'/jobs?filter=all&per_page=100')
    echo '{"total_count":2,"jobs":[{"id":1,"name":"test (macos-latest)","status":"completed","conclusion":"failure","run_attempt":1,"completed_at":"2026-12-01T12:00:01Z"},{"id":2,"name":"test (macos-latest)","status":"completed","conclusion":"success","run_attempt":2,"completed_at":"2026-12-01T12:00:02Z"}]}';;
  'api --allow-escape-sequences repos/acme/app/actions/jobs/1/logs') exit 1;;
  'api --paginate repos/acme/app/issues?'*'state=all')
    if [ "$FLAKE_FAILURE" = list ]; then echo '[]['; else cat "$FLAKE_TEST_DIR/history"; fi;;
  'api --paginate repos/acme/app/issues?'*'state=open') cat "$FLAKE_TEST_DIR/intake";;
  'api graphql --paginate '*closedByPullRequestsReferences*)
    echo '{"data":{"repository":{"issues":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}';;
  'api graphql --paginate '*fieldValueByName*)
    printf '{"data":{"repositoryOwner":{"projectV2":{"field":{"__typename":"ProjectV2Field","dataType":"NUMBER"},"items":{"pageInfo":{"hasNextPage":false},"nodes":%s}}}}}\n' "$FLAKE_PROJECT_NODES";;
  'api -X POST repos/acme/app/issues '*)
    for arg do
      case "$arg" in
        body=*) printf '%s' "${arg#body=}" > "$FLAKE_TEST_DIR/body";;
        title=*) printf '%s' "${arg#title=}" > "$FLAKE_TEST_DIR/title";;
      esac
    done
    echo '` + flakeCLIResponse + `';;
  *) echo "unexpected gh: $*" >&2; exit 99;;
esac
`
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(env.dir, name), []byte(text), 0700); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(env.dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	write("gh", fixture)
	write("history", "[]")
	command := []string{"github", "flakes", "--repo", "acme/app", "--assignee", "pat"}
	if out, stderr, code := env.runOutput("pat", command...); code != 1 || out != "" || !strings.Contains(stderr, "metronome manage") {
		t.Fatal(code, out, stderr)
	}
	t.Setenv("METRONOME_CONTEXT", filepath.Join(env.dir, "unused-context.json"))
	for _, args := range [][]string{
		command[:2], command[:4], {"github", "flakes", "--assignee", "pat"},
		{"--repo", "acme/app/extra"}, {"--assignee", "not a login"}, {"--days", "0"}, {"--min-flips", "0"}, {"--project", "acme/0"}, {"--rank-field", "Rank"}, {"--force"}, {"extra"},
	} {
		if args[0] != "github" {
			args = append(slices.Clone(command), args...)
		}
		if output, code := env.run("pat", args...); code != 2 {
			t.Fatalf("%q: exit %d, output %s", args, code, output)
		}
	}
	t.Run("loads App credentials", func(t *testing.T) {
		t.Setenv("METRONOME_GITHUB_APP_ID", "1")
		if out, code := env.run("pat", command...); code != 2 || !strings.Contains(out, "METRONOME_GITHUB_APP_PRIVATE_KEY") {
			t.Fatal(code, out)
		}
	})
	if _, err := os.Stat(filepath.Join(env.dir, "calls")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("gh called before validation", err)
	}
	manager := append([]string{"manage", "--workstream", "default", "--", os.Args[0], "metronome"}, command...)
	if output := env.ok("pat", manager...); !strings.Contains(output, "summary: filed 1 flaky check") || !strings.Contains(output, "note: filed acme/app#12") {
		t.Fatal(output)
	}
	originalBody := read("body")
	_, suffix, ok := strings.Cut(originalBody, marker)
	if !ok {
		t.Fatal(originalBody)
	}
	write("history", fmt.Sprintf(`[{"number":4,"state":"closed","closed_at":"2026-12-01T12:00:01Z","body":%q}]`, marker+suffix))
	out, stderr, code := env.runOutput("pat", command...)
	var result struct {
		Summary string
		Notes   []string
	}
	decoder := json.NewDecoder(strings.NewReader(out))
	if err := decoder.Decode(&result); code != 0 || stderr != "" || err != nil || decoder.Decode(new(any)) != io.EOF || result.Summary != "filed 1 flaky check" || len(result.Notes) != 1 {
		t.Fatal(code, out, stderr, err)
	}
	body := read("body")
	if !strings.Contains(body, "Previously filed as acme/app#4.") || !strings.Contains(body, "failing tests unknown (log unavailable)") {
		t.Fatal(body)
	}
	var created map[string]any
	if err := json.Unmarshal([]byte(flakeCLIResponse), &created); err != nil {
		t.Fatal(err)
	}
	created["body"], created["title"] = body, read("title")
	older := func(number int) map[string]any {
		return map[string]any{"number": number, "title": fmt.Sprintf("Older issue %d", number), "created_at": fmt.Sprintf("2026-11-%02dT12:00:00Z", number), "assignees": []map[string]string{{"login": "pat"}}, "labels": created["labels"]}
	}
	writeIntake := func() {
		t.Helper()
		data, err := json.Marshal([]map[string]any{created, older(2), older(1)})
		if err != nil {
			t.Fatal(err)
		}
		write("intake", string(data))
	}
	writeIntake()
	issueCommand := []string{"github", "issues", "--repo", "acme/app"}
	rankNode := func(number int) string {
		return fmt.Sprintf(`{"content":{"__typename":"Issue","number":%d,"repository":{"nameWithOwner":"acme/app"}},"fieldValueByName":{"__typename":"ProjectV2ItemFieldNumberValue","number":%d}}`, number, number)
	}
	for _, test := range []struct{ name, nodes string }{
		{"no project", ""}, {"all older ranked", "[" + rankNode(2) + "," + rankNode(1) + "]"}, {"mixed", "[" + rankNode(2) + "]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := slices.Clone(issueCommand)
			first := "acme/app#1"
			if test.nodes != "" {
				t.Setenv("FLAKE_PROJECT_NODES", test.nodes)
				args = append(args, "--project", "acme/3")
			}
			if test.name == "mixed" {
				first = "acme/app#2"
			}
			var intake struct{ Items []flow.BacklogItem }
			if err := json.Unmarshal([]byte(env.ok("pat", args...)), &intake); err != nil || len(intake.Items) != 3 || intake.Items[0].Ref != first {
				t.Fatal(intake, err)
			}
			item := intake.Items[2]
			intro, _, _ := strings.Cut(body, "\n\n")
			if item.Owner != "pat" || item.Ref != "acme/app#12" || item.Intent != intro || len(item.PRs)+len(item.After)+len(item.Criteria) != 0 {
				t.Fatal(item)
			}
		})
	}
	delete(created, "assignees")
	writeIntake()
	if out, stderr, code := env.runOutput("pat", issueCommand...); code != 1 || out != "" || !strings.Contains(stderr, "acme/app#12 has no assignee") {
		t.Fatal(code, out, stderr)
	}
	for _, test := range []struct {
		name, workflow, path, want string
		flags                      []string
	}{
		{"name excluded", "release", ".github/workflows/other.yml", "no new flaky checks", nil},
		{"yml excluded", "deploy", ".github/workflows/release.yml@main", "no new flaky checks", nil},
		{"yaml excluded", "deploy", ".github/workflows/release.yaml", "no new flaky checks", nil},
		{"cleared", "release", ".github/workflows/release.yml", "filed 1 flaky check", []string{"--exclude-workflow="}},
		{"replaced", "release", ".github/workflows/release.yml", "filed 1 flaky check", []string{"--exclude-workflow", "ci"}},
		{"replacement applied", "other", ".github/workflows/ci.yml", "no new flaky checks", []string{"--exclude-workflow", "ci"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("FLAKE_WORKFLOW", test.workflow)
			t.Setenv("FLAKE_PATH", test.path)
			out := env.ok("pat", append(slices.Clone(command), test.flags...)...)
			if err := json.NewDecoder(bytes.NewBufferString(out)).Decode(&result); err != nil || result.Summary != test.want {
				t.Fatal(out, err)
			}
		})
	}
	t.Setenv("FLAKE_FAILURE", "list")
	if out, stderr, code := env.runOutput("pat", command...); code != 1 || out != "" || !strings.Contains(stderr, "list existing flaky issues") {
		t.Fatal(code, out, stderr)
	}
}
