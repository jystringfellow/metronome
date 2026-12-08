package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func appendConnectorLog(name string, value any) error {
	file, err := os.OpenFile(filepath.Join(os.Getenv("EXAMPLE_FIXTURES"), name), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	return json.NewEncoder(file).Encode(value)
}

func connectorArg(args []string, prefix string) string {
	for _, arg := range args {
		if value, ok := strings.CutPrefix(arg, prefix); ok {
			return value
		}
	}
	return ""
}

type connectorRound struct {
	Target   string
	Kind     string
	Snapshot []flow.Item
	Batch    []flow.Transition
	// Args, Board and Config record a publish invocation's argv, METRONOME_BOARD_URL and
	// METRONOME_PUBLISHER_CONFIG (HasBoard and HasConfig when each was set at all).
	Args      []string
	Board     string
	HasBoard  bool
	Config    string
	HasConfig bool
}

func pairedMetronome(args []string) (int, error) {
	if os.Getenv("EXAMPLE_CHECK_APP_SCOPE") != "" && args[0] == "github" {
		want := "app-read-fixture"
		if args[1] == "publish" {
			want = "app-fixture"
		}
		if os.Getenv("GH_TOKEN") != want {
			return 0, fmt.Errorf("unexpected token scope")
		}
	}
	round := connectorRound{Kind: args[1], Target: connectorArg(args, "--repo=")}
	assignee := "team"
	if args[0] == "ado" {
		round.Target = connectorArg(args, "--project=")
		assignee = "team@example.com"
	} else if args[1] == "publish" {
		round.Target = os.Getenv("METRONOME_PUBLISHER_REPO")
	}
	if connectorArg(args, "--assignee=") != assignee {
		return 0, fmt.Errorf("unexpected %s %s assignee", args[0], args[1])
	}
	if round.Target == "acme/lib" {
		lock, err := os.Open(filepath.Join(os.Getenv("EXAMPLE_FIXTURES"), "writer-lock"))
		if err != nil {
			return 0, err
		}
		defer lock.Close()
		if err := tryLockShared(lock); err != nil {
			return 0, appendConnectorLog("overlap", round.Target)
		}
	}
	deps := cli.Deps{}
	if args[1] == "publish" {
		round.Args = args
		round.Board, round.HasBoard = os.LookupEnv("METRONOME_BOARD_URL")
		round.Config, round.HasConfig = os.LookupEnv("METRONOME_PUBLISHER_CONFIG")
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return 0, err
		}
		deps.Stdin = bytes.NewReader(data)
		for encoded := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
			if len(encoded) == 0 {
				// An idle housekeeping round has an empty batch.
				continue
			}
			var record flow.Transition
			if err := json.Unmarshal(encoded, &record); err != nil {
				return 0, err
			}
			round.Batch = append(round.Batch, record)
		}
	} else {
		var snapshot struct{ Items []flow.Item }
		data, err := os.ReadFile(os.Getenv("METRONOME_ITEMS"))
		if err != nil {
			return 0, err
		}
		if err := json.Unmarshal(data, &snapshot); err != nil {
			return 0, err
		}
		round.Snapshot = snapshot.Items
	}
	if err := appendConnectorLog("rounds", round); err != nil {
		return 0, err
	}
	code := cli.RunWithDeps(context.Background(), args, os.Stdout, os.Stderr, deps)
	if code != 0 && slices.ContainsFunc(round.Batch, func(record flow.Transition) bool {
		return record.Ref == "acme/app#4"
	}) && fileExists(filepath.Join(os.Getenv("EXAMPLE_FIXTURES"), "writer-blocked")) {
		return code, os.WriteFile(filepath.Join(os.Getenv("EXAMPLE_FIXTURES"), "writer-returned"), nil, 0600)
	}
	return code, nil
}

func fakeConnectorProvider(provider string, args []string) (int, error) {
	if err := appendConnectorLog("calls", append([]string{provider}, args...)); err != nil {
		return 0, err
	}
	if provider == "fake-az" {
		return fakePairedADO(args)
	}
	return fakePairedGitHub(args)
}

