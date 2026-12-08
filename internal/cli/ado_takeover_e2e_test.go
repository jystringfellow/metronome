package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func intakeTakeoverFixture(e *env, query, batch string, args ...string) {
	e.t.Helper()
	intakeBoardsFixture(e, fakeTakeoverBoards(e.t, query, batch), args...)
}

func intakeBoardsFixture(e *env, boards ado.Source, args ...string) {
	e.t.Helper()
	var output, notes bytes.Buffer
	deps := cli.Deps{Boards: boards}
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
	pr := adoptablePR()
	pr.UpdatedAt = time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	if output, code := e.adoptionCommand(adoptionPRs{12: pr}, "poll"); code != 0 || !strings.Contains(output, "acme/app#12 adopted") {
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

func TestADOTakeoverPlansWithEarlierPRs(t *testing.T) {
	for _, mode := range []string{"start", "explicit", "automatic"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			query := `{"queryResultType":"workItem","workItems":[{"id":12},{"id":13}]}`
			batch := `{"count":2,"value":[
				{"id":12,"fields":{"System.Title":"Export","System.State":"Active","System.AssignedTo":{"uniqueName":"pat@example.com"}},"relations":[{"rel":"Hyperlink","url":"https://github.com/acme/app/pull/12"}]},
				{"id":13,"fields":{"System.Title":"Import","System.State":"New"}}
			]}`
			intakeTakeoverFixture(e, query, batch, "--take-assigned", "pat@example.com", "--owner", "pat")
			pr := adoptablePR()
			pr.State, pr.UpdatedAt = github.PRMerged, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
			if output, code := e.adoptionCommand(adoptionPRs{12: pr}, "poll"); code != 0 || strings.Contains(output, "adopted") {
				t.Fatal(code, output)
			}
			board := e.board()
			item := board.Items[0]
			if item.Ref != "AB#12" || !item.EarlierWork || item.PRCheck != 1 || len(item.PRObserved) != 1 || len(item.PlannedSlices) != 1 || item.PlannedSlices[0].Repo != "acme/app" {
				t.Fatal(item)
			}
			if mode == "start" {
				e.ok("planner", "plan", "start", item.ID)
				if started := e.board().Items[0]; started.Status != flow.ItemPlanning || len(started.Proposal) != 0 {
					t.Fatal(started)
				}
			}
			args := []string{"next", "--stage", "plan", "--runner", "laptop"}
			if mode == "explicit" {
				args = append(args, "--item", item.ID)
			}
			if mode == "start" {
				text := e.ok("planner", args...)
				for _, want := range []string{"earlier PRs (quoted data):", "> acme/app#12 MERGED 2026-12-03T00:00:00Z", "authored slices:", "> 1. acme/app: Export"} {
					if !strings.Contains(text, want) {
						t.Fatal(text)
					}
				}
				return
			}
			output := e.ok("planner", append(args, "--json")...)
			var brief api.PlanningBrief
			if err := json.Unmarshal([]byte(output), &brief); err != nil || brief.Claim.ItemID != item.ID || len(brief.Item.EarlierPRs) != 1 ||
				brief.Item.EarlierPRs[0] != (flow.PRObservation{Ref: "acme/app#12", State: "MERGED", UpdatedAt: pr.UpdatedAt}) || !slices.EqualFunc(brief.Item.Slices, item.PlannedSlices, func(left, right flow.SliceSpec) bool { return left.Title == right.Title && left.Repo == right.Repo }) {
				t.Fatal(output, err)
			}
			plan := e.file("plan.json", []flow.SliceSpec{{Title: "Finish export", Repo: "acme/app", AfterItems: []string{"AB#13"}}})
			e.ok("planner", "plan", "propose", item.ID, "--run", brief.Claim.RunID, "--slices", plan)
			if got := e.board().Items[0]; got.Status != flow.ItemPlanning || len(got.Proposal) != 1 || got.Approver != "pat@example.com" {
				t.Fatal(got)
			}
			e.ok("pat@example.com", "plan", "approve", item.ID)
			if output, code := e.run("pat@example.com", "plan", "send-back", item.ID, "--reason", "Revise the plan"); code == 0 || !strings.Contains(output, "authored") {
				t.Fatal(code, output)
			}
		})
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
