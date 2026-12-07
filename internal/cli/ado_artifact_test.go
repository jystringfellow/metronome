package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/github"
)

func artifactBoards(t *testing.T, mode string) ado.AZ {
	t.Helper()
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile("../ado/testdata/github_artifact_" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	relations := read("relations")
	fields := `"fields":{"System.Title":"Example","System.State":"Active","System.AssignedTo":{"uniqueName":"pat@example.com"}}`
	batch := `{"count":1,"value":[{"id":101,` + fields + `,"relations":` + string(relations) + `}]}`
	query := `{"queryResultType":"workItem","workItems":[{"id":101}]}`
	if mode == "mixed" {
		batch = `{"count":2,"value":[{"id":101,` + fields + `,"relations":` + string(relations) + `},{"id":102,` + fields + `,"relations":` + string(relations) + `}]}`
		query = `{"queryResultType":"workItem","workItems":[{"id":101},{"id":102}]}`
	}
	if mode == "partial closed" {
		// An unresolved second relation must prevent the earlier-PR planning offer.
		var raw map[string]any
		if json.Unmarshal([]byte(batch), &raw) != nil {
			t.Fatal(batch)
		}
		item := raw["value"].([]any)[0].(map[string]any)
		rels := item["relations"].([]any)
		item["relations"] = append(rels, map[string]any{"rel": "ArtifactLink", "url": "vstfs:///GitHub/PullRequest/11111111-2222-4333-8444-555555555555%2f999999", "attributes": map[string]any{"name": "GitHub Pull Request"}})
		encoded, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		batch = string(encoded)
	}
	var optional []byte
	if mode == "baseline ten" || mode == "baseline open" {
		count := 1
		if mode == "baseline ten" {
			count = 10
		}
		var links []map[string]any
		var resolved []map[string]any
		for i := 0; i < count; i++ {
			number := fmt.Sprint(42 + i)
			links = append(links, map[string]any{"rel": "ArtifactLink", "url": "vstfs:///GitHub/PullRequest/11111111-2222-4333-8444-555555555555%2f" + number, "attributes": map[string]string{"name": "GitHub Pull Request"}})
			resolved = append(resolved, map[string]any{"itemType": 1, "repoInternalId": "11111111-2222-4333-8444-555555555555", "numberOrSHA": number, "repoNameWithOwner": "example-org/example-service", "state": "Open", "providerKey": "github.com", "url": "https://github.com/example-org/example-service/pull/" + number})
		}
		encoded, err := json.Marshal(links)
		if err != nil {
			t.Fatal(err)
		}
		fields = strings.TrimSuffix(fields, "}") + `,"System.Description":"<p>PR: acme/app#7</p>"}`
		batch = `{"count":1,"value":[{"id":101,` + fields + `,"relations":` + string(encoded) + `}]}`
		optional, err = json.Marshal(map[string]any{"dataProviders": map[string]any{"ms.vss-work-web.github-link-data-provider": map[string]any{"resolvedLinkItems": resolved}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	required := fakeTakeoverBoards(t, query, batch)
	return ado.AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "rest" {
			bodyIndex := slices.Index(args, "--body")
			data, err := os.ReadFile(strings.TrimPrefix(args[bodyIndex+1], "@"))
			if err != nil {
				t.Fatal(err)
			}
			var req struct {
				DataProviderContext struct{ Properties struct{ WorkItemID int } }
			}
			if json.Unmarshal(data, &req) != nil {
				t.Fatal(string(data))
			}
			if mode == "mixed" && req.DataProviderContext.Properties.WorkItemID == 101 {
				return []byte(`{}`), nil
			}
			if mode == "failed" {
				return nil, errors.New("sentinel private diagnostic")
			}
			if mode == "untaken" {
				t.Fatal("untaken lookup")
			}
			if mode == "enterprise" {
				return []byte(strings.ReplaceAll(string(read("response")), "github.com", "git.example.com")), nil
			}
			if optional != nil {
				return optional, nil
			}
			return read("response"), nil
		}
		if len(args) > 2 && args[1] == "project" {
			if mode == "untaken" {
				t.Fatal("untaken project lookup")
			}
			return []byte(`{"id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"}`), nil
		}
		return required.Run(ctx, args...)
	}}
}

// Deliberately implements only the required source methods.
type boardsWithoutResolver struct{ source ado.Source }

func (b boardsWithoutResolver) Query(ctx context.Context, target ado.Target) ([]int, error) {
	return b.source.Query(ctx, target)
}
func (b boardsWithoutResolver) WorkItems(ctx context.Context, org, project string, ids []int) ([]ado.WorkItem, error) {
	return b.source.WorkItems(ctx, org, project, ids)
}

func TestADOArtifactOptionalResolution(t *testing.T) {
	for _, mode := range []string{"success", "failed", "mixed", "unavailable", "untaken", "enterprise"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "enterprise" {
				t.Setenv("GH_HOST", "git.example.com")
			}
			var boards ado.Source = artifactBoards(t, mode)
			if mode == "unavailable" {
				boards = boardsWithoutResolver{boards}
			}
			args := slices.Clone(adoArgs()[:8])
			if mode != "untaken" {
				args = append(args, "--take-assigned", "pat@example.com")
			}
			var out, notes bytes.Buffer
			code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{Boards: boards})
			var req api.BacklogRequest
			if code != 0 || json.Unmarshal(out.Bytes(), &req) != nil || len(req.Items) == 0 || strings.Contains(notes.String(), "sentinel") {
				t.Fatal(code, out.String(), notes.String())
			}
			for index, item := range req.Items {
				resolved := mode == "success" || (mode == "mixed" && index == 1)
				if resolved {
					if !slices.Equal(item.PRs, []string{"example-org/example-service#42"}) || !item.PRsComplete || item.ClaimedBy != "" || item.Started != "" {
						t.Fatal(item)
					}
				} else if len(item.PRs) != 0 || item.Started != "" || item.PRsComplete || item.ClaimedBy == "" || notes.Len() == 0 {
					t.Fatal(item, notes.String())
				}
			}
		})
	}
}

