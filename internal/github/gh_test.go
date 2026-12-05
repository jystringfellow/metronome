package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

func TestGHOpenPR(t *testing.T) {
	repo := "acme/app"
	ctx := t.Context()
	gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if slices.Equal(args, []string{"api", "repos/acme/app"}) {
			return []byte(`{"default_branch":"trunk"}`), nil
		}
		want := []string{"api", "-X", "POST", "repos/acme/app/pulls", "-f", "title=t", "-f", "head=example", "-f", "base=trunk", "-f", "body=@example", "-F", "draft=true"}
		if !slices.Equal(args, want) {
			t.Fatal(args)
		}
		return []byte(`{"number":1,"html_url":"https://example.com/1"}`), nil
	}}
	base, err := gh.DefaultBranch(ctx, repo)
	if base != "trunk" || err != nil {
		t.Fatal(base, err)
	}
	number, url, err := gh.CreatePR(ctx, repo, NewPR{Title: "t", Head: "example", Base: base, Body: "@example", Draft: true})
	if err != nil || number != 1 || url != "https://example.com/1" {
		t.Fatal(number, url, err)
	}
	gh.Run = func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("HTTP 422: A pull request already exists")
	}
	if _, _, err := gh.CreatePR(ctx, repo, NewPR{}); !errors.Is(err, ErrPRRejected) {
		t.Fatal(err)
	}
	gh.Run = func(context.Context, ...string) ([]byte, error) { return []byte(`{}`), nil }
	if _, err := gh.DefaultBranch(ctx, repo); err == nil {
		t.Fatal("accepted missing default branch")
	}
	if _, _, err := gh.CreatePR(ctx, repo, NewPR{}); err == nil {
		t.Fatal("accepted missing PR number")
	}
}

func TestGHOpenForkPR(t *testing.T) {
	gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		want := []string{"api", "-X", "POST", "repos/acme/app/pulls", "-f", "title=t", "-f", "head=acme:topic", "-f", "base=trunk", "-f", "body=", "-F", "draft=false", "-f", "head_repo=acme/app-fork"}
		if !slices.Equal(args, want) {
			t.Fatal(args)
		}
		return []byte(`{"number":1,"html_url":"https://example.com/1"}`), nil
	}}
	if _, _, err := gh.CreatePR(t.Context(), "acme/app", NewPR{Title: "t", Head: "acme:topic", HeadRepo: "acme/app-fork", Base: "trunk"}); err != nil {
		t.Fatal(err)
	}
}

func TestGHInstallationEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_TOKEN", "operator-fixture")
	t.Setenv("METRONOME_GITHUB_APP_PRIVATE_KEY", "private-fixture")
	t.Setenv("GH_FIXTURE_OUTPUT", filepath.Join(dir, "output"))
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\nprintf '%s:%s' \"$GH_TOKEN\" \"${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}\" > \"$GH_FIXTURE_OUTPUT\"\nif [ \"$GH_FIXTURE_FAIL\" = yes ]; then printf '%s' \"$GH_TOKEN\" >&2; exit 1; fi\nprintf '[]'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	g := GH{Redact: githubapp.Redact, Environ: func(_ context.Context, target string, base []string) ([]string, error) {
		switch target {
		case "acme/app":
			return githubapp.Environ(base, "app-fixture", false), nil
		case "example/app":
			return githubapp.Environ(base, "example-fixture", false), nil
		default:
			return nil, &githubapp.NotInstalledError{Owner: "nobody"}
		}
	}}
	if _, err := g.PRForBranch(context.Background(), "acme/app", "example"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(os.Getenv("GH_FIXTURE_OUTPUT")); err != nil || string(data) != "app-fixture:unset" {
		t.Fatal("wrong App environment", err)
	}
	if _, err := g.PRForBranch(t.Context(), "example/app", "example"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(os.Getenv("GH_FIXTURE_OUTPUT")); err != nil || string(data) != "example-fixture:unset" {
		t.Fatal("wrong second owner environment", err)
	}
	if _, err := g.PRForBranch(t.Context(), "nobody/app", "example"); !errors.Is(err, githubapp.ErrNotInstalled) {
		t.Fatal("missing installation lost its type", err)
	}
	t.Setenv("GH_FIXTURE_FAIL", "yes")
	if _, err := g.PRForBranch(context.Background(), "acme/app", "example"); err == nil || strings.Contains(err.Error(), "app-fixture") || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatal("error not redacted")
	}
	t.Setenv("GH_FIXTURE_FAIL", "")
	if _, err := (GH{}).PRForBranch(context.Background(), "acme/app", "example"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(os.Getenv("GH_FIXTURE_OUTPUT")); err != nil || string(data) != "operator-fixture:private-fixture" {
		t.Fatal("operator environment changed", err)
	}
}

func TestGHTargetsPerCall(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_FIXTURE_DIR", dir)
	log := filepath.Join(dir, "log")
	t.Setenv("GH_FIXTURE_LOG", log)
	script := `#!/bin/sh
case "$*" in
  *updateProjectV2ItemFieldValue*) kind=status ;;
  *ProjectV2SingleSelectField*) kind=scan ;;
  *ProjectV2ItemFieldNumberValue*) kind=ranks ;;
  *closedByPullRequestsReferences*) kind=linked ;;
  "label create "*) kind=label-create ;;
  "api --paginate repos/"*"/comments") kind=has-comment ;;
  "api --paginate repos/"*"/issues?"*) kind=issues ;;
  "api repos/"*"/comments -f "*) kind=comment ;;
  "api -X POST "*"/labels -f "*) kind=label-add ;;
  "api -X POST "*"/assignees -f "*) kind=assign ;;
  "api -X PATCH "*) kind=close ;;
  "api -X DELETE "*"/labels/"*) kind=unlabel ;;
  "api -X DELETE "*"/assignees -f "*) kind=unassign ;;
  *) printf 'unexpected\n' >&2; exit 3 ;;
esac
printf '%s\n' "$kind" >> "$GH_FIXTURE_LOG"
if [ -f "$GH_FIXTURE_DIR/$kind.json" ]; then
  cat "$GH_FIXTURE_DIR/$kind.json"
fi
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for kind, response := range map[string]string{
		"issues":      `[]`,
		"linked":      `{"data":{"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":null},"nodes":[]}}}}`,
		"ranks":       `{"data":{"repositoryOwner":{"projectV2":{"field":{"__typename":"ProjectV2Field","dataType":"NUMBER"},"items":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`,
		"scan":        `{"data":{"repositoryOwner":{"projectV2":{"id":"PVT_1","field":{"__typename":"ProjectV2SingleSelectField","id":"FIELD_1","options":[{"id":"ready","name":"Ready"},{"id":"progress","name":"In progress"},{"id":"review","name":"In review"},{"id":"done","name":"Done"}]},"items":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"PVTI_1","content":{"__typename":"Issue","number":1,"state":"OPEN","repository":{"nameWithOwner":"acme/app"},"assignees":{"nodes":[]},"labels":{"nodes":[]}},"fieldValueByName":{"name":"Ready","optionId":"ready"}}]}}}}}`,
		"status":      `{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"PVTI_1"}}}}`,
		"has-comment": `[]`,
	} {
		if err := os.WriteFile(filepath.Join(dir, kind+".json"), []byte(response), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var targets []string
	gh := GH{Environ: func(_ context.Context, target string, base []string) ([]string, error) {
		targets = append(targets, target)
		return githubapp.Environ(base, "app-fixture", false), nil
	}}
	ctx := t.Context()
	project := Project{Owner: "example", Number: 3}
	if _, err := gh.OpenIssues(ctx, "acme/app", "metronome"); err != nil {
		t.Fatal(err)
	}
	if _, err := gh.LinkedPRs(ctx, "acme/app", "metronome"); err != nil {
		t.Fatal(err)
	}
	if _, err := gh.ProjectRanks(ctx, project, "Rank", "acme/app"); err != nil {
		t.Fatal(err)
	}
	var input, out, notes bytes.Buffer
	for _, record := range []flow.Transition{
		{Seq: 1, ItemID: "I1", Ref: "acme/app#1", SliceID: "I1.1", Transition: "claimed"},
		{Seq: 2, ItemID: "I1", Ref: "acme/app#1", SliceID: "I1.1", Transition: "pr_open", PR: &flow.TransitionPR{Repo: "acme/app", Number: 5, Head: "abc"}},
		{Seq: 3, ItemID: "I1", Ref: "acme/app#1", SliceID: "I1.1", Transition: "done"},
	} {
		if err := json.NewEncoder(&input).Encode(record); err != nil {
			t.Fatal(err)
		}
	}
	if err := gh.Publish(ctx, PublishOptions{Project: project, Field: "Status", Instance: "example", Assignee: "pat"}, &input, &out, &notes); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	kinds := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(targets) != len(kinds) {
		t.Fatalf("targets %q, calls %q", targets, kinds)
	}
	var calls []string
	for index, kind := range kinds {
		calls = append(calls, targets[index]+" "+kind)
	}
	want := []string{
		"acme/app issues", "acme/app linked", "example ranks", "example scan",
		"acme/app label-create", "acme/app label-add", "acme/app assign", "example status",
		"acme/app has-comment", "acme/app comment", "example status", "acme/app close",
		"acme/app unlabel", "acme/app unassign",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %q, want %q", calls, want)
	}
}

func TestGHAcceptsUnrelatedTokenShapes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	shape := "ghs_" + strings.Repeat("x", 20)
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\nprintf '%s' '[{\"number\":1,\"title\":\"example\",\"body\":\""+shape+"\"}]'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	source := &githubapp.Source{}
	gh := GH{Holds: source.Holds, Environ: func(_ context.Context, _ string, base []string) ([]string, error) {
		return githubapp.Environ(base, "app-fixture", false), nil
	}}
	issues, err := gh.OpenIssues(t.Context(), "acme/app", "example")
	if err != nil || len(issues) != 1 || issues[0].Body != shape {
		t.Fatal("unrelated example credential rejected", err)
	}
}
