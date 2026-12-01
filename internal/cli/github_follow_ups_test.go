package cli_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGitHubFollowUpsManager(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"ID", "INSTALLATION_ID", "PRIVATE_KEY", "PRIVATE_KEY_FILE"} {
		t.Setenv("METRONOME_GITHUB_APP_"+name, "")
	}
	t.Setenv("METRONOME_CONTEXT", "")
	t.Setenv("METRONOME_TEST_HELPER", "1")
	t.Setenv("PATH", e.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	callLog := filepath.Join(e.dir, "gh-calls")
	t.Setenv("FOLLOW_UP_GH_CALLS", callLog)
	t.Setenv("FOLLOW_UP_GH_FAIL", "")
	const sha = "0123456789abcdef0123456789abcdef01234567"
	const source = "## Open\n- Ask a question <!-- metronome:follow-up example -->\n"
	fixture := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> "$FOLLOW_UP_GH_CALLS"
case "$*" in
  'api repos/acme/app')
    echo '{"default_branch":"main","html_url":"https://example.com/acme/app"}';;
  'api repos/acme/app/git/ref/heads/main')
    echo '{"object":{"sha":"%[1]s"}}';;
  'api repos/acme/app/contents/DECISIONS.md?ref=%[1]s')
    echo '{"type":"file","encoding":"base64","content":"%[2]s"}';;
  'api --paginate repos/acme/app/issues?'*)
    case "$FOLLOW_UP_GH_FAIL" in
      list) exit 1;;
      malformed) echo '[]{}';;
      *) echo '[]';;
    esac;;
  'api graphql --paginate '*)
    echo '{"data":{"repositoryOwner":{"projectV2":{"id":"project","field":{"__typename":"ProjectV2Field","id":"rank","dataType":"NUMBER"},"items":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}';;
  'api -X POST repos/acme/app/issues '*)
    if [ "$FOLLOW_UP_GH_FAIL" = create ]; then exit 1; fi
    echo '{"number":12,"node_id":"issue","html_url":"https://example.com/acme/app/issues/12"}';;
  'api graphql '*'addProjectV2ItemById'*)
    echo '{"data":{"addProjectV2ItemById":{"item":{"id":"item"}}}}';;
  'api graphql '*'updateProjectV2ItemFieldValue'*)
    echo '{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"item"}}}}';;
  *) exit 99;;
esac
`, sha, base64.StdEncoding.EncodeToString([]byte(source)))
	if err := os.WriteFile(filepath.Join(e.dir, "gh"), []byte(fixture), 0700); err != nil {
		t.Fatal(err)
	}

	command := []string{"github", "follow-ups", "--repo", "acme/app", "--project", "acme/3", "--assignee", "pat"}
	out, stderr, code := e.runOutput("pat", command...)
	if code != 1 || out != "" || !strings.Contains(stderr, "METRONOME_CONTEXT") {
		t.Fatalf("without context: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	for _, invalid := range [][]string{
		command[:2], command[:4], command[:6],
		append(slices.Clone(command), "--path", "../DECISIONS.md"),
		append(slices.Clone(command), "--path", "dir/../DECISIONS.md"),
		append(slices.Clone(command), "--rank-field", " "),
		append(slices.Clone(command), "--assignee", "not a login"),
		append(slices.Clone(command), "--force"),
	} {
		if output, code := e.run("pat", invalid...); code != 2 {
			t.Errorf("%q: exit %d, want usage error: %s", invalid, code, output)
		}
	}
	t.Run("loads GitHub App settings", func(t *testing.T) {
		t.Setenv("METRONOME_GITHUB_APP_ID", "1")
		output, code := e.run("pat", command...)
		if code != 2 || !strings.Contains(output, "METRONOME_GITHUB_APP_PRIVATE_KEY") {
			t.Fatalf("partial App config: exit %d, output %q", code, output)
		}
	})
	if _, err := os.Stat(callLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no gh invocations before manager run, stat: %v", err)
	}

	manager := append([]string{"manage", "--workstream", "default", "--", os.Args[0], "metronome"}, command...)
	output := e.ok("pat", manager...)
	if !strings.Contains(output, "summary: filed 1 follow-up") ||
		!strings.Contains(output, "note: filed acme/app#12 for example (DECISIONS.md line 2)") {
		t.Fatalf("manager output = %q", output)
	}

	t.Setenv("METRONOME_CONTEXT", filepath.Join(e.dir, "unused-context.json"))
	for _, tt := range []struct{ failAt, wantError string }{
		{"list", "list issues"}, {"malformed", "list issues"}, {"create", "file follow-up example"},
	} {
		t.Run(tt.failAt, func(t *testing.T) {
			t.Setenv("FOLLOW_UP_GH_FAIL", tt.failAt)
			out, stderr, code := e.runOutput("pat", command...)
			if code != 1 || out != "" || !strings.Contains(stderr, tt.wantError) {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, out, stderr)
			}
		})
	}
}