func fakePairedGitHub(args []string) (int, error) {
	if slices.Equal(args, []string{"api", "user", "--jq", ".login"}) {
		fmt.Fprintln(os.Stderr, "signed-in login unavailable for a GitHub App")
		return 1, nil
	}
	dir := os.Getenv("EXAMPLE_FIXTURES")
	query := connectorArg(args, "query=")
	if strings.Contains(query, "closedByPullRequestsReferences") {
		fmt.Fprintln(os.Stdout, `{"data":{"repository":{"issues":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}`)
		return 0, nil
	}
	if strings.Contains(query, "ProjectV2ItemFieldNumberValue") {
		fmt.Fprintln(os.Stdout, `{"data":{"repositoryOwner":{"projectV2":{"field":{"__typename":"ProjectV2Field","dataType":"NUMBER"},"items":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`)
		return 0, nil
	}
	statusPath := filepath.Join(dir, "app-1-status")
	repo := "app"
	if slices.Contains(args, "acme/lib") || connectorArg(args, "repos/acme/lib/") != "" {
		repo = "lib"
	}
	path := connectorArg(args, "repos/acme/"+repo+"/issues")
	marker := func(number int) string { return filepath.Join(dir, fmt.Sprintf("%s-%d-claim", repo, number)) }
	assignee := func(number int) string { return filepath.Join(dir, fmt.Sprintf("%s-%d-assignee", repo, number)) }
	issue := func(number int) map[string]any {
		labels, people := []map[string]string{}, []map[string]string{}
		if fileExists(marker(number)) {
			labels = append(labels, map[string]string{"name": "metronome:claimed:hosted"})
		}
		if number == 3 {
			labels = append(labels, map[string]string{"name": "metronome:claimed:foreign"})
		}
		if fileExists(assignee(number)) {
			people = append(people, map[string]string{"login": "team"})
		}
		if repo == "app" && number == 2 && fileExists(filepath.Join(dir, "app-2-source-owner")) {
			people = append(people, map[string]string{"login": "owner"})
		}
		state := "open"
		if fileExists(filepath.Join(dir, fmt.Sprintf("%s-%d-closed", repo, number))) {
			state = "closed"
		}
		return map[string]any{"number": number, "title": "Example", "state": state, "labels": labels, "assignees": people}
	}
	if strings.Contains(query, "ProjectV2SingleSelectField") {
		if !slices.Contains(args, "owner=acme") || !slices.Contains(args, "number=3") {
			return 0, fmt.Errorf("unexpected GitHub Project target")
		}
		status, _ := os.ReadFile(statusPath)
		if len(status) == 0 {
			status = []byte("Ready")
		}
		issue := issue(1)
		fmt.Fprintf(os.Stdout, `{"data":{"repositoryOwner":{"projectV2":{"id":"project","field":{"__typename":"ProjectV2SingleSelectField","id":"field","options":[{"id":"r","name":"Ready"},{"id":"p","name":"In progress"},{"id":"v","name":"In review"},{"id":"d","name":"Done"}]},"items":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"app-1","content":{"__typename":"Issue","number":1,"state":%q,"repository":{"nameWithOwner":"acme/app"},"labels":{"nodes":`, issue["state"])
		if err := json.NewEncoder(os.Stdout).Encode(issue["labels"]); err != nil {
			return 0, err
		}
		fmt.Fprint(os.Stdout, `},"assignees":{"nodes":`)
		if err := json.NewEncoder(os.Stdout).Encode(issue["assignees"]); err != nil {
			return 0, err
		}
		fmt.Fprintf(os.Stdout, `}},"fieldValueByName":{"name":%q}}]}}}}}`, status)
		return 0, nil
	}
	if strings.Contains(query, "updateProjectV2ItemFieldValue") {
		status := map[string]string{"r": "Ready", "p": "In progress", "v": "In review", "d": "Done"}[connectorArg(args, "option=")]
		if status == "" || !slices.Contains(args, "project=project") || !slices.Contains(args, "item=app-1") {
			return 0, fmt.Errorf("unexpected GitHub Project write")
		}
		fmt.Fprintln(os.Stdout, `{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"app-1"}}}}`)
		return 0, os.WriteFile(statusPath, []byte(status), 0600)
	}
	if strings.HasPrefix(path, "?") {
		issues := []any{issue(1), issue(2), issue(3)}
		if repo == "app" && fileExists(filepath.Join(dir, "include-four")) {
			issues = append(issues, issue(4), issue(5))
		}
		return 0, json.NewEncoder(os.Stdout).Encode(issues)
	}
	if len(args) > 2 && args[0] == "label" && args[1] == "create" && args[2] == "metronome:claimed:hosted" {
		return 0, nil
	}
	var number int
	var resource string
	if n, _ := fmt.Sscanf(path, "/%d/%s", &number, &resource); n == 0 {
		return 0, fmt.Errorf("unexpected gh call: %v", args)
	}
	switch {
	case resource == "comments" && slices.Contains(args, "--paginate"):
		fmt.Fprintln(os.Stdout, `[]`)
	case slices.Contains(args, "PATCH") && slices.Contains(args, "state=closed"):
		return 0, os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%d-closed", repo, number)), nil, 0600)
	case resource == "comments":
	case resource == "":
		return 0, json.NewEncoder(os.Stdout).Encode(issue(number))
	case resource == "labels" && slices.Contains(args, "labels[]=metronome:claimed:hosted"):
		if number == 4 && fileExists(filepath.Join(dir, "writer-fifo")) {
			lock, err := os.Open(filepath.Join(dir, "writer-lock"))
			if err != nil {
				return 0, err
			}
			defer lock.Close()
			if err := tryLockExclusive(lock); err != nil {
				return 0, err
			}
			signal.Ignore(syscall.SIGTERM)
			if err := os.WriteFile(filepath.Join(dir, "writer-blocked"), nil, 0600); err != nil {
				return 0, err
			}
			fifo, err := os.Open(filepath.Join(dir, "writer-fifo"))
			if err != nil {
				return 0, err
			}
			fifo.Close()
		}
		if fileExists(filepath.Join(dir, "fail-gh")) {
			return 1, nil
		}
		return 0, os.WriteFile(marker(number), nil, 0600)
	case resource == "labels/metronome:claimed:hosted" && slices.Contains(args, "DELETE"):
		return 0, os.Remove(marker(number))
	case resource == "assignees" && slices.Contains(args, "assignees[]=team"):
		if slices.Contains(args, "DELETE") {
			return 0, os.Remove(assignee(number))
		}
		return 0, os.WriteFile(assignee(number), nil, 0600)
	default:
		return 0, fmt.Errorf("unexpected gh call: %v", args)
	}
	return 0, nil
}

type fakeAzureItem struct {
	ID        int            `json:"id"`
	Rev       int            `json:"rev"`
	Fields    map[string]any `json:"fields"`
	Relations []any          `json:"relations,omitempty"`
}

var fakeTagLiteral = regexp.MustCompile(`\[System.Tags\] CONTAINS '((?:''|[^'])*)'`)

