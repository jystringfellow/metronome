package cli_test

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestNextPlanningBriefFromHTTPBacklog(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		fields string
	}{
		{name: "started", fields: `,"started":"Active","slices":[{"repo":"acme/app","title":"Export","criteria":["CSV"],"approvers":[]}]`},
		{name: "unstarted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			body := `{"workstream":"default","items":[{"ref":"ACME-1","title":"Export","owner":"pat"` + test.fields + `}]}`
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.serverURL()+"/v1/backlog/intake", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set(api.HeaderActor, "pat")
			request.Header.Set("Content-Type", "application/json")
			response, err := e.http.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK {
				detail, _ := io.ReadAll(response.Body)
				t.Fatalf("intake returned %s: %s", response.Status, detail)
			}
			output := e.ok("planner", "next", "--stage", "plan", "--runner", "laptop", "--json")
			var brief struct{ Item map[string]json.RawMessage }
			if err := json.Unmarshal([]byte(output), &brief); err != nil {
				t.Fatal(err)
			}
			if test.fields == "" {
				if brief.Item["started"] != nil || brief.Item["slices"] != nil {
					t.Fatal(output)
				}
				return
			}
			var specs []flow.SliceSpec
			want := []flow.SliceSpec{{Title: "Export", Repo: "acme/app", Criteria: []string{"CSV"}, Approvers: []string{}}}
			if err := json.Unmarshal(brief.Item["slices"], &specs); err != nil || !reflect.DeepEqual(specs, want) || string(brief.Item["started"]) != `"Active"` {
				t.Fatalf("unexpected brief: %s (%v)", output, err)
			}
		})
	}
}
