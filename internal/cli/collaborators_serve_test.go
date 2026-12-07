package cli_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestServeCollaboratorsSeedRestart(t *testing.T) {
	dir := t.TempDir()
	db, config := filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json")
	ws := map[string]any{"name": "team", "owners": []string{"owner"}, "collaborators": []string{"sam", "lee"}}
	data := map[string]any{"version": 1, "actor": "instance", "operators": []string{"ops"}, "workstream_creation": "operators", "workstreams": []any{ws}}
	client, _, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
	client.Actor = "owner"
	list := func(want []string) {
		t.Helper()
		var result api.CollaboratorsResponse
		if err := client.Get(t.Context(), "/v1/workstreams/team/collaborators", &result); err != nil || !reflect.DeepEqual(result.Collaborators, want) {
			t.Fatal(result, err)
		}
	}
	list([]string{"lee", "sam"})
	runLoopCLI(t, client, 0, "workstream", "collaborators", "remove", "team", "sam")
	runLoopCLI(t, client, 0, "workstream", "collaborators", "add", "team", "pat")
	runLoopCLI(t, client, 1, "workstream", "create", "refused")
	list([]string{"lee", "pat"})
	events := func() []flow.Event {
		t.Helper()
		var events []flow.Event
		if err := client.Get(t.Context(), "/v1/events", &events); err != nil {
			t.Fatal(err)
		}
		var selected []flow.Event
		for _, ev := range events {
			switch ev.Type {
			case flow.EvCollaboratorAdded, flow.EvCollaboratorRemoved, flow.EvCollaboratorsSeeded:
				selected = append(selected, ev)
			}
		}
		return selected
	}
	before := events()
	if len(before) != 3 {
		t.Fatal(before)
	}
	stop()
	ws["collaborators"] = []string{"sam", "new-person"}
	client, _, stop = startStoredLoopService(t, db, config, data, cli.Deps{})
	client.Actor = "owner"
	list([]string{"lee", "pat"})
	if !reflect.DeepEqual(events(), before) {
		t.Fatal("seed reapplied")
	}
	stop()
	delete(ws, "collaborators")
	data["commands"] = []any{map[string]any{"name": "build", "kind": "dispatch", "actor": "pat", "command": []string{"true"}}}
	client, _, stop = startStoredLoopService(t, db, config, data, cli.Deps{})
	client.Actor = "owner"
	list([]string{"lee"})
	runLoopCLI(t, client, 0, "workstream", "collaborators", "remove", "team", "pat")
	stop()
	delete(data, "commands")
	client, _, stop = startStoredLoopService(t, db, config, data, cli.Deps{})
	client.Actor = "owner"
	list([]string{"lee"})
	stop()
}