func fakePairedADO(args []string) (int, error) {
	if !slices.Contains(args, "https://dev.azure.com/example") || !slices.Contains(args, "project=Team") {
		return 0, fmt.Errorf("unexpected Azure target: %v", args)
	}
	dir := os.Getenv("EXAMPLE_FIXTURES")
	statePath := func(id int) string { return filepath.Join(dir, fmt.Sprintf("azure-%d.json", id)) }
	item := func(id int) fakeAzureItem {
		if data, err := os.ReadFile(statePath(id)); err == nil {
			var stored fakeAzureItem
			if json.Unmarshal(data, &stored) == nil {
				return stored
			}
		}
		fields := map[string]any{"System.TeamProject": "Team", "System.Title": "Example", "System.State": "New", "System.Tags": ""}
		if id == 11 {
			fields["System.Tags"] = "metronome:claimed:boards"
		} else if id == 12 {
			fields["System.Tags"] = "metronome:claimed:foreign"
		}
		return fakeAzureItem{ID: id, Rev: 1, Fields: fields}
	}
	request := func(dst any) error {
		data, err := os.ReadFile(args[slices.Index(args, "--in-file")+1])
		if err != nil {
			return err
		}
		return json.Unmarshal(data, dst)
	}
	switch args[slices.Index(args, "--resource")+1] {
	case "queries":
		fmt.Fprintln(os.Stdout, `{"isFolder":false,"wiql":"SELECT [System.Id] FROM WorkItems"}`)
		return 0, nil
	case "wiql":
		var body struct{ Query string }
		if err := request(&body); err != nil {
			return 0, err
		}
		if literals := fakeTagLiteral.FindAllStringSubmatch(body.Query, -1); len(literals) > 0 {
			// Child marker lookups search the created children's tags.
			ids := []map[string]int{}
			files, _ := filepath.Glob(filepath.Join(dir, "azure-*.json"))
			for _, file := range files {
				var id int
				if _, err := fmt.Sscanf(filepath.Base(file), "azure-%d.json", &id); err != nil || id < 100 {
					continue
				}
				tags, _ := item(id).Fields["System.Tags"].(string)
				if slices.ContainsFunc(literals, func(literal []string) bool {
					return strings.Contains(strings.ToLower(tags), strings.ToLower(strings.ReplaceAll(literal[1], "''", "'")))
				}) {
					ids = append(ids, map[string]int{"id": id})
				}
			}
			return 0, json.NewEncoder(os.Stdout).Encode(map[string]any{"queryResultType": "workItem", "workItems": ids})
		}
		fmt.Fprintln(os.Stdout, `{"queryResultType":"workItem","workItems":[{"id":10},{"id":11},{"id":12}]}`)
		return 0, nil
	case "workitemtypefields":
		fmt.Fprintln(os.Stdout, `{"value":[]}`)
		return 0, nil
	case "workitemsbatch":
		var batch struct{ IDs []int }
		if err := request(&batch); err != nil {
			return 0, err
		}
		values := make([]fakeAzureItem, 0, len(batch.IDs))
		for _, id := range batch.IDs {
			values = append(values, item(id))
		}
		return 0, json.NewEncoder(os.Stdout).Encode(map[string]any{"count": len(values), "value": values})
	case "workitemtypes":
		switch connectorArg(args, "type=") {
		case "Feature":
			fmt.Fprintln(os.Stdout, `{"name":"Feature","states":[{"name":"New"},{"name":"In Progress"},{"name":"Done"}]}`)
		case "Product Backlog Item":
			fmt.Fprintln(os.Stdout, `{"name":"Product Backlog Item","states":[{"name":"New"},{"name":"Committed"},{"name":"Done"}],"transitions":{"New":[{"to":"Committed"}]}}`)
		case "Task":
			fmt.Fprintln(os.Stdout, `{"name":"Task","states":[{"name":"New"},{"name":"In Progress"},{"name":"Done"}]}`)
		default:
			return 0, fmt.Errorf("unexpected metadata request")
		}
		return 0, nil
	case "workitems":
		var id int
		fmt.Sscanf(connectorArg(args, "id="), "%d", &id)
		method := args[slices.Index(args, "--http-method")+1]
		if method == "GET" {
			if !fileExists(statePath(id)) {
				return 1, nil
			}
			return 0, json.NewEncoder(os.Stdout).Encode(item(id))
		}
		var patch []struct {
			Path, Op string
			Value    any
		}
		if err := request(&patch); err != nil {
			return 0, err
		}
		save := func(updated fakeAzureItem) (int, error) {
			data, err := json.Marshal(updated)
			if err != nil {
				return 0, err
			}
			temp := statePath(updated.ID) + ".tmp"
			if err := os.WriteFile(temp, data, 0600); err != nil {
				return 0, err
			}
			if err := os.Rename(temp, statePath(updated.ID)); err != nil {
				return 0, err
			}
			return 0, json.NewEncoder(os.Stdout).Encode(updated)
		}
		relations := func(updated *fakeAzureItem) {
			for _, change := range patch {
				if change.Path == "/relations/-" {
					updated.Relations = append(updated.Relations, change.Value)
				} else if index, ok := strings.CutPrefix(change.Path, "/relations/"); ok && change.Op == "remove" {
					var n int
					fmt.Sscanf(index, "%d", &n)
					updated.Relations = slices.Delete(updated.Relations, n, n+1)
				}
			}
		}
		if method == "POST" {
			// Child creation: IDs start at 101 in creation order.
			files, _ := filepath.Glob(filepath.Join(dir, "azure-1??.json"))
			created := fakeAzureItem{ID: 101 + len(files), Rev: 1, Fields: map[string]any{"System.TeamProject": "Team", "System.WorkItemType": connectorArg(args, "type=$"), "System.State": "New"}}
			for _, change := range patch {
				if key, ok := strings.CutPrefix(change.Path, "/fields/"); ok {
					created.Fields[key] = change.Value
				}
			}
			relations(&created)
			if err := appendConnectorLog("creates", created); err != nil {
				return 0, err
			}
			return save(created)
		}
		if err := appendConnectorLog("patches", struct {
			ID    int
			Patch any
		}{id, patch}); err != nil {
			return 0, err
		}
		updated := item(id)
		if patch[0].Op != "test" || patch[0].Path != "/rev" || patch[0].Value != float64(updated.Rev) {
			return 0, fmt.Errorf("missing revision guard")
		}
		for _, change := range patch {
			if change.Path != "/fields/System.State" {
				continue
			}
			if updated.Fields["System.WorkItemType"] == "Feature" && change.Value == "Committed" || id == 10 && fileExists(filepath.Join(dir, "deny-state")) {
				return 7, nil
			}
		}
		if id == 10 && fileExists(filepath.Join(dir, "fail-fallback")) {
			return 8, nil
		}
		for _, change := range patch {
			if key, ok := strings.CutPrefix(change.Path, "/fields/"); ok {
				if key == "System.AssignedTo" {
					if change.Value == "" {
						delete(updated.Fields, key)
					} else {
						updated.Fields[key] = map[string]any{"uniqueName": change.Value}
					}
				} else {
					updated.Fields[key] = change.Value
				}
			}
		}
		relations(&updated)
		updated.Rev++
		return save(updated)
	}
	return 0, fmt.Errorf("unexpected az call: %v", args)
}

func TestGitHubIssuesIntakeOnlyConnectorAssignee(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("EXAMPLE_TEST_BIN", os.Args[0])
	t.Setenv("EXAMPLE_FIXTURES", dir)
	t.Setenv("METRONOME_TEST_HELPER", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\nexec \"$EXAMPLE_TEST_BIN\" fake-gh \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"app-2-claim", "app-2-assignee"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	config := instance.Config{Connectors: []instance.Connector{
		{Name: "issues", Kind: "github", Instance: "hosted", Assignee: "team", Repos: []string{"acme/app"}},
	}}
	policy, err := config.LoopPolicy(nil, true)
	if err != nil {
		t.Fatal(err)
	}
	source, err := policy.ResolveSource("default", "gh", "issues", map[string]string{"repo": "acme/app", "owner": "owner"})
	if err != nil {
		t.Fatal(err)
	}
	var out, notes bytes.Buffer
	if code := cli.RunWithDeps(t.Context(), source.Intake.Command, &out, &notes, cli.Deps{}); code != 0 {
		t.Fatalf("intake exited %d: %s", code, notes.String())
	}
	var req api.BacklogRequest
	if err := json.Unmarshal(out.Bytes(), &req); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(req.Items, func(item flow.BacklogItem) bool {
		return item.Ref == "acme/app#2" && item.Owner == "owner"
	}) {
		t.Fatalf("claimed issue missing or reassigned: %+v", req.Items)
	}
}

