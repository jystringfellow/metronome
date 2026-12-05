package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func waitForSourceAdoptIntake(t *testing.T, client api.Client, name string) {
	t.Helper()
	waitFor(t, func() bool {
		return slices.ContainsFunc(notionGet[api.Board](t, client, "/v1/board").Loops, func(loop supervise.LoopStatus) bool {
			return loop.Target == name && loop.Kind == "intake" && loop.State == "healthy"
		})
	})
}

func waitForSourceReplacement(ctx context.Context, _ time.Duration) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestSourceAdoptCLIWithGitHubAndAzurePublishers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("EXAMPLE_TEST_BIN", os.Args[0])
	t.Setenv("EXAMPLE_FIXTURES", dir)
	t.Setenv("METRONOME_TEST_HELPER", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	for command, provider := range map[string]string{"gh": "fake-gh", "az": "fake-az"} {
		if err := os.WriteFile(filepath.Join(dir, command), []byte("#!/bin/sh\nexec \"$EXAMPLE_TEST_BIN\" "+provider+" \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	profiles := []instance.Connector{
		{Name: "issues", Kind: "github", Instance: "hosted", Assignee: "team", Repos: []string{"acme/app"}, Projects: []string{"acme/3"}},
		{Name: "boards", Kind: "ado", Instance: "boards", Org: "https://dev.azure.com/example", Assignee: "team@example.com",
			Projects: []string{"Team"}, StateMap: instance.StateMap{Flat: map[string]string{"claimed": "In Progress"}}},
	}
	config := map[string]any{"version": 1, "actor": "operator", "operators": []string{"operator"}, "connectors": profiles,
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}}}
	client, _, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), config,
		cli.Deps{Self: []string{os.Args[0], "paired-metronome"}, Wait: waitForSourceReplacement})
	operator := client
	operator.Actor = "operator"
	notionPost(t, client, "/v1/backlog/sync", api.BacklogRequest{Items: []flow.BacklogItem{
		{Ref: "acme/app#1", Title: "GitHub", Owner: "owner"}, {Ref: "AB#10", Title: "Azure", Owner: "owner"},
	}})
	for _, id := range []string{"I1", "I2"} {
		notionPlanItem(t, client, id)
	}
	for _, test := range []struct {
		name, command, ref, item string
		params                   []string
	}{
		{"github", "issues", "acme/app#1", "I1", []string{"--param", "repo=acme/app", "--param", "project=acme/3"}},
		{"azure", "boards", "AB#10", "I2", []string{"--param", "project=Team", "--param", "query=12345678-1234-1234-1234-123456789abc"}},
	} {
		args := []string{"source", "add", "default", test.name, "--command", test.command, "--every", "1h", "--param", "owner=owner"}
		runLoopCLI(t, operator, 0, append(args, test.params...)...)
		waitForSourceAdoptIntake(t, client, test.name)
		var adoption flow.SourceAdoptResult
		output := runLoopCLI(t, operator, 0, "source", "adopt", "default", test.name, "--json", test.ref)
		if err := json.Unmarshal([]byte(output), &adoption); err != nil || len(adoption.Events) != 1 || adoption.Moves[0].ItemID != test.item {
			t.Fatalf("unexpected adoption: %s, %v", output, err)
		}
		notionPost(t, client, "/v1/claims", api.ClaimRequest{Workstream: "default", RunnerID: "team", SliceID: test.item + ".1"})
		runLoopCLI(t, operator, 0, "source", "set", "default", test.name, "--every", "2h")
		waitFor(t, func() bool {
			for _, event := range notionGet[[]flow.Event](t, client, "/v1/events") {
				if event.Type == flow.EvPublisherAdvanced && strings.Contains(string(event.Data), `"publisher":"`+test.name+`"`) {
					return true
				}
			}
			return false
		})
	}
	githubStatus, err := os.ReadFile(filepath.Join(dir, "app-1-status"))
	if err != nil || string(githubStatus) != "In progress" {
		t.Fatalf("GitHub claim was not published: %s, %v", githubStatus, err)
	}
	azureItem, err := os.ReadFile(filepath.Join(dir, "azure-10.json"))
	if err != nil || !strings.Contains(string(azureItem), `"System.State":"In Progress"`) {
		t.Fatalf("Azure claim was not published: %s, %v", azureItem, err)
	}
	file, err := os.Open(filepath.Join(dir, "rounds"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	var published []string
	for decoder.More() {
		var round connectorRound
		if err := decoder.Decode(&round); err != nil {
			t.Fatal(err)
		}
		for _, record := range round.Batch {
			if record.AdoptedSeq == 0 || record.Seq <= record.AdoptedSeq || (record.Transition != "claimed" && record.Transition != "executing") {
				t.Fatalf("publisher replayed work from before adoption: %+v", record)
			}
			if record.Transition == "claimed" {
				published = append(published, record.Ref)
			}
		}
	}
	if !slices.Equal(published, []string{"acme/app#1", "AB#10"}) {
		t.Fatalf("unexpected published claims: %v", published)
	}
}

func TestSourceAdoptCLIWithNotionPendingRoundTrip(t *testing.T) {
	const other = "00000000-0000-0000-0000-000000000009"
	dir := t.TempDir()
	t.Setenv("METRONOME_TEST_HELPER", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv(notionBearerEnv, notionToken)
	var lock sync.Mutex
	var queries int
	var patches []string
	live := "ready"
	returnFirst := true
	t.Setenv("METRONOME_TEST_NOTION_URL", notionServer(t, func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "GET /data_sources/" + notionSource:
			fmt.Fprint(w, notionSchema)
		case "POST /data_sources/" + notionSource + "/query":
			queries++
			rows := notionRow(other, live)
			if returnFirst {
				rows = notionRow(notionPage, "ready") + "," + rows
			}
			fmt.Fprint(w, notionList(rows))
		case "GET /pages/" + notionPage + "/properties/title", "GET /blocks/" + notionPage + "/children",
			"GET /pages/" + other + "/properties/title", "GET /blocks/" + other + "/children":
			fmt.Fprint(w, notionList(""))
		case "GET /pages/" + notionPage:
			fmt.Fprint(w, notionRow(notionPage, "ready"))
		case "GET /pages/" + other:
			fmt.Fprint(w, notionRow(other, live))
		case "PATCH /pages/" + notionPage:
			patches = append(patches, notionPage)
			w.WriteHeader(400)
		case "PATCH /pages/" + other:
			patches = append(patches, other)
			live = "progress"
			fmt.Fprint(w, notionRow(other, live))
		default:
			t.Errorf("unexpected Notion request: %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	config := map[string]any{"version": 1, "actor": "operator", "operators": []string{"operator"},
		"connectors": []instance.Connector{notionConnector(true)}, "workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}}}
	client, log, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), config,
		cli.Deps{Self: []string{os.Args[0], "notion-metronome"}, Wait: waitForSourceReplacement})
	operator := client
	operator.Actor = "operator"
	refs := []string{"notion:" + notionPage, "notion:" + other}
	notionPost(t, client, "/v1/backlog/sync", api.BacklogRequest{Items: []flow.BacklogItem{
		{Ref: refs[0], Title: "First", Owner: "owner"}, {Ref: refs[1], Title: "Second", Owner: "owner"},
	}})
	notionPlanItem(t, client, "I1")
	notionPlanItem(t, client, "I2")
	for _, name := range []string{"alpha", "beta"} {
		runLoopCLI(t, operator, 0, "source", "add", "default", name, "--command", "notion-profile", "--every", "1h",
			"--param", "database="+notionSource, "--param", "ready_statuses=Ready", "--param", "owner=owner")
		waitForSourceAdoptIntake(t, client, name)
	}
	events := func() []flow.Event { return notionGet[[]flow.Event](t, client, "/v1/events") }
	cursor := func() flow.PublisherCursor {
		var cursor flow.PublisherCursor
		for _, event := range events() {
			if event.Type != flow.EvPublisherAdvanced {
				continue
			}
			var payload struct {
				Publisher string
				flow.PublisherCursor
			}
			if err := json.Unmarshal(event.Data, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Publisher == "alpha" {
				cursor = payload.PublisherCursor
			}
		}
		return cursor
	}
	queryCount := func() int { lock.Lock(); defer lock.Unlock(); return queries }
	before, calls := events(), queryCount()
	runLoopCLI(t, client, 1, "source", "adopt", "default", "alpha", refs[0])
	runLoopCLI(t, operator, 2, "--request-id=", "source", "adopt", "default", "alpha", refs[0])
	runLoopCLI(t, operator, 1, "source", "adopt", "default", "alpha", "missing")
	if queryCount() != calls || !reflect.DeepEqual(before, events()) {
		t.Fatal("refused command ran the source or wrote events")
	}
	lock.Lock()
	returnFirst = false
	lock.Unlock()
	runLoopCLI(t, operator, 1, "source", "adopt", "default", "alpha", refs[1], refs[0])
	if !reflect.DeepEqual(before, events()) {
		t.Fatal("membership refusal wrote events")
	}
	lock.Lock()
	returnFirst = true
	lock.Unlock()
	if out := runLoopCLI(t, operator, 0, "source", "adopt", "default", "alpha", "--dry-run", refs[0]); !strings.Contains(out, "would adopt "+refs[0]) || !reflect.DeepEqual(before, events()) {
		t.Fatalf("bad dry-run: %s", out)
	}
	var result flow.SourceAdoptResult
	if out := runLoopCLI(t, operator, 0, "source", "adopt", "default", "alpha", "--json", refs[0], refs[1]); json.Unmarshal([]byte(out), &result) != nil || len(result.Events) != 2 {
		t.Fatalf("bad apply: %s", out)
	}
	if current := cursor(); current.Seq != 0 || current.State != nil {
		t.Fatalf("adoption replayed planning transitions: %+v", current)
	}
	claim := func(id string) {
		notionPost(t, client, "/v1/claims", api.ClaimRequest{Workstream: "default", RunnerID: "team", SliceID: id + ".1"})
	}
	claim("I1")
	runLoopCLI(t, operator, 0, "source", "set", "default", "alpha", "--every", "2h")
	waitFor(t, func() bool { return strings.Contains(string(cursor().State), `"t":`) })
	pending := cursor()
	if pending.Seq != 0 || !strings.Contains(string(pending.State), strings.ReplaceAll(notionPage, "-", "")) {
		t.Fatalf("failed round did not commit pending state: %+v", pending)
	}
	for _, name := range []string{"beta", "alpha"} {
		runLoopCLI(t, operator, 0, "source", "adopt", "default", name, refs[0])
	}
	claim("I2")
	runLoopCLI(t, operator, 0, "source", "set", "default", "alpha", "--every", "3h")
	waitFor(t, func() bool { return cursor().Seq > 0 })
	current := cursor()
	if strings.Contains(string(current.State), strings.ReplaceAll(notionPage, "-", "")) || strings.Contains(string(current.State), `"t":`) || !strings.Contains(log.String(), "pending status write retired") {
		t.Fatalf("obsolete status was not retired: %+v; %s", current, log.String())
	}
	lock.Lock()
	defer lock.Unlock()
	if !slices.Equal(patches, []string{notionPage, other}) {
		t.Fatalf("unexpected patched pages: %v", patches)
	}
}