func TestADODevelopmentPanelAdoption(t *testing.T) {
	for _, mode := range []string{"success", "failed", "partial closed", "baseline ten", "baseline open", "enterprise"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			intakeBoardsFixture(e, artifactBoards(t, mode), "--take-assigned", "pat@example.com")
			if mode == "failed" || mode == "enterprise" {
				if board := e.board(); len(board.Items) != 0 || len(board.Slices) != 0 || board.Usage.Plan != 0 {
					t.Fatal(board)
				}
				return
			}
			before := e.board().Items[0]
			if strings.HasPrefix(mode, "baseline ") && (!slices.Equal(before.PRs, []string{"acme/app#7"}) || before.PRsComplete) {
				t.Fatal(before)
			}
			pr := adoptablePR()
			pr.UpdatedAt = time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
			pr.Repo, pr.HeadRepo, pr.Number = "example-org/example-service", "example-org/example-service", 42
			if strings.HasPrefix(mode, "baseline ") {
				pr.Repo, pr.HeadRepo, pr.Number = "acme/app", "acme/app", 7
			}
			if mode == "partial closed" {
				pr.State = github.PRMerged
			}
			for round := 0; round < 2; round++ {
				if output, code := e.adoptionCommand(adoptionPRs{pr.Number: pr}, "poll"); code != 0 {
					t.Fatal(code, output)
				}
				board := e.board()
				item := board.Items[0]
				if item.ID != before.ID || item.Ref != "AB#101" || item.Owner != "pat@example.com" || item.Started != "" || item.Takeover == nil {
					t.Fatal(item)
				}
				if mode == "success" || strings.HasPrefix(mode, "baseline ") {
					if len(board.Slices) != 1 || board.Slices[0].PR == nil || board.Slices[0].PR.Number != pr.Number || board.Slices[0].PR.Repo != pr.Repo || board.Usage.Review != 1 {
						t.Fatal(board)
					}
				} else if len(board.Slices) != 0 || item.EarlierWork || board.Usage.Plan != 0 {
					t.Fatal(board)
				}
			}
			if mode != "success" && !strings.HasPrefix(mode, "baseline ") {
				if output, code := e.run("planner", "plan", "start", before.ID); code == 0 {
					t.Fatal("unexpected fresh planning", output)
				}
			}
		})
	}
}

