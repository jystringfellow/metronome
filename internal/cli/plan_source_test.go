package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

// TestStoredGitHubSourcePlanParam runs a stored source's resolved intake command, imports its output
// and reaches the planning queue, with and without the plan param.
func TestStoredGitHubSourcePlanParam(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]string
		plan   bool
	}{
		{"absent", map[string]string{"repo": "acme/app", "owner": "pat"}, false},
		{"false", map[string]string{"repo": "acme/app", "owner": "pat", "plan": "false"}, false},
		{"true", map[string]string{"repo": "acme/app", "owner": "pat", "plan": "true"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := instance.Connector{Name: "issues", Kind: "github", Instance: "a", Assignee: "pat", Repos: []string{"acme/app"}}
			policy, err := (instance.Config{Connectors: []instance.Connector{profile}}).LoopPolicy(nil)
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
			if _, err := engine.AddSource(t.Context(), "operator", "", "default", flow.SourceSpec{Name: "incoming", Command: "issues", Params: tc.params}); err != nil {
				t.Fatal(err)
			}
			resolved, err := policy.ResolveSource("default", "incoming", "issues", tc.params)
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(resolved.Intake.Command, "--plan"); got != tc.plan {
				t.Fatal(resolved.Intake.Command)
			}
			gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				switch args[1] {
				case "graphql":
					return []byte(noLinkedIssues), nil
				case "--paginate":
					issues := []map[string]any{{"number": 2, "title": "Export", "body": planIssueBody, "labels": []map[string]string{{"name": "metronome"}}}}
					return json.Marshal(issues)
				}
				t.Fatalf("unexpected gh args: %q", args)
				return nil, nil
			}}
			var out, notes bytes.Buffer
			if code := cli.RunWithDeps(t.Context(), resolved.Intake.Command, &out, &notes, cli.Deps{Issues: gh}); code != 0 {
				t.Fatal(code, notes.String())
			}
			var req api.BacklogRequest
			if err := json.Unmarshal(out.Bytes(), &req); err != nil || len(req.Items) != 1 {
				t.Fatal(err, out.String())
			}
			if _, err := engine.IntakeSource(t.Context(), "operator", "", "default", "incoming", req.Items); err != nil {
				t.Fatal(err)
			}
			item := e.board().Items[0]
			criteria := []string{"CSV has headers", "Dates use ISO format"}
			if tc.plan {
				if item.Status != flow.ItemReady || len(item.PlannedSlices) != 0 || !reflect.DeepEqual(item.Criteria, criteria) {
					t.Fatalf("plan=true item = %+v", item)
				}
				brief := decodeBrief(t, e.ok("planner", "--request-id", "planning-brief", "next", "--stage", "plan", "--runner", "laptop", "--json"))
				if brief["claim"]["item_id"] != item.ID || !reflect.DeepEqual(brief["item"]["criteria"], []any{"CSV has headers", "Dates use ISO format"}) {
					t.Fatal(brief)
				}
				return
			}
			if item.Status != flow.ItemReady || len(item.PlannedSlices) != 1 || !reflect.DeepEqual(item.PlannedSlices[0].Criteria, criteria) || len(item.Criteria) != 0 {
				t.Fatalf("default item = %+v", item)
			}
		})
	}
}
