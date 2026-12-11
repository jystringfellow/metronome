package cli_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPMergeAIReviewerAliasPolicyChanged(t *testing.T) {
	for _, test := range []struct {
		name    string
		drifted map[string][]string
		merges  bool
	}{
		{"required AI alias policy changed", nil, false},
		{"required AI alias unchanged", map[string][]string{"acme-reviewer": {"reviewer-bot"}}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			scenario := writeFixture(t, "merge_pr")
			if err := scenario.fake.replace("review_activity", `"totalCount": 1,`, `"totalCount": 2,`); err != nil {
				t.Fatal(err)
			}
			if err := scenario.fake.replace("review_activity", `"submittedAt": "2026-12-01T16:43:39Z"`, `"submittedAt": "2026-12-01T16:43:39Z"}, {"id": "PRR_ai", "author": {"login": "reviewer-bot", "__typename": "Bot"}, "commit": {"oid": "`+mcpMergeHead+`"}, "state": "COMMENTED", "submittedAt": "2026-12-01T16:44:00Z"`); err != nil {
				t.Fatal(err)
			}
			board := scenario.env.board()
			board.Workstreams[0].Review.RequiredAIReviewers = []string{"acme-reviewer"}
			board.Workstreams[0].Review.AIReviewerAliases = map[string][]string{"acme-reviewer": {"reviewer-bot"}}
			original, err := json.Marshal(board)
			if err != nil {
				t.Fatal(err)
			}
			board.Workstreams[0].Review.AIReviewerAliases = test.drifted
			altered, err := json.Marshal(board)
			if err != nil {
				t.Fatal(err)
			}
			var changed atomic.Bool
			underlying := api.Handler(scenario.engine)
			deps := scenario.env.deps()
			deps.HTTP = &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/board" {
					underlying.ServeHTTP(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if changed.Load() {
					_, _ = w.Write(altered)
				} else {
					_, _ = w.Write(original)
				}
			})}}
			before := scenario.engine.LastSeq()
			peer := startMCPWith(t, deps, mcpClientOptions{elicit: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				changed.Store(true)
				return acceptMCP(ctx, req)
			}}, mcpArgs("pat", "--write")...)
			out, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "merge_pr", Arguments: scenario.args})
			if !changed.Load() {
				t.Fatal("preview did not reach confirmation")
			}
			put := strings.Contains(scenario.fake.log(t), "<-X>|<PUT>")
			if test.merges {
				if err != nil || out.IsError || !put {
					t.Fatalf("unchanged alias policy did not merge: %v %+v", err, out)
				}
				return
			}
			assertToolError(t, out, err, "conflict", 409)
			if put {
				t.Fatal("alias policy drift called MergePR")
			}
			assertNoWrite(t, scenario, before)
		})
	}
}
