package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
			if mode == "failed" || (mode == "mixed" && req.DataProviderContext.Properties.WorkItemID == 101) {
				return nil, errors.New("sentinel private diagnostic")
			}
			if mode == "untaken" {
				t.Fatal("untaken lookup")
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
	for _, mode := range []string{"success", "failed", "mixed", "unavailable", "untaken"} {
		t.Run(mode, func(t *testing.T) {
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
	for _, mode := range []string{"success", "failed", "partial closed"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			intakeBoardsFixture(e, artifactBoards(t, mode), "--take-assigned", "pat@example.com")
			if mode == "failed" {
				if board := e.board(); len(board.Items) != 0 || len(board.Slices) != 0 || board.Usage.Plan != 0 {
					t.Fatal(board)
				}
				return
			}
			before := e.board().Items[0]
			pr := adoptablePR()
			pr.UpdatedAt = time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
			pr.Repo, pr.HeadRepo, pr.Number = "example-org/example-service", "example-org/example-service", 42
			if mode == "partial closed" {
				pr.State = github.PRMerged
			}
			for round := 0; round < 2; round++ {
				if output, code := e.adoptionCommand(adoptionPRs{42: pr}, "poll"); code != 0 {
					t.Fatal(code, output)
				}
				board := e.board()
				item := board.Items[0]
				if item.ID != before.ID || item.Ref != "AB#101" || item.Owner != "pat@example.com" || item.Started != "" || item.Takeover == nil {
					t.Fatal(item)
				}
				if mode == "success" {
					if len(board.Slices) != 1 || board.Slices[0].PR == nil || board.Slices[0].PR.Number != 42 || board.Slices[0].PR.Repo != "example-org/example-service" || board.Usage.Review != 1 {
						t.Fatal(board)
					}
				} else if len(board.Slices) != 0 || item.EarlierWork || board.Usage.Plan != 0 {
					t.Fatal(board)
				}
			}
			if mode != "success" {
				if output, code := e.run("planner", "plan", "start", before.ID); code == 0 {
					t.Fatal("unexpected fresh planning", output)
				}
			}
		})
	}
}