func TestADOArtifactSnapshotPolicy(t *testing.T) {
	for _, test := range []struct {
		name, policy string
		want         bool
	}{
		{"allowed", `{"repos":["EXAMPLE-ORG/EXAMPLE-SERVICE"]}`, true},
		{"excluded", `{"repos":["acme/app"]}`, false},
		{"empty", `{"repos":[]}`, true},
		{"unset", `{}`, true},
		{"malformed", `{"repos":"acme/app"}`, false},
		{"invalid repo", `{"repos":["bad"]}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := t.TempDir() + "/snapshot.json"
			if err := os.WriteFile(path, []byte(test.policy), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("METRONOME_ITEMS", path)
			var out, notes bytes.Buffer
			args := append(slices.Clone(adoArgs()[:8]), "--take-assigned", "pat@example.com")
			code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{Boards: artifactBoards(t, "success")})
			var req api.BacklogRequest
			if code != 0 || json.Unmarshal(out.Bytes(), &req) != nil || len(req.Items) != 1 {
				t.Fatal(code, out.String(), notes.String())
			}
			item := req.Items[0]
			if (len(item.PRs) == 1) != test.want || item.PRsComplete != test.want || (item.ClaimedBy == "") != test.want {
				t.Fatal(item, notes.String())
			}
			if !test.want && notes.Len() == 0 {
				t.Fatal("missing unresolved note")
			}
		})
	}
}

func TestADOArtifactIntakeChildPolicy(t *testing.T) {
	for _, repo := range []string{"example-org/example-service", "EXAMPLE-ORG/EXAMPLE-SERVICE", "acme/app", ""} {
		t.Run(repo, func(t *testing.T) {
			e := newEnv(t)
			e.ok("pat", "workstream", "create", "example")
			e.ok("pat", "workstream", "set", "example", "--repos", repo)
			t.Setenv("METRONOME_TEST_HELPER", "1")
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			t.Setenv("PATH", e.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("EXAMPLE_FIXTURES", e.dir)
			response, err := os.ReadFile("../ado/testdata/github_artifact_response.json")
			if err != nil {
				t.Fatal(err)
			}
			batch := `{"count":1,"value":[{"id":101,"fields":{"System.Title":"Example","System.State":"Active","System.AssignedTo":{"uniqueName":"pat@example.com"}},"relations":[{"rel":"ArtifactLink","url":"vstfs:///GitHub/PullRequest/11111111-2222-4333-8444-555555555555%2f42","attributes":{"name":"GitHub Pull Request"}}]}]}`
			script := `#!/bin/sh
case "$*" in
 *queries*) printf '%s\n' '{"wiql":"SELECT [System.Id] FROM WorkItems"}' ;;
 *workitemsbatch*) cat "$EXAMPLE_FIXTURES/batch.json" ;;
 *"project show"*) printf '%s\n' '{"id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"}' ;;
 rest*) cat "$EXAMPLE_FIXTURES/response.json" ;;
 *) printf '%s\n' '{"queryResultType":"workItem","workItems":[{"id":101}]}' ;;
esac
`
			for name, data := range map[string][]byte{"az": []byte(script), "batch.json": []byte(batch), "response.json": response} {
				if err := os.WriteFile(e.dir+"/"+name, data, 0700); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"intake", "--workstream", "example", "--", os.Args[0], "metronome"}
			args = append(args, adoArgs()[:8]...)
			args = append(args, "--take-assigned", "pat@example.com")
			e.ok("pat", args...)
			board := e.board()
			if repo == "acme/app" {
				if len(board.Items) != 0 {
					t.Fatal(board.Items)
				}
				return
			}
			if len(board.Items) != 1 || !slices.Equal(board.Items[0].PRs, []string{"example-org/example-service#42"}) || !board.Items[0].PRsComplete {
				t.Fatal(board.Items)
			}
		})
	}
}
