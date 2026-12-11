package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
)

const adoQuery = `{"queryType":"flat","queryResultType":"workItem","workItems":[{"id":1},{"id":2},{"id":3},{"id":4},{"id":5}]}`
const adoBatch = `{"count":5,"value":[{"id":1,"fields":{"System.Title":"Export","System.State":"New","System.Description":"<p>Export &quot;all&quot; &lt;records&gt;</p><p>Repo: acme/app</p>","Microsoft.VSTS.Common.AcceptanceCriteria":"<ul><li>CSV &amp; JSON</li><li>Keep &lt;tags&gt;</li></ul>","System.Tags":"tier:1; export","Microsoft.VSTS.Common.BacklogPriority":1},"relations":[{"rel":"System.LinkTypes.Dependency-Reverse","url":"https://dev.azure.com/example/_apis/wit/workItems/5"},{"rel":"System.LinkTypes.Dependency-Reverse","url":"https://dev.azure.com/example/_apis/wit/workItems/99"}]},{"id":2,"fields":{"System.Title":"Finished","System.State":"Done"}},{"id":3,"fields":{"System.Title":"Claimed","System.State":"New","System.AssignedTo":{"displayName":"rev"}}},{"id":4,"fields":{"System.Title":"Committed","System.State":"Committed"}},{"id":5,"fields":{"System.Title":"Import","System.State":"Approved"}}]}`
const adoGUID = "12345678-1234-1234-1234-123456789abc"
const adoSavedQuery = `{"id":"12345678-1234-1234-1234-123456789abc","isFolder":false,"wiql":"SELECT [System.Id] FROM WorkItems"}`

func adoArgs() []string {
	return []string{"ado", "items", "--org", "https://dev.azure.com/example/", "--project", "acme", "--query", adoGUID, "--owner", "pat"}
}

func TestADOItemsInstance(t *testing.T) {
	az := ado.AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if args[7] == "queries" {
			return []byte(adoSavedQuery), nil
		}
		if args[7] == "wiql" {
			return []byte(`{"queryResultType":"workItem","workItems":[{"id":12}]}`), nil
		}
		return []byte(`{"count":1,"value":[{"id":12,"fields":{"System.Title":"Export","System.State":"Committed","System.AssignedTo":{"uniqueName":"pat@example.com"},"System.Tags":"metronome:claimed:laptop-a"}}]}`), nil
	}}
	for _, test := range []struct {
		flags []string
		code  int
		want  string
	}{
		{[]string{"--instance", "laptop-a", "--assignee", "PAT@example.com"}, 0, "pat"},
		{[]string{"--instance", "laptop-a", "--assignee", "bot@example.com"}, 0, "pat@example.com"},
		{[]string{"--instance", "laptop-a"}, 1, "AB#12 has this instance's claim and an Assigned To; pass --assignee"},
		{[]string{"--assignee", "pat@example.com"}, 2, "--assignee requires --instance"},
		{[]string{"--instance", "A"}, 2, "--instance must be a lowercase instance name"},
	} {
		var out, notes bytes.Buffer
		if code := cli.RunWithDeps(t.Context(), append(adoArgs(), test.flags...), &out, &notes, cli.Deps{Boards: az}); code != test.code {
			t.Fatal(test.flags, code, out.String(), notes.String())
		}
		if test.code != 0 {
			if out.Len() != 0 || !strings.Contains(notes.String(), test.want) {
				t.Fatal(out.String(), notes.String())
			}
			continue
		}
		var req api.BacklogRequest
		if err := json.Unmarshal(out.Bytes(), &req); err != nil || len(req.Items) != 1 {
			t.Fatal(out.String(), err)
		}
		if item := req.Items[0]; item.Ref != "AB#12" || item.ClaimedBy != "" || item.Owner != test.want || item.OwnerDefaulted != (test.want == "pat") {
			t.Fatal(item)
		}
	}
}

