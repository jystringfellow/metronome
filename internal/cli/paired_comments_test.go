package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestPairedCommentClaimsAcrossRounds(t *testing.T) {
	for _, appActive := range []bool{false, true} {
		for _, project := range []bool{false, true} {
			t.Run(fmt.Sprintf("app=%v/project=%v", appActive, project), func(t *testing.T) {
				profile := instance.Connector{Name: "issues", Kind: "github", Instance: "a", Assignee: "pat", Publish: true, Repos: []string{"acme/app"}, Projects: []string{"acme/3"}}
				author := "pat"
				if appActive {
					author = "example-app[bot]"
					profile.ClaimLogin = author
				}
				policy, err := (instance.Config{Connectors: []instance.Connector{profile}}).LoopPolicy(nil, appActive)
				if err != nil {
					t.Fatal(err)
				}
				cfg := operatedConfig()
				cfg.Loops = policy
				engine, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
				if err != nil {
					t.Fatal(err)
				}
				e := &env{t: t, http: &http.Client{Transport: handlerTransport{api.Handler(engine)}}, dir: t.TempDir()}
				params := map[string]string{"repo": "acme/app", "owner": "pat", "comment_claims": "write"}
				if project {
					params["project"] = "acme/3"
					params["rank_field"] = "Rank"
				}
				ok := func(_ flow.Result, err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				ok(engine.AddSource(t.Context(), "operator", "", "default", flow.SourceSpec{Name: "incoming", Command: "issues", Params: params}))
				resolved, err := policy.ResolveSource("default", "incoming", "issues", params)
				if err != nil {
					t.Fatal(err)
				}
				comments := []map[string]any{}
				var commands []string
				gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
					switch {
					case slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/issues/1/comments?per_page=100"}) || slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/issues/1/comments"}):
						return json.Marshal(comments)
					case len(args) == 4 && args[0] == "api" && args[1] == "repos/acme/app/issues/1/comments" && args[2] == "-f":
						body := strings.TrimPrefix(args[3], "body=")
						if strings.HasPrefix(body, "/metronome ") {
							commands = append(commands, body)
						}
						comments = append(comments, map[string]any{"id": len(comments) + 1, "body": body, "user": map[string]string{"login": author}})
						return []byte(`{}`), nil
					case args[1] == "--paginate" && strings.HasPrefix(args[2], "repos/acme/app/issues?"):
						return json.Marshal([]map[string]any{{"number": 1, "title": "Example", "body": "Metronome: MET-1", "comments": len(comments)}})
					case args[1] == "graphql" && strings.Contains(strings.Join(args, " "), "closedByPullRequestsReferences"):
						return []byte(noLinkedIssues), nil
					case args[1] == "graphql" && strings.Contains(strings.Join(args, " "), "ProjectV2ItemFieldNumberValue"):
						return []byte(`{"data":{"repositoryOwner":{"projectV2":{"field":{"__typename":"ProjectV2Field","dataType":"NUMBER"},"items":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`), nil
					default:
						t.Fatalf("unexpected gh operation: %q", args)
						return nil, nil
					}
				}}
				read := func(args []string) []flow.BacklogItem {
					t.Helper()
					var out, notes bytes.Buffer
					if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{Issues: gh}); code != 0 {
						t.Fatal(code, notes.String())
					}
					var req api.BacklogRequest
					if err := json.Unmarshal(out.Bytes(), &req); err != nil {
						t.Fatal(err)
					}
					return req.Items
				}
				ok(engine.IntakeSource(t.Context(), "operator", "", "default", "incoming", read(resolved.Intake.Command)))
				ok(engine.StartPlan(t.Context(), "pat", "", "default", "I1"))
				specs := []flow.SliceSpec{{Title: "First", Repo: "acme/app"}, {Title: "Second", Repo: "acme/app"}}
				ok(engine.ProposePlan(t.Context(), "planner", "", "I1", specs, ""))
				ok(engine.ApprovePlan(t.Context(), "pat", "", "I1", intp(1)))
				round := func() []flow.Transition {
					t.Helper()
					batch, err := engine.SourcePublisherBatch(t.Context(), "default", "incoming", 100)
					if err != nil {
						t.Fatal(err)
					}
					if len(batch.Transitions) == 0 {
						return nil
					}
					var input bytes.Buffer
					for _, tr := range batch.Transitions {
						if err := json.NewEncoder(&input).Encode(tr); err != nil {
							t.Fatal(err)
						}
					}
					state := batch.State
					if len(state) == 0 {
						state = json.RawMessage(`{}`)
					}
					statePath := filepath.Join(e.dir, "publisher.json")
					if err := os.WriteFile(statePath, state, 0600); err != nil {
						t.Fatal(err)
					}
					t.Setenv("METRONOME_PUBLISHER_STATE", statePath)
					t.Setenv("METRONOME_PUBLISHER_REPO", resolved.PublishRepo)
					var notes bytes.Buffer
					if code := cli.RunWithDeps(t.Context(), resolved.Publish, io.Discard, &notes, cli.Deps{Projects: gh, Stdin: &input}); code != 0 {
						t.Fatal(code, notes.String())
					}
					state, err = os.ReadFile(statePath)
					if err != nil {
						t.Fatal(err)
					}
					ok(engine.AdvanceSourcePublisher(t.Context(), "operator", "default", "incoming", batch.Cursor, batch.Transitions[len(batch.Transitions)-1].Seq, state))
					return batch.Transitions
				}
				claim := func(slice string) flow.Claim {
					t.Helper()
					r, err := engine.Claim(t.Context(), "runner", "", "runner", "default", slice)
					if err != nil {
						t.Fatal(err)
					}
					c, found := flow.ClaimFrom(r)
					if !found {
						t.Fatal(r)
					}
					return c
				}
				first, second := claim("I1.1"), claim("I1.2")
				round()
				if !slices.Equal(commands, []string{"/metronome claim a"}) {
					t.Fatal(commands)
				}
				if own := read(resolved.Intake.Command); len(own) != 1 || own[0].ClaimedBy != "" {
					t.Fatal("own comment misidentified", own)
				}
				otherArgs := []string{"github", "issues", "--repo=acme/app", "--owner=pat", "--instance=b", "--claim-comments"}
				other := newEnv(t)
				syncOther := func(want string) {
					t.Helper()
					items := read(otherArgs)
					if len(items) != 1 || items[0].ClaimedBy != want {
						t.Fatal(items)
					}
					result := other.ok("operator", "intake", "--workstream=default", "--", "cat", other.file("other.json", api.BacklogRequest{Items: items}))
					if want != "" && (!strings.Contains(result, "claimed by a") || len(other.board().Items) != 0) {
						t.Fatal(result)
					}
				}
				syncOther("a")
				e.ok("runner", "drop", first.RunID)
				records := round()
				if slices.ContainsFunc(records, func(tr flow.Transition) bool { return tr.Transition == flow.TransitionClaimReleased }) || len(commands) != 1 {
					t.Fatal(records, commands)
				}
				e.ok("runner", "drop", second.RunID)
				records = round()
				if !slices.ContainsFunc(records, func(tr flow.Transition) bool { return tr.Transition == flow.TransitionClaimReleased }) || commands[len(commands)-1] != "/metronome unclaim a" {
					t.Fatal(records, commands)
				}
				legacy, err := engine.PublisherBatch("default", "incoming", 100)
				if err != nil || !slices.ContainsFunc(legacy.Transitions, func(tr flow.Transition) bool { return tr.Transition == "stalled" }) || slices.ContainsFunc(legacy.Transitions, func(tr flow.Transition) bool { return tr.Transition == flow.TransitionClaimReleased }) {
					t.Fatal(legacy, err)
				}
				syncOther("")
				if len(other.board().Items) != 1 {
					t.Fatal("second instance could not take released issue")
				}
				first, second = claim("I1.1"), claim("I1.2")
				round()
				if commands[len(commands)-1] != "/metronome claim a" {
					t.Fatal(commands)
				}
				for index, c := range []flow.Claim{first, second} {
					ok(engine.Submit(t.Context(), "runner", "", c.RunID, fmt.Sprintf("example-%d", index)))
					ok(engine.PROpened(t.Context(), "github", "", c.SliceID, "acme/app", 42+index, "abc"))
					ok(engine.PRMerged(t.Context(), "github", "", c.SliceID, "maintainer"))
				}
				round()
				if !slices.Equal(commands, []string{"/metronome claim a", "/metronome unclaim a", "/metronome claim a", "/metronome unclaim a"}) {
					t.Fatal(commands)
				}
			})
		}
	}
}
