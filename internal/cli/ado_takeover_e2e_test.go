package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
)

func intakeTakeoverFixture(e *env, query, batch string, args ...string) {
	e.t.Helper()
	var output, notes bytes.Buffer
	deps := cli.Deps{Boards: fakeTakeoverBoards(e.t, query, batch)}
	if code := cli.RunWithDeps(e.t.Context(), append(slices.Clone(adoArgs()[:8]), args...), &output, &notes, deps); code != 0 {
		e.t.Fatal(code, notes.String())
	}
	body := strings.Replace(output.String(), "{", `{"workstream":"default",`, 1)
	request, err := http.NewRequestWithContext(e.t.Context(), http.MethodPost, e.serverURL()+"/v1/backlog/intake", strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	request.Header.Set(api.HeaderActor, "pat")
	request.Header.Set("Content-Type", "application/json")
	response, err := e.http.Do(request)
	if err != nil {
		e.t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(response.Body)
		e.t.Fatalf("intake returned %s: %s", response.Status, detail)
	}
}

func TestADOTakeoverAdoptionAndPlanning(t *testing.T) {
	e := newEnv(t)
	query := `{"queryResultType":"workItem","workItems":[{"id":12},{"id":13}]}`
	batch := `{"count":2,"value":[
		{"id":12,"fields":{"System.Title":"Export","System.State":"Active","System.AssignedTo":{"uniqueName":"pat@example.com"}},"relations":[{"rel":"Hyperlink","url":"https://github.com/acme/app/pull/12"}]},
		{"id":13,"fields":{"System.Title":"Import","System.State":"Active","System.AssignedTo":{"uniqueName":"pat@example.com"},"System.Description":"<p>Repo: acme/app</p>"}}
	]}`
	intakeTakeoverFixture(e, query, batch, "--take-assigned", "pat@example.com")
	if output, code := e.adoptionCommand(adoptionPRs{12: adoptablePR()}, "poll"); code != 0 || !strings.Contains(output, "acme/app#12 adopted") {
		t.Fatal(code, output)
	}
	board := e.board()
	if len(board.Items) != 2 || board.Items[0].Ref != "AB#12" || board.Items[0].Owner != "pat@example.com" || board.Items[0].Started != "" || len(board.Slices) != 1 || board.Slices[0].PR == nil || board.Slices[0].PR.Number != 12 {
		t.Fatal(board)
	}
	output := e.ok("planner", "next", "--stage", "plan", "--runner", "laptop", "--json")
	var brief struct {
		Claim struct {
			Stage string
			RunID string `json:"run_id"`
		}
		Item struct{ Ref, Started, Owner string }
	}
	if err := json.Unmarshal([]byte(output), &brief); err != nil || brief.Claim.Stage != "plan" || brief.Claim.RunID == "" || brief.Item.Ref != "AB#13" || brief.Item.Started != "Active" || brief.Item.Owner != "pat@example.com" {
		t.Fatal(output, err)
	}
}

func TestADOTakeoverUpdatesAlreadyImportedReadyItem(t *testing.T) {
	e := newEnv(t)
	ready := strings.Replace(activeItem, `"Active"`, `"New"`, 1)
	unassigned := strings.Replace(ready, `,"System.AssignedTo":{"uniqueName":"pat@example.com","displayName":"Pat"}`, "", 1)
	intakeTakeoverFixture(e, takeoverQuery, unassigned, "--owner", "pat@example.com")
	first := e.board().Items
	if len(first) != 1 || first[0].Status != flow.ItemReady || first[0].Takeover != nil {
		t.Fatal(first)
	}
	intakeTakeoverFixture(e, takeoverQuery, ready, "--take-assigned", "pat@example.com")
	updated := e.board().Items
	if len(updated) != 1 || updated[0].ID != first[0].ID || updated[0].Status != flow.ItemReady || updated[0].Takeover == nil || *updated[0].Takeover != (flow.Takeover{Assignee: "pat@example.com", State: "New"}) || updated[0].Started != "" {
		t.Fatal(updated)
	}
}