func TestADOItemsRejectsMixedProjectsForBuiltIn(t *testing.T) {
	az := ado.AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
		switch args[7] {
		case "queries":
			return []byte(adoSavedQuery), nil
		case "wiql":
			return []byte(`{"queryResultType":"workItem","workItems":[{"id":1},{"id":2}]}`), nil
		case "workitemsbatch":
			return []byte(`{"count":2,"value":[{"id":1,"fields":{"System.Title":"Export","System.State":"New","System.TeamProject":"Team"}},{"id":2,"fields":{"System.Title":"Import","System.State":"New","System.TeamProject":"Other"}}]}`), nil
		default:
			t.Fatalf("unexpected az call: %q", args)
			return nil, nil
		}
	}}
	args := adoArgs()
	args[5] = "Team"
	var out, notes bytes.Buffer
	t.Setenv("METRONOME_INTAKE_PROVIDER", "ado")
	if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{Boards: az}); code == 0 || out.Len() != 0 || !strings.Contains(notes.String(), "outside the selected project") {
		t.Fatalf("built-in exit %d, stdout %q, stderr %q", code, out.String(), notes.String())
	}
	notes.Reset()
	t.Setenv("METRONOME_INTAKE_PROVIDER", "")
	if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{Boards: az}); code != 0 {
		t.Fatalf("standalone exit %d, stderr %q", code, notes.String())
	}
	var request api.IntakeRequest
	if err := json.Unmarshal(out.Bytes(), &request); err != nil || request.Items == nil || len(*request.Items) != 2 || (*request.Items)[0].Ref != "AB#1" || (*request.Items)[1].Ref != "AB#2" {
		t.Fatalf("standalone output %q: %v", out.String(), err)
	}
}

func TestADOItemsPrintsBacklogForIntake(t *testing.T) {
	e := newEnv(t)
	file := filepath.Join(e.dir, "items.wiql")
	if err := os.WriteFile(file, []byte("SELECT [System.Id] FROM WorkItems"), 0600); err != nil {
		t.Fatal(err)
	}
	args := adoArgs()
	args[6], args[7] = "--wiql", file
	var calls []string
	az := ado.AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if args[3] != "https://dev.azure.com/example" || args[9] != "project=acme" {
			t.Fatal(args)
		}
		resource := args[7]
		calls = append(calls, resource)
		if resource == "wiql" {
			return []byte(adoQuery), nil
		}
		return []byte(adoBatch), nil
	}}
	var out, stderr bytes.Buffer
	code := cli.RunWithDeps(context.Background(), args, &out, &stderr, cli.Deps{HTTP: e.http, Boards: az})
	if code != 0 || !slices.Equal(calls, []string{"wiql", "workitemsbatch"}) {
		t.Fatal(code, stderr.String(), calls)
	}
	for _, note := range []string{"AB#2 is Done", "AB#1 waits on AB#99, which is outside"} {
		if !strings.Contains(stderr.String(), note) {
			t.Fatal(stderr.String())
		}
	}
	var req api.IntakeRequest
	dec := json.NewDecoder(bytes.NewReader(out.Bytes()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Items == nil || len(*req.Items) != 4 {
		t.Fatal(out.String(), err)
	}
	items := *req.Items
	if items[0].Intent != `Export "all" <records>` || !slices.Equal(items[0].After, []string{"AB#5"}) || !slices.Equal(items[0].Slices[0].Criteria, []string{"CSV & JSON", "Keep <tags>"}) || items[1].ClaimedBy != "rev" || items[2].ClaimedBy != "state Committed" {
		t.Fatal(items)
	}
	file = filepath.Join(e.dir, "ado.json")
	if err := os.WriteFile(file, out.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	intake := []string{"intake", "--workstream", "default", "--", "cat", file}
	if result := e.ok("pat", intake...); strings.Count(result, "item_added") != 2 || !strings.Contains(result, "claimed") {
		t.Fatal(result)
	}
	if result := e.ok("pat", intake...); !strings.Contains(result, "no change") {
		t.Fatal(result)
	}
	board := e.board()
	if len(board.Items) != 2 || board.Items[0].Ref != "AB#5" || board.Items[1].Ref != "AB#1" || !slices.Equal(board.Items[1].Labels, []string{"export"}) || !slices.Equal(board.Items[1].After, []string{"AB#5"}) {
		t.Fatal(board.Items)
	}
}

func TestADOItemsFailuresAndEmpty(t *testing.T) {
	for _, test := range []struct {
		name, data, owner string
		fail              bool
		want              int
	}{
		{"empty", `{"queryResultType":"workItem","workItems":[]}`, "", false, 0},
		{"links", `{"queryResultType":"workItemLink","workItems":[]}`, "pat", false, 1},
		{"no owner", adoQuery, "", false, 1},
		{"az error", "", "pat", true, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := adoArgs()
			args[9] = test.owner
			az := ado.AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
				if test.fail {
					return nil, errors.New("az denied")
				}
				if args[7] == "queries" {
					if !slices.Contains(args, "query="+adoGUID) || !slices.Contains(args, "GET") {
						t.Fatal(args)
					}
					return []byte(adoSavedQuery), nil
				}
				if args[7] == "wiql" {
					if !slices.Contains(args, "POST") {
						t.Fatal(args)
					}
					return []byte(test.data), nil
				}
				return []byte(adoBatch), nil
			}}
			var out, stderr bytes.Buffer
			if code := cli.RunWithDeps(context.Background(), args, &out, &stderr, cli.Deps{Boards: az}); code != test.want {
				t.Fatal(code, stderr.String())
			}
			if test.want == 1 && out.Len() != 0 || test.want == 0 && strings.ReplaceAll(strings.Join(strings.Fields(out.String()), ""), " ", "") != `{"items":[]}` {
				t.Fatal(out.String())
			}
		})
	}
}