func TestServeLegacyPairedSourceUpgrade(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("EXAMPLE_TEST_BIN", os.Args[0])
	t.Setenv("EXAMPLE_FIXTURES", dir)
	t.Setenv("METRONOME_TEST_HELPER", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\nexec \"$EXAMPLE_TEST_BIN\" fake-gh \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	db := filepath.Join(dir, "test.db")
	sqlite, err := store.OpenSQLite(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	seed, appendErr := sqlite.Append(ctx, []flow.Event{
		{ID: "legacy-source", Type: flow.EvSourceSet, At: now, Actor: "owner", Data: json.RawMessage(`{"workstream":"default","name":"gh","command":"issues","params":{"repo":"acme/app","project":"acme/3","owner":"owner"},"every":"1h","target":"github acme/app instance=hosted project=acme/3","paired":true}`)},
		{ID: "legacy-ready", Type: flow.EvItemAdded, At: now, Actor: "owner", Data: json.RawMessage(`{"workstream":"default","item_id":"I1","ref":"acme/app#2","title":"Legacy title","owner":"owner","source":"gh","source_target":"github acme/app instance=hosted project=acme/3"}`)},
		{ID: "legacy-held", Type: flow.EvItemAdded, At: now, Actor: "owner", Data: json.RawMessage(`{"workstream":"default","item_id":"I2","ref":"acme/app#1","title":"Legacy held item","owner":"owner","source":"gh","source_target":"github acme/app instance=hosted project=acme/3"}`)},
		{ID: "legacy-plan", Type: flow.EvPlanStarted, At: now, Actor: "owner", Data: json.RawMessage(`{"item_id":"I2"}`)},
		{ID: "legacy-cursor", Type: flow.EvPublisherAdvanced, At: now, Actor: "owner", Data: json.RawMessage(`{"workstream":"default","publisher":"gh","source_target":"github acme/app instance=hosted project=acme/3","seq":4,"state":{"legacy":true}}`)},
	})
	if err := sqlite.Close(); err != nil {
		t.Fatal(err)
	}
	if appendErr != nil {
		t.Fatal(appendErr)
	}
	data := map[string]any{
		"version": 1, "actor": "operator",
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}},
		"connectors":  []instance.Connector{{Name: "issues", Kind: "github", Instance: "hosted", Assignee: "team", Repos: []string{"acme/app"}, Projects: []string{"acme/3"}}},
	}
	client, log, stop := startStoredLoopService(t, db, filepath.Join(dir, "config.json"), data, cli.Deps{Self: []string{os.Args[0], "paired-metronome"}})
	defer stop()
	board := func() api.Board {
		t.Helper()
		var result api.Board
		if err := client.Get(ctx, "/v1/board", &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	waitFor(t, func() bool {
		return slices.ContainsFunc(board().Loops, func(loop supervise.LoopStatus) bool {
			return loop.Target == "gh" && (loop.State == "healthy" || loop.State == "stopped")
		})
	})
	for _, loop := range board().Loops {
		if loop.Target == "gh" && loop.State == "stopped" {
			t.Fatalf("unchanged legacy pair stopped: %+v", loop)
		}
	}
	waitFor(t, func() bool {
		count := 0
		for _, loop := range board().Loops {
			if loop.Target == "gh" && loop.State == "healthy" {
				count++
			}
		}
		return count == 2
	})
	runLoopCLI(t, client, 0, "source", "set", "default", "gh", "--param", "repo=acme/app", "--param", "project=acme/3", "--param", "owner=owner")
	current := board()
	if !slices.ContainsFunc(current.Items, func(item flow.Item) bool {
		return item.ID == "I1" && item.Ref == "acme/app#2" && item.Status == flow.ItemReady && item.Title == "Example" &&
			item.SourceTargetID == flow.SourceTargetID("github acme/app instance=hosted")
	}) {
		t.Fatalf("legacy Ready item did not reconcile in place: %+v; %s", current.Items, log.String())
	}
	for _, loop := range current.Loops {
		if loop.Target == "gh" && loop.Revision != seed[0].Seq {
			t.Fatalf("identical save replaced the legacy source: %+v", loop)
		}
	}
	var events []flow.Event
	if err := client.Get(ctx, "/v1/events", &events); err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Seq > seed[len(seed)-1].Seq && (event.Type == flow.EvSourceSet || event.Type == flow.EvPublisherAdvanced || event.Type == flow.EvItemShelved) {
			t.Fatalf("upgrade changed the source, acknowledged cursor, or Ready status: %+v", event)
		}
	}
}

func TestServePairedSources(t *testing.T) {
	projectReads := appFixture(t)
	t.Setenv("EXAMPLE_CHECK_APP_SCOPE", "1")
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("EXAMPLE_TEST_BIN", os.Args[0])
	t.Setenv("EXAMPLE_FIXTURES", dir)
	t.Setenv("METRONOME_TEST_HELPER", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	write := func(name, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(data)
	}
	write("gh", "#!/bin/sh\nexec \"$EXAMPLE_TEST_BIN\" fake-gh \"$@\"\n", 0700)
	write("az", "#!/bin/sh\nexec \"$EXAMPLE_TEST_BIN\" fake-az \"$@\"\n", 0700)
	write("app-2-claim", "", 0600)
	write("app-2-assignee", "", 0600)
	write("fail-gh", "", 0600)
	profiles := []instance.Connector{
		{Name: "issues", Kind: "github", Actor: "connector-bot", Instance: "hosted", Assignee: "team", Repos: []string{"acme/app", "acme/lib"}, Projects: []string{"acme/3"}},
		{Name: "boards", Kind: "ado", Instance: "boards", Org: "https://dev.azure.com/example", Assignee: "team@example.com", Projects: []string{"Team"}},
	}
	workstream := map[string]any{"name": "default", "owners": []string{"owner"}, "limits": map[string]int{"ready": 20}}
	data := map[string]any{"version": 1, "actor": "operator", "connectors": profiles, "workstreams": []any{workstream}}
	db, config := filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json")
	deps := cli.Deps{Self: []string{os.Args[0], "paired-metronome"}}
	client, log, stop := startStoredLoopService(t, db, config, data, deps)
	ctx := t.Context()
	const ws = "/v1/workstreams/default"
	post := func(path string, body any) flow.Result {
		t.Helper()
		var result flow.Result
		if err := client.Post(ctx, path, "", body, &result); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return result
	}
	board := func() api.Board {
		t.Helper()
		var result api.Board
		if err := client.Get(ctx, "/v1/board", &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	events := func() []flow.Event {
		t.Helper()
		var events []flow.Event
		if err := client.Get(ctx, "/v1/events", &events); err != nil {
			t.Fatal(err)
		}
		return events
	}
	cursor := func(name, target string) int64 {
		var seq int64
		for _, event := range events() {
			if event.Type != flow.EvPublisherAdvanced {
				continue
			}
			var payload struct {
				Publisher string
				Target    string `json:"source_target"`
				Seq       int64
			}
			if err := json.Unmarshal(event.Data, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Publisher == name && payload.Target == target {
				seq = payload.Seq
			}
		}
		return seq
	}
	const githubTarget = "github acme/app instance=hosted project=acme/3"
	const azureTarget = "ado https://dev.azure.com/example Team instance=boards"
	runLoopCLI(t, client, 0, "source", "add", "default", "gh", "--command", "issues", "--every", "80ms", "--param", "repo=acme/app", "--param", "owner=owner")
	azureParams := []string{"--param", "project=Team", "--param", "query=12345678-1234-1234-1234-123456789abc", "--param", "owner=owner"}
	runLoopCLI(t, client, 0, append([]string{"source", "add", "default", "az", "--command", "boards", "--every", "1h"}, azureParams...)...)
	var azureHealth map[string]string
	waitFor(t, func() bool {
		azureHealth = map[string]string{}
		for _, loop := range board().Loops {
			if loop.Target == "az" && loop.State == "healthy" {
				azureHealth[loop.Kind] = loop.Summary
			}
		}
		return len(azureHealth) == 2
	})
	if azureHealth["intake"] != "added 2 items" || azureHealth["publish"] != "nothing to publish" {
		t.Fatalf("unexpected Azure connector health: %v", azureHealth)
	}
	runLoopCLI(t, client, 0, append([]string{"source", "set", "default", "az", "--every", "80ms"}, azureParams...)...)
	waitFor(t, func() bool { return len(board().Items) == 4 })
	items := map[string]flow.Item{}
	for _, item := range board().Items {
		items[item.Ref] = item
	}
	for ref, source := range map[string]string{"acme/app#1": "gh", "acme/app#2": "gh", "AB#10": "az", "AB#11": "az"} {
		if items[ref].Source != source || items[ref].Status != flow.ItemReady {
			t.Fatalf("own or unclaimed item %s not Ready: %+v", ref, items[ref])
		}
	}
	if own := items["acme/app#2"]; own.Owner != "owner" || own.SourceOwner != "" {
		t.Fatalf("publisher assignment did not fall back to configured owner: %+v", own)
	}
	var rawBoard json.RawMessage
	if err := client.Get(ctx, "/v1/board", &rawBoard); err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{`"source_target"`, "dev.azure.com/example", "instance=boards"} {
		if bytes.Contains(rawBoard, []byte(private)) {
			t.Errorf("board exposes %q", private)
		}
	}
	if id := flow.SourceTargetID(azureTarget); len(id) != 16 || items["AB#10"].SourceTargetID != id {
		t.Fatalf("board omitted the Azure item target ID: %+v", items["AB#10"])
	}
	runLoopCLI(t, client, 0, "source", "set", "default", "gh", "--param", "repo=acme/app", "--param", "project=acme/3", "--param", "owner=owner")
	waitFor(t, func() bool {
		current := board()
		return slices.ContainsFunc(current.Loops, func(loop supervise.LoopStatus) bool {
			return loop.Name == "stored publish default/gh" && loop.State == "healthy" &&
				slices.ContainsFunc(current.Loops, func(intake supervise.LoopStatus) bool {
					return intake.Target == "gh" && intake.Kind == "intake" && intake.Revision == loop.Revision && intake.State == "healthy"
				})
		})
	})
	if projectReads.Load() == 0 {
		t.Fatal("GitHub project intake did not request organization_projects: read")
	}
	for _, item := range board().Items {
		if item.Source == "gh" && (item.Status != flow.ItemReady || item.SourceTargetID != items[item.Ref].SourceTargetID) {
			t.Fatalf("enabling publishing changed Ready work: %+v", item)
		}
	}
	if strings.Contains(log.String(), "team@example.com") {
		t.Fatal("connector logs expose the Azure assignee")
	}
	write("app-2-source-owner", "", 0600)
	waitFor(t, func() bool {
		return slices.ContainsFunc(board().Items, func(item flow.Item) bool {
			return item.Ref == "acme/app#2" && item.Owner == "owner" && item.SourceOwner == "owner"
		})
	})
	claimSlice := func(item flow.Item) (string, int64) {
		t.Helper()
		result := post("/v1/claims", api.ClaimRequest{Workstream: "default", RunnerID: "team", SliceID: item.ID + ".1"})
		for _, ev := range result.Events {
			if ev.Type == flow.EvSliceClaimed {
				var payload struct {
					RunID string `json:"run_id"`
				}
				if err := json.Unmarshal(ev.Data, &payload); err != nil || payload.RunID == "" {
					t.Fatalf("bad claim: %+v, %v", ev, err)
				}
				return payload.RunID, ev.Seq
			}
		}
		t.Fatal("claim did not emit run event")
		return "", 0
	}
	claim := func(item flow.Item) (string, int64) {
		t.Helper()
		post("/v1/plan/start", api.PlanStartRequest{Workstream: "default", ItemID: item.ID})
		planner := client
		planner.Actor = "planner"
		if err := planner.Post(ctx, "/v1/items/"+item.ID+"/plan/propose", "", api.ProposeRequest{Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}}, nil); err != nil {
			t.Fatal(err)
		}
		post("/v1/items/"+item.ID+"/plan/approve", api.ApproveRequest{})
		return claimSlice(item)
	}
	ghItem, azItem := items["acme/app#1"], items["AB#10"]
	ghRun, claimSeq := claim(ghItem)
	azRun, azClaimSeq := claim(azItem)
	waitFor(t, func() bool {
		for _, loop := range board().Loops {
			if loop.Name == "stored publish default/gh" && loop.State == "failing" {
				return strings.Contains(loop.LastError, "same transitions will be offered again")
			}
		}
		return false
	})
	if seq := cursor("gh", githubTarget); seq >= claimSeq {
		t.Fatalf("failed publisher advanced to %d (claim %d)", seq, claimSeq)
	}
	if err := os.Remove(filepath.Join(dir, "fail-gh")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return cursor("gh", githubTarget) >= claimSeq && cursor("az", azureTarget) >= azClaimSeq })
	if !fileExists(filepath.Join(dir, "app-1-claim")) || !fileExists(filepath.Join(dir, "app-1-assignee")) ||
		read("app-1-status") != "In progress" || !strings.Contains(read("azure-10.json"), "metronome:claimed:boards") || !strings.Contains(read("azure-10.json"), "team@example.com") {
		t.Fatalf("pairs did not mark their claims: %s", log.String())
	}
	afterClaim := time.Now()
	firstSuccess := map[string]time.Time{}
	waitFor(t, func() bool {
		completed := 0
		for _, loop := range board().Loops {
			if (loop.Target != "gh" && loop.Target != "az") || loop.Kind != "intake" || loop.State != "healthy" || !loop.LastSuccessAt.After(afterClaim) {
				continue
			}
			if first := firstSuccess[loop.Target]; first.IsZero() {
				firstSuccess[loop.Target] = loop.LastSuccessAt
			} else if loop.LastSuccessAt.After(first) {
				completed++
			}
		}
		return completed == 2
	})
	for _, item := range board().Items {
		if before := items[item.Ref]; (before.ID == ghItem.ID || before.ID == azItem.ID) && (item.Owner != before.Owner || item.SourceOwner != before.SourceOwner) {
			t.Fatalf("post-claim intake changed ownership: before %+v; after %+v", before, item)
		}
	}
	drop := func(run string) int64 {
		t.Helper()
		runLoopCLI(t, client, 0, "drop", run)
		for _, event := range events() {
			if event.Type != flow.EvRunClosed {
				continue
			}
			var closed struct {
				RunID  string `json:"run_id"`
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(event.Data, &closed); err != nil {
				t.Fatal(err)
			}
			if closed.RunID == run && closed.Reason == flow.CloseReleased {
				return event.Seq
			}
		}
		t.Fatalf("drop did not close %s", run)
		return 0
	}
	ghDrop := drop(ghRun)
	waitFor(t, func() bool { return cursor("gh", githubTarget) >= ghDrop })
	if fileExists(filepath.Join(dir, "app-1-claim")) || fileExists(filepath.Join(dir, "app-1-assignee")) || read("app-1-status") != "In progress" {
		t.Error("GitHub runner drop did not clear its marker and assignee without changing status")
	}
	if !strings.Contains(read("azure-10.json"), "metronome:claimed:boards") || !fileExists(filepath.Join(dir, "app-2-claim")) {
		t.Error("GitHub runner drop cleared another item's claim")
	}
	azDrop := drop(azRun)
	waitFor(t, func() bool { return cursor("az", azureTarget) >= azDrop })
	if azure := read("azure-10.json"); strings.Contains(azure, "metronome:claimed:boards") || strings.Contains(azure, "team@example.com") || !strings.Contains(azure, `"System.State":"Committed"`) {
		t.Error("Azure runner drop did not clear its marker and assignee without changing state")
	}
	for _, slice := range board().Slices {
		if (slice.ItemID == ghItem.ID || slice.ItemID == azItem.ID) && (slice.Status != flow.SliceStalled || !slice.HoldsExecute || !slice.HoldsReview) {
			t.Errorf("runner drop changed local resumption or capacity: %+v", slice)
		}
	}
	if t.Failed() {
		return
	}
	ghRun, claimSeq = claimSlice(ghItem)
	azRun, azClaimSeq = claimSlice(azItem)
	waitFor(t, func() bool { return cursor("gh", githubTarget) >= claimSeq && cursor("az", azureTarget) >= azClaimSeq })
	if !fileExists(filepath.Join(dir, "app-1-claim")) || !fileExists(filepath.Join(dir, "app-1-assignee")) ||
		!strings.Contains(read("azure-10.json"), "metronome:claimed:boards") || !strings.Contains(read("azure-10.json"), "team@example.com") {
		t.Fatal("resumed runs did not restore their provider claims")
	}
	finish := func(item flow.Item, run string, number int) {
		t.Helper()
		post("/v1/runs/"+run+"/submit", map[string]string{"branch": "example"})
		post("/v1/github/pr-opened", api.GitHubRequest{SliceID: item.ID + ".1", Repo: "acme/app", Number: number, HeadSHA: "head"})
		post("/v1/github/merged", api.GitHubRequest{SliceID: item.ID + ".1", By: "owner"})
	}
	finish(ghItem, ghRun, 42)
	finish(azItem, azRun, 43)
	dropped := map[string]int64{}
	for _, ref := range []string{"acme/app#2", "AB#11"} {
		id := items[ref].ID
		post("/v1/plan/start", api.PlanStartRequest{Workstream: "default", ItemID: id})
		result := post("/v1/items/"+id+"/plan/drop", struct{}{})
		dropped[ref] = result.Events[len(result.Events)-1].Seq
	}
	waitFor(t, func() bool {
		azure := read("azure-10.json")
		return !fileExists(filepath.Join(dir, "app-1-claim")) && !fileExists(filepath.Join(dir, "app-1-assignee")) &&
			fileExists(filepath.Join(dir, "app-1-closed")) && read("app-1-status") == "Done" &&
			!fileExists(filepath.Join(dir, "app-2-claim")) && strings.Contains(azure, `"System.State":"Done"`) &&
			!strings.Contains(azure, "team@example.com") && !strings.Contains(azure, "metronome:claimed:") &&
			read("azure-11.json") != "" && !strings.Contains(read("azure-11.json"), "metronome:claimed:") &&
			cursor("gh", githubTarget) >= dropped["acme/app#2"] && cursor("az", azureTarget) >= dropped["AB#11"]
	})
	if fileExists(filepath.Join(dir, "azure-12.json")) || strings.Contains(read("calls"), "repos/acme/app/issues/3\"") {
		t.Fatal("a publisher wrote to a foreign item")
	}
	write("writer-lock", "", 0600)
	if err := makeTestFifo(filepath.Join(dir, "writer-fifo")); err != nil {
		t.Fatal(err)
	}
	write("include-four", "", 0600)
	var fourth flow.Item
	waitFor(t, func() bool {
		for _, it := range board().Items {
			if it.Ref == "acme/app#4" && it.Status == flow.ItemReady {
				fourth = it
				return true
			}
		}
		return false
	})
	_, blockedSeq := claim(fourth)
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "writer-blocked")) })
	previous := cursor("gh", githubTarget)
	legacy := api.PublishBatch{}
	if err := client.Get(ctx, ws+"/publishers/gh/batch", &legacy); err != nil || legacy.Cursor != 0 || legacy.State != nil {
		t.Fatalf("paired state leaked to legacy cursor: %+v, %v", legacy, err)
	}
	runLoopCLI(t, client, 0, "source", "set", "default", "gh", "--every", "1h", "--param", "repo=acme/lib", "--param", "project=acme/3", "--param", "owner=owner")
	waitFor(t, func() bool {
		return slices.ContainsFunc(board().Items, func(it flow.Item) bool { return it.Ref == "acme/lib#1" })
	})
	if !fileExists(filepath.Join(dir, "writer-returned")) || fileExists(filepath.Join(dir, "overlap")) {
		t.Fatal("replacement did not wait for the canceled publisher and its provider child")
	}
	if fileExists(filepath.Join(dir, "app-4-claim")) || previous >= blockedSeq {
		t.Fatal("replacement committed the blocked claim")
	}
	for _, item := range board().Items {
		if item.Ref == "acme/app#5" && item.Status != flow.ItemShelved || item.Ref == "acme/app#4" && item.Status != flow.ItemExecuting {
			t.Fatalf("target replacement did not shelve only Ready work: %+v", item)
		}
	}
	runLoopCLI(t, client, 0, "source", "remove", "default", "az")
	waitFor(t, func() bool {
		return !slices.ContainsFunc(board().Loops, func(row supervise.LoopStatus) bool { return row.Target == "az" })
	})
	if seq := cursor("gh", githubTarget); seq != previous {
		t.Fatalf("replacing source moved old cursor: %d -> %d", previous, seq)
	}
	stop()
	for _, line := range strings.Split(strings.TrimSpace(read("rounds")), "\n") {
		var round connectorRound
		if err := json.Unmarshal([]byte(line), &round); err != nil {
			t.Fatal(err)
		}
		prefix := round.Target + "#"
		if round.Target == "Team" {
			prefix = "AB#"
		}
		for _, record := range round.Batch {
			if !strings.HasPrefix(record.Ref, prefix) {
				t.Fatalf("cross-feed in %s batch: %+v", round.Target, record)
			}
		}
		for _, item := range round.Snapshot {
			if !strings.HasPrefix(item.Ref, prefix) {
				t.Fatalf("cross-feed in %s snapshot: %+v", round.Target, item)
			}
		}
	}
	workstream["publish"] = []any{map[string]any{"name": "gh", "every": "1h", "command": []string{"true"}}}
	client, _, stop = startStoredLoopService(t, db, config, data, deps)
	waitFor(t, func() bool {
		count := 0
		for _, loop := range board().Loops {
			if loop.Origin == "stored" && loop.Target == "gh" && loop.State == "stopped" && strings.Contains(loop.LastError, "configured loop named gh") {
				count++
			}
		}
		return count == 2 && cursor("gh", "") > 0
	})
	if seq := cursor("gh", githubTarget); seq != previous {
		t.Fatalf("configured publisher moved the stored pair cursor: %d -> %d", previous, seq)
	}
	runLoopCLI(t, client, 1, "source", "set", "default", "gh", "--every", time.Minute.String())
	stop()
	delete(workstream, "publish")
	profiles[0].Repos = []string{"acme/app"}
	prior := read("calls")
	client, _, stop = startStoredLoopService(t, db, config, data, deps)
	waitFor(t, func() bool {
		rows := board().Loops
		return len(rows) == 2 && rows[0].State == "stopped" && rows[1].State == "stopped" &&
			strings.Contains(rows[0].LastError, "repository or project is not allowed") && rows[0].LastError == rows[1].LastError
	})
	stop()
	if read("calls") != prior {
		t.Fatal("disabled pair contacted its provider")
	}
	profiles[0].Repos = []string{"acme/app", "acme/lib"}
	profiles[0].Instance = "replacement"
	client, _, stop = startStoredLoopService(t, db, config, data, deps)
	waitFor(t, func() bool {
		rows := board().Loops
		return len(rows) == 2 && rows[0].State == "stopped" && rows[1].State == "stopped" &&
			strings.Contains(rows[0].LastError, "connector target changed") && rows[0].LastError == rows[1].LastError
	})
	stop()
	if read("calls") != prior {
		t.Fatal("changed instance contacted its provider without a source edit")
	}
}

func TestSourceListEffectiveMapsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	db, config := filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json")
	const notionID = "00000000-0000-0000-0000-000000000001"
	profiles := []instance.Connector{
		{Name: "boards", Kind: "ado", Org: "https://dev.azure.com/example", Projects: []string{"Team"}, Instance: "team", Assignee: "team@example.com"},
		{Name: "issues", Kind: "github", Repos: []string{"acme/app"}, Projects: []string{"acme/3"}, Instance: "team"},
		{Name: "pages", Kind: "notion", Databases: []string{notionID}, TokenEnv: "EXAMPLE_NOTION_BEARER", Publish: true, StatusMap: map[string]string{}},
	}
	data := map[string]any{"version": 1, "actor": "operator", "connectors": profiles, "workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}}}
	deps := cli.Deps{Self: []string{"false"}}
	client, _, stop := startStoredLoopService(t, db, config, data, deps)
	for _, args := range [][]string{
		{"unpaired", "--command", "issues", "--param", "repo=acme/app"},
		{"ado", "--command", "boards", "--param", "project=Team", "--param", "query=00000000-0000-0000-0000-000000000001"},
		{"notion", "--command", "pages", "--param", "database=" + notionID, "--param", "owner=owner", "--param", "ready_statuses=Ready"},
		{"github", "--command", "issues", "--param", "repo=acme/app", "--param", "project=acme/3"},
	} {
		runLoopCLI(t, client, 0, append([]string{"source", "add", "default"}, args...)...)
	}
	list := func() []api.SourceView {
		t.Helper()
		var views []api.SourceView
		if err := client.Get(t.Context(), "/v1/workstreams/default/sources", &views); err != nil {
			t.Fatal(err)
		}
		output := runLoopCLI(t, client, 0, "source", "list", "default", "--json")
		var cliViews []api.SourceView
		if err := json.Unmarshal([]byte(output), &cliViews); err != nil || !reflect.DeepEqual(views, cliViews) {
			t.Fatal(output, views, err)
		}
		if len(views) != 4 || views[0].Name != "ado" || views[1].Name != "github" || views[2].Name != "notion" || views[3].Name != "unpaired" ||
			views[3].Paired || views[3].StateMap != nil || views[3].TypeStateMaps != nil {
			t.Fatal(views)
		}
		return views
	}
	first := list()
	if first[0].StateMap["claimed"] != "Committed" || first[1].StateMap["claimed"] != "In progress" || first[2].StateMap == nil || len(first[2].StateMap) != 0 {
		t.Fatal(first)
	}
	if table := runLoopCLI(t, client, 0, "source", "list", "default"); !strings.Contains(table, "NAME") || strings.Contains(table, "state_map") || strings.Contains(table, "Committed") {
		t.Fatal(table)
	}
	stop()
	profiles[0].StateMap = instance.StateMap{Flat: map[string]string{"claimed": "In Progress"}, ByType: map[string]map[string]string{"Feature": {}}}
	client, _, stop = startStoredLoopService(t, db, config, data, deps)
	updated := list()[0]
	if updated.Revision != first[0].Revision || updated.Target != first[0].Target || updated.PublishTarget != first[0].PublishTarget ||
		updated.StateMap["claimed"] != "In Progress" || updated.TypeStateMaps["Feature"] == nil || len(updated.TypeStateMaps["Feature"]) != 0 {
		t.Fatal(updated)
	}
	stop()
	profiles[0].Org = "https://dev.azure.com/team"
	profiles[1].Projects = nil
	client, _, stop = startStoredLoopService(t, db, config, data, deps)
	defer stop()
	stale := list()
	for _, view := range stale[:2] {
		if !view.Paired || view.StateMap != nil || view.TypeStateMaps != nil {
			t.Fatal(view)
		}
	}
}