func TestADOItemsUsage(t *testing.T) {
	for _, args := range [][]string{{"ado"}, {"ado", "unknown"}, {"ado", "items"}, {"ado", "items", "--org", "bad", "--project", "acme", "--query", adoGUID}, append(adoArgs(), "--wiql", "missing"), append(adoArgs(), "--query", "bad"), append(adoArgs(), "--project", " "), append(adoArgs(), "--ready-states", "New,"), {"ado", "items", "--org", "https://dev.azure.com/example", "--project", "acme", "--wiql", "missing"}} {
		var out, stderr bytes.Buffer
		az := ado.AZ{Run: func(_ context.Context, args ...string) ([]byte, error) { t.Fatal(args); return nil, nil }}
		if code := cli.RunWithDeps(context.Background(), args, &out, &stderr, cli.Deps{Boards: az}); code != 2 || out.Len() != 0 {
			t.Fatal(args, code, out.String(), stderr.String())
		}
	}
	var out, stderr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"help"}, &out, &stderr); code != 0 || !strings.Contains(out.String(), "ado items --org URL") {
		t.Fatal(code, out.String())
	}
}

func TestADOItemsRunsAZFromPath(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "az")
	text := "#!/bin/sh\ncase \"$8\" in\nqueries) printf '%s\\n' '" + adoSavedQuery + "';;\nwiql) printf '%s\\n' '" + adoQuery + "';;\nworkitemsbatch) printf '%s\\n' '" + adoBatch + "';;\n*) exit 1;;\nesac\n"
	if err := os.WriteFile(script, []byte(text), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out, stderr bytes.Buffer
	if code := cli.Run(context.Background(), adoArgs(), &out, &stderr); code != 0 || !strings.Contains(out.String(), "AB#1") {
		t.Fatal(code, out.String(), stderr.String())
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'permission denied' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	stderr.Reset()
	if code := cli.Run(context.Background(), adoArgs(), &out, &stderr); code != 1 || out.Len() != 0 || strings.Contains(stderr.String(), "permission denied") || !strings.Contains(stderr.String(), "exit status 1") {
		t.Fatal(code, out.String(), stderr.String())
	}
}

func TestADOItemsIgnoredJSON(t *testing.T) {
	for _, marked := range []bool{false, true} {
		az := ado.AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
			switch args[7] {
			case "queries":
				return []byte(adoSavedQuery), nil
			case "wiql":
				return []byte(`{"queryResultType":"workItem","workItems":[{"id":1},{"id":2}]}`), nil
			default:
				tags := ""
				if marked {
					tags = "metronome:slice-retired:other:I2.1"
				}
				return []byte(`{"count":2,"value":[{"id":1,"fields":{"System.Title":"Parent","System.State":"New","System.WorkItemType":"Feature"}},{"id":2,"fields":{"System.Title":"Child","System.State":"New","System.WorkItemType":"Product Backlog Item","System.Tags":"` + tags + `"}}]}`), nil
			}
		}}
		var out, notes bytes.Buffer
		if code := cli.RunWithDeps(t.Context(), adoArgs(), &out, &notes, cli.Deps{Boards: az}); code != 0 {
			t.Fatal(code, notes.String())
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(out.Bytes(), &fields); err != nil {
			t.Fatal(err)
		}
		_, present := fields["ignored"]
		if present != marked {
			t.Fatal(out.String())
		}
		var req api.IntakeRequest
		if err := json.Unmarshal(out.Bytes(), &req); err != nil {
			t.Fatal(err)
		}
		count := 2
		if marked {
			count = 1
			if !slices.Equal(req.Ignored, []string{"AB#2"}) || !strings.Contains(notes.String(), "AB#2 carries a slice marker") {
				t.Fatal(out.String(), notes.String())
			}
		}
		if req.Items == nil || len(*req.Items) != count {
			t.Fatal(out.String())
		}
		// The exact producer output is accepted by the command and API consumers.
		e := newEnv(t)
		source := e.file("ado-source.json", req)
		e.ok("pat", "intake", "--workstream", "default", "--", "cat", source)
		if len(e.board().Items) != count {
			t.Fatal(e.board().Items)
		}
	}
}

func TestADOItemsCarryItemCriteria(t *testing.T) {
	az := ado.AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if args[7] == "queries" {
			return []byte(adoSavedQuery), nil
		}
		if args[7] == "wiql" {
			return []byte(`{"queryResultType":"workItem","workItems":[{"id":12},{"id":13}]}`), nil
		}
		return []byte(`{"count":2,"value":[{"id":12,"fields":{"System.Title":"Export","System.State":"New","Microsoft.VSTS.Common.AcceptanceCriteria":"<ul><li>CSV</li><li>JSON</li></ul>","Microsoft.VSTS.Common.BacklogPriority":1}},{"id":13,"fields":{"System.Title":"Import","System.State":"New","Microsoft.VSTS.Common.AcceptanceCriteria":"<p>Repo: acme/app</p><p>Reads CSV</p>","Microsoft.VSTS.Common.BacklogPriority":2}}]}`), nil
	}}
	var out, notes bytes.Buffer
	if code := cli.RunWithDeps(t.Context(), adoArgs(), &out, &notes, cli.Deps{Boards: az}); code != 0 {
		t.Fatal(code, out.String(), notes.String())
	}
	var req api.BacklogRequest
	if err := json.Unmarshal(out.Bytes(), &req); err != nil || len(req.Items) != 2 {
		t.Fatal(out.String(), err)
	}
	if first := req.Items[0]; first.Ref != "AB#12" || !slices.Equal(first.Criteria, []string{"CSV", "JSON"}) || len(first.Slices) != 0 {
		t.Fatal(first)
	}
	if second := req.Items[1]; second.Ref != "AB#13" || !slices.Equal(second.Criteria, []string{"Reads CSV"}) || len(second.Slices) != 1 || !slices.Equal(second.Slices[0].Criteria, second.Criteria) {
		t.Fatal(second)
	}
}

func TestADOItemsOverCapCriteriaKeepBatch(t *testing.T) {
	var list strings.Builder
	for index := range 51 {
		fmt.Fprintf(&list, "<li>Check %d</li>", index+1)
	}
	criteria, err := json.Marshal("<ul>" + list.String() + "</ul>")
	if err != nil {
		t.Fatal(err)
	}
	az := ado.AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if args[7] == "queries" {
			return []byte(adoSavedQuery), nil
		}
		if args[7] == "wiql" {
			return []byte(`{"queryResultType":"workItem","workItems":[{"id":12},{"id":13},{"id":14}]}`), nil
		}
		return []byte(`{"count":3,"value":[{"id":12,"fields":{"System.Title":"Export","System.State":"New","Microsoft.VSTS.Common.AcceptanceCriteria":` + string(criteria) + `,"Microsoft.VSTS.Common.BacklogPriority":1}},{"id":13,"fields":{"System.Title":"Import","System.State":"New","System.Description":"<p>Repo: acme/app</p>","Microsoft.VSTS.Common.AcceptanceCriteria":` + string(criteria) + `,"Microsoft.VSTS.Common.BacklogPriority":2}},{"id":14,"fields":{"System.Title":"Sync","System.State":"New","Microsoft.VSTS.Common.AcceptanceCriteria":"<ul><li>CSV</li></ul>","Microsoft.VSTS.Common.BacklogPriority":3}}]}`), nil
	}}
	var out, notes bytes.Buffer
	if code := cli.RunWithDeps(t.Context(), adoArgs(), &out, &notes, cli.Deps{Boards: az}); code != 0 {
		t.Fatal(code, out.String(), notes.String())
	}
	if !strings.Contains(notes.String(), "AB#12 has 51 acceptance criteria") || !strings.Contains(notes.String(), "AB#13 has 51 acceptance criteria") {
		t.Fatal(notes.String())
	}
	var req api.BacklogRequest
	if err := json.Unmarshal(out.Bytes(), &req); err != nil || len(req.Items) != 3 {
		t.Fatal(out.String(), err)
	}
	if first := req.Items[0]; first.Ref != "AB#12" || first.Criteria != nil || len(first.Slices) != 0 {
		t.Fatal(first)
	}
	if second := req.Items[1]; second.Ref != "AB#13" || second.Criteria != nil || len(second.Slices) != 1 || len(second.Slices[0].Criteria) != 51 {
		t.Fatal(second)
	}
	if third := req.Items[2]; third.Ref != "AB#14" || !slices.Equal(third.Criteria, []string{"CSV"}) {
		t.Fatal(third)
	}
	e := newEnv(t)
	source := e.file("ado-source.json", req)
	e.ok("pat", "intake", "--workstream", "default", "--", "cat", source)
	if len(e.board().Items) != 3 {
		t.Fatal(e.board().Items)
	}
}