func TestADOConnectorPublishesAndAdvances(t *testing.T) {
	for _, tc := range []struct {
		name, kind, wantState, marker string
		mapping                       map[string]string
		byType                        map[string]map[string]string
		stateOnly, warn, fail         bool
		patches, metadata             int
	}{
		{"flat override", "Feature", "In Progress", "", map[string]string{"claimed": "In Progress", "adopted": "In Progress", "done": "Done"}, nil, false, false, false, 3, 0},
		{"empty map", "Feature", "New", "", map[string]string{}, nil, false, false, false, 3, 0},
		{"type override", "Feature", "In Progress", "", nil, map[string]map[string]string{"feature": {"claimed": "In Progress"}}, false, false, false, 3, 0},
		{"empty type", "Feature", "New", "", nil, map[string]map[string]string{"feature": {}}, false, false, false, 3, 0},
		{"legacy mixed batch", "Feature", "New", "", nil, nil, false, true, false, 4, 1},
		{"state-only isolation", "Feature", "New", "", nil, nil, true, true, false, 3, 1},
		{"failed fallback", "Feature", "New", "fail-fallback", nil, nil, false, false, true, 2, 1},
		{"valid state denied", "Product Backlog Item", "New", "deny-state", nil, nil, true, false, true, 1, 1},
		{"valid multi-op failure", "Product Backlog Item", "New", "deny-state", nil, nil, false, false, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			dir := e.dir
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("EXAMPLE_TEST_BIN", os.Args[0])
			t.Setenv("EXAMPLE_FIXTURES", dir)
			t.Setenv("METRONOME_TEST_HELPER", "1")
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			write := func(name string, data []byte, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), data, mode); err != nil {
					t.Fatal(err)
				}
			}
			read := func(name string) []byte {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			write("az", []byte("#!/bin/sh\nexec \"$EXAMPLE_TEST_BIN\" fake-az \"$@\"\n"), 0700)
			if tc.marker != "" {
				write(tc.marker, nil, 0600)
			}
			const assignee = "team@example.com"
			const tag = "metronome:claimed:boards"
			for number, kind := range map[int]string{10: tc.kind, 11: "Product Backlog Item"} {
				item := fakeAzureItem{ID: number, Rev: 1, Fields: map[string]any{"System.TeamProject": "Team", "System.WorkItemType": kind, "System.State": "New", "System.Tags": ""}}
				if number == 10 && tc.stateOnly {
					item.Fields["System.Tags"] = tag
					item.Fields["System.AssignedTo"] = map[string]string{"uniqueName": assignee}
				}
				encoded, err := json.Marshal(item)
				if err != nil {
					t.Fatal(err)
				}
				write(fmt.Sprintf("azure-%d.json", number), encoded, 0600)
			}
			const source = "boards"
			profile := instance.Connector{Name: source, Kind: "ado", Org: "https://dev.azure.com/example", Projects: []string{"Team"}, Instance: source,
				Assignee: assignee, StateMap: instance.StateMap{Flat: tc.mapping, ByType: tc.byType}}
			policy, err := (instance.Config{Connectors: []instance.Connector{profile}}).LoopPolicy(nil)
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := policy.ResolveSource("default", source, source, map[string]string{"project": "Team", "query": "00000000-0000-0000-0000-000000000001"})
			if err != nil {
				t.Fatal(err)
			}
			const owner = "team"
			e.ok("operator", "workstream", "set", "default", "--execute", "2", "--review", "2")
			plan := []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}
			e.ok(owner, "backlog", "sync", e.file("items.json", api.BacklogRequest{Items: []flow.BacklogItem{
				{Ref: "AB#10", Title: "First", Owner: owner, Slices: plan}, {Ref: "AB#11", Title: "Second", Owner: owner, Slices: plan},
			}}))
			for _, id := range []string{"I1", "I2"} {
				e.ok(owner, "plan", "start", id)
				e.ok("planner", "plan", "propose", id, "--slices", e.file("plan.json", plan))
				e.ok(owner, "plan", "approve", id)
				e.ok("runner", "next", "--runner", "team", "--slice", id+".1")
			}
			e.ok("runner", "submit", "R1", "--branch", "example")
			e.ok("github", "github", "pr-opened", "--slice", "I1.1", "--repo", "acme/app", "--number", "42", "--head", "abc")
			cmd := append([]string{"publish", "--workstream", "default", "--name", source, "--", os.Args[0], "paired-metronome"}, resolved.Publish...)
			out, notes, code := e.runOutput(owner, cmd...)
			if (code != 0) != tc.fail || strings.Contains(notes, "AB#10: invalid State") != tc.warn || tc.warn && strings.Contains(out, "set AB#10") {
				t.Fatal(code, out, notes)
			}
			client := api.Client{BaseURL: e.serverURL(), Actor: owner, HTTP: e.http}
			var batch api.PublishBatch
			if err := client.Get(t.Context(), "/v1/workstreams/default/publishers/boards/batch", &batch); err != nil ||
				tc.fail && (batch.Cursor != 0 || len(batch.Transitions) == 0) || !tc.fail && (batch.Cursor == 0 || len(batch.Transitions) != 0) {
				t.Fatal(batch, err)
			}
			patches, calls := read("patches"), read("calls")
			if bytes.Count(patches, []byte("\n")) != tc.patches || bytes.Count(calls, []byte(`"workitemtypes"`)) != tc.metadata {
				t.Fatal(string(patches), string(calls))
			}
			first, second := read("azure-10.json"), read("azure-11.json")
			if !bytes.Contains(first, []byte(fmt.Sprintf(`"System.State":%q`, tc.wantState))) || !tc.fail &&
				(!bytes.Contains(first, []byte(tag)) || !bytes.Contains(first, []byte(assignee)) || !bytes.Contains(second, []byte(tag)) ||
					!bytes.Contains(patches, []byte("https://github.com/acme/app/pull/42"))) || tc.fail && bytes.Contains(second, []byte(tag)) {
				t.Fatal(string(first), string(second), string(patches))
			}
			if !tc.fail && tc.mapping == nil && !bytes.Contains(second, []byte(`"System.State":"Committed"`)) || tc.mapping != nil && len(tc.mapping) == 0 && bytes.Contains(patches, []byte("/fields/System.State")) {
				t.Fatal(string(second), string(patches))
			}
		})
	}
}
