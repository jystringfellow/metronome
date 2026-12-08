package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

func TestRepoRenameStoredLoopsRestart(t *testing.T) {
	for _, mode := range []string{"repo", "project", "comment", "project-comment"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("EXAMPLE_RENAME_FIXTURES", dir)
			t.Setenv("EXAMPLE_FIXTURES", dir)
			t.Setenv("METRONOME_TEST_HELPER", "1")
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			write := func(name, body string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), mode); err != nil {
					t.Fatal(err)
				}
			}
			write("gh", `#!/bin/sh
case "$*" in
 *closedByPullRequestsReferences*) printf '%s' '{"data":{"repository":{"issues":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}';;
 *ProjectV2ItemFieldNumberValue*) cat "$EXAMPLE_RENAME_FIXTURES/ranks";;
 *updateProjectV2ItemFieldValue*) printf '%s' '{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"PV1"}}}}';;
 *ProjectV2SingleSelectField*) cat "$EXAMPLE_RENAME_FIXTURES/project";;
 *'/comments'*) printf '[]';;
 *'issues?'*) cat "$EXAMPLE_RENAME_FIXTURES/issues";;
 *) printf '{}';;
esac
`, 0700)
			fixtures := func(repo string) {
				write("issues", `[{"number":1,"title":"Example","body":"Example work","state":"open","labels":[{"name":"metronome"}],"comments":0}]`, 0600)
				write("ranks", `{"data":{"repositoryOwner":{"projectV2":{"field":{"__typename":"ProjectV2Field","dataType":"NUMBER"},"items":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`, 0600)
				write("project", `{"data":{"repositoryOwner":{"projectV2":{"id":"P1","field":{"__typename":"ProjectV2SingleSelectField","id":"F1","options":[{"id":"r","name":"Ready"},{"id":"p","name":"In progress"},{"id":"v","name":"In review"},{"id":"d","name":"Done"}]},"items":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"PV1","content":{"__typename":"Issue","number":1,"state":"OPEN","repository":{"nameWithOwner":"`+repo+`"},"labels":{"nodes":[{"name":"metronome"}]},"assignees":{"nodes":[]}},"fieldValueByName":{"name":"Ready"}}]}}}}}`, 0600)
			}
			fixtures("acme/app")
			profile := instance.Connector{Name: "issues", Kind: "github", Instance: "hosted", Assignee: "team", ClaimLogin: "team", Publish: true, Repos: []string{"acme/app"}, GitHubOwner: "acme", Projects: []string{"acme/3"}}
			data := map[string]any{"version": 1, "actor": "operator", "operators": []string{"operator"}, "connectors": []instance.Connector{profile}, "workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}}}
			db, config := filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json")
			deps := cli.Deps{Self: []string{os.Args[0], "paired-metronome"}}
			client, log, stop := startStoredLoopService(t, db, config, data, deps)
			client.Actor = "operator"
			t.Cleanup(func() {
				if t.Failed() {
					t.Log(log.String())
				}
			})
			args := []string{"source", "add", "default", "incoming", "--command", "issues", "--every", "1h", "--param", "repo=acme/app", "--param", "owner=owner"}
			paired := mode != "repo"
			if strings.Contains(mode, "project") {
				args = append(args, "--param", "project=acme/3", "--param", "rank_field=Rank")
			}
			if strings.Contains(mode, "comment") {
				args = append(args, "--param", "comment_claims=write")
			}
			runLoopCLI(t, client, 0, args...)
			board := func() api.Board {
				t.Helper()
				var b api.Board
				if err := client.Get(t.Context(), "/v1/board", &b); err != nil {
					t.Fatal(err)
				}
				return b
			}
			wantLoops := 1
			if paired {
				wantLoops = 2
			}
			healthy := func() bool {
				b := board()
				if len(b.Loops) != wantLoops || len(b.Items) != 1 {
					return false
				}
				for _, loop := range b.Loops {
					if loop.State != "healthy" {
						return false
					}
				}
				return true
			}
			waitFor(t, healthy)
			before := board()
			if err := client.Post(t.Context(), "/v1/plan/start", "", api.PlanStartRequest{Workstream: "default", ItemID: "I1"}, nil); err != nil {
				t.Fatal(err)
			}
			stop()
			roundsBeforeMaintenance, err := os.ReadFile(filepath.Join(dir, "rounds"))
			if err != nil {
				t.Fatal(err)
			}
			delete(data, "connectors")
			client, log, stop = startStoredLoopService(t, db, config, data, deps)
			client.Actor = "operator"
			waitServeReady(t, client)
			waitFor(t, func() bool {
				b := board()
				if len(b.Loops) != wantLoops {
					return false
				}
				for _, loop := range b.Loops {
					if loop.State != "stopped" || !strings.Contains(loop.LastError, "not registered") {
						return false
					}
				}
				return true
			})
			if err := client.Post(t.Context(), "/v1/repos/rename", "transfer", api.RepoRenameRequest{From: "acme/app", To: "beta/newapp"}, nil); err != nil {
				t.Fatal(err)
			}
			stop()
			roundsAfterMaintenance, err := os.ReadFile(filepath.Join(dir, "rounds"))
			if err != nil || !bytes.Equal(roundsBeforeMaintenance, roundsAfterMaintenance) {
				t.Fatal("provider ran in maintenance", err)
			}
			data["connectors"] = []instance.Connector{profile}
			client, log, stop = startStoredLoopService(t, db, config, data, deps)
			client.Actor = "operator"
			waitFor(t, func() bool {
				b := board()
				if len(b.Loops) != wantLoops {
					return false
				}
				for _, loop := range b.Loops {
					if loop.State != "stopped" || !strings.Contains(loop.LastError, "not allowed") {
						return false
					}
				}
				return true
			})
			disabled := board()
			for _, loop := range disabled.Loops {
				if loop.Revision <= before.Loops[0].Revision {
					t.Fatal("rename did not replace revision", loop)
				}
			}
			if disabled.Items[0].ID != before.Items[0].ID || disabled.Items[0].Ref != "beta/newapp#1" {
				t.Fatal(disabled.Items)
			}
			stop()
			priorRounds, err := os.ReadFile(filepath.Join(dir, "rounds"))
			if err != nil {
				t.Fatal(err)
			}
			profile.Repos = []string{"beta/newapp"}
			profile.GitHubOwner = "beta"
			profile.Projects = []string{"beta/3"}
			data["connectors"] = []instance.Connector{profile}
			fixtures("beta/newapp")
			client, log, stop = startStoredLoopService(t, db, config, data, deps)
			client.Actor = "operator"
			if strings.Contains(mode, "project") {
				setArgs := []string{"source", "set", "default", "incoming", "--param", "repo=beta/newapp", "--param", "owner=owner", "--param", "project=beta/3", "--param", "rank_field=Rank"}
				if strings.Contains(mode, "comment") {
					setArgs = append(setArgs, "--param", "comment_claims=write")
				}
				runLoopCLI(t, client, 0, setArgs...)
			}
			waitFor(t, healthy)
			after := board()
			if after.Items[0].ID != before.Items[0].ID || after.Items[0].Ref != "beta/newapp#1" {
				t.Fatal(after.Items, log.String())
			}
			var sources []api.SourceView
			if err := client.Get(t.Context(), "/v1/workstreams/default/sources", &sources); err != nil || len(sources) != 1 || sources[0].Params["repo"] != "beta/newapp" || sources[0].Revision < disabled.Loops[0].Revision || strings.Contains(mode, "project") && (sources[0].Params["project"] != "beta/3" || sources[0].Revision == disabled.Loops[0].Revision) {
				t.Fatal(sources, err)
			}
			var events []flow.Event
			if err := client.Get(t.Context(), "/v1/events", &events); err != nil {
				t.Fatal(err)
			}
			added := 0
			for _, ev := range events {
				if ev.Type == flow.EvItemAdded {
					added++
				}
			}
			if added != 1 {
				b, _ := json.Marshal(events)
				t.Fatal("duplicate intake after restart", string(b))
			}
			stop()
			rounds, err := os.ReadFile(filepath.Join(dir, "rounds"))
			if err != nil {
				t.Fatal(err)
			}
			kinds := map[string]bool{}
			for _, line := range bytes.Split(bytes.TrimSpace(rounds[len(priorRounds):]), []byte("\n")) {
				var round connectorRound
				if err := json.Unmarshal(line, &round); err != nil {
					t.Fatal(err)
				}
				if round.Target != "beta/newapp" {
					t.Fatal("child used old repository", round)
				}
				kinds[round.Kind] = true
				for _, it := range round.Snapshot {
					if it.Ref != "beta/newapp#1" {
						t.Fatal("old snapshot ref", it)
					}
				}
			}
			if !kinds["issues"] || paired && !kinds["publish"] {
				t.Fatal("destination child did not run", kinds, log.String())
			}
		})
	}
}

func TestRepoRenameMaintenanceFileLoops(t *testing.T) {
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(path(name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	ws := map[string]any{"name": "default", "owners": []string{"operator"}}
	configure := func(repo, phase string) {
		ws["intake"] = map[string]any{"every": "20ms", "command": []string{"printf", "%s", `{"items":[{"ref":"` + repo + `#1","title":"Work","owner":"operator"}]}`}}
		ws["manager"] = map[string]any{"every": "20ms", "command": []string{"sh", "-ec", `cat >/dev/null; echo run >> "$1"; printf '%s' '{"summary":"ok"}'`, "sh", path(phase + "-manager")}}
		script := `cat >> "$1"; printf '%s' '{"phase":"before"}' > "$METRONOME_PUBLISHER_STATE"`
		if phase == "restored" {
			script = `if [ ! -f "$2" ]; then
    cp "$METRONOME_PUBLISHER_STATE" "$2.tmp"
    mv "$2.tmp" "$2"
   fi
   cat >> "$1"
   printf '%s' '{"phase":"restored"}' > "$METRONOME_PUBLISHER_STATE"`
		}
		ws["publish"] = []any{map[string]any{"name": "issues", "every": "20ms", "command": []string{"sh", "-ec", script, "sh", path(phase + "-publish"), path("entry-state")}}}
	}
	configure("acme/app", "before")
	data := map[string]any{"version": 1, "actor": "operator", "operators": []string{"operator"}, "workstreams": []any{ws}, "github_poll": map[string]any{"every": "20ms"}}
	db, config := path("test.db"), path("config.json")
	client, log, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
	client.Actor = "operator"
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(log.String())
		}
	})
	board := func() api.Board {
		t.Helper()
		var b api.Board
		if err := client.Get(t.Context(), "/v1/board", &b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	healthy := func() bool {
		b := board()
		if len(b.Loops) != 4 || len(b.Items) != 1 {
			return false
		}
		kinds := map[string]bool{}
		for _, loop := range b.Loops {
			if loop.State != "healthy" || loop.LastSuccessAt.IsZero() {
				return false
			}
			kinds[loop.Kind] = true
		}
		return kinds["intake"] && kinds["publish"] && kinds["manager"] && kinds["github_poll"]
	}
	batch := func() api.PublishBatch {
		t.Helper()
		var b api.PublishBatch
		if err := client.Get(t.Context(), "/v1/workstreams/default/publishers/issues/batch", &b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	waitFor(t, healthy)
	if err := client.Post(t.Context(), "/v1/plan/start", "", api.PlanStartRequest{Workstream: "default", ItemID: "I1"}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		b := batch()
		return b.Cursor > 0 && len(b.Transitions) == 0 && string(b.State) == `{"phase":"before"}`
	})
	before := batch()
	stop()
	cursorBefore, stateBefore := before.Cursor, bytes.Clone(before.State)
	priorPublish, priorManager := read("before-publish"), read("before-manager")
	var first flow.Transition
	if err := json.Unmarshal(bytes.TrimSpace(priorPublish), &first); err != nil || first.ItemID != "I1" || first.Ref != "acme/app#1" || first.Transition != "planning" || first.Seq != cursorBefore {
		t.Fatalf("pre-maintenance transition: %s: %v", priorPublish, err)
	}
	for _, key := range []string{"intake", "publish", "manager"} {
		delete(ws, key)
	}
	delete(data, "github_poll")
	client, log, stop = startStoredLoopService(t, db, config, data, cli.Deps{})
	client.Actor = "operator"
	waitServeReady(t, client)
	unchanged := func() {
		t.Helper()
		b := batch()
		if b.Cursor != cursorBefore || !bytes.Equal(b.State, stateBefore) || len(b.Transitions) != 0 {
			t.Fatalf("maintenance changed cursor/state: before=%d %s after=%+v", cursorBefore, stateBefore, b)
		}
		if b := board(); len(b.Loops) != 0 {
			t.Fatal("maintenance loops", b.Loops)
		}
	}
	unchanged()
	if err := client.Post(t.Context(), "/v1/repos/rename", "transfer", api.RepoRenameRequest{From: "acme/app", To: "beta/newapp"}, nil); err != nil {
		t.Fatal(err)
	}
	unchanged()
	if b := board(); len(b.Items) != 1 || b.Items[0].ID != "I1" || b.Items[0].Ref != "beta/newapp#1" {
		t.Fatal(b.Items)
	}
	stop()
	if !bytes.Equal(read("before-publish"), priorPublish) || !bytes.Equal(read("before-manager"), priorManager) {
		t.Fatal("file commands ran in maintenance")
	}
	configure("beta/newapp", "restored")
	data["github_poll"] = map[string]any{"every": "20ms"}
	client, log, stop = startStoredLoopService(t, db, config, data, cli.Deps{})
	client.Actor = "operator"
	waitFor(t, healthy)
	// A file publisher runs its command only when a lifecycle transition is pending.
	if err := client.Post(t.Context(), "/v1/items/I1/plan/drop", "", struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		b := batch()
		return b.Cursor > cursorBefore && len(b.Transitions) == 0 && string(b.State) == `{"phase":"restored"}`
	})
	if !bytes.Equal(read("entry-state"), stateBefore) {
		t.Fatalf("restored publisher entry state = %s, want %s", read("entry-state"), stateBefore)
	}
	if len(read("restored-manager")) == 0 {
		t.Fatal("restored manager did not run")
	}
	if b := board(); len(b.Items) != 1 || b.Items[0].ID != "I1" || b.Items[0].Ref != "beta/newapp#1" {
		t.Fatal(b.Items)
	}
	var events []flow.Event
	if err := client.Get(t.Context(), "/v1/events", &events); err != nil {
		t.Fatal(err)
	}
	added := 0
	for _, ev := range events {
		if ev.Type == flow.EvItemAdded {
			added++
		}
	}
	if added != 1 {
		t.Fatalf("item_added count = %d: %+v", added, events)
	}
	stop()
	lines := bytes.Split(bytes.TrimSpace(read("restored-publish")), []byte("\n"))
	for _, line := range lines {
		var tr flow.Transition
		if err := json.Unmarshal(line, &tr); err != nil {
			t.Fatal(err)
		}
		if tr.ItemID != "I1" || tr.Ref != "beta/newapp#1" || tr.Seq <= cursorBefore || tr.Transition != "dropped" {
			t.Fatalf("replayed or incorrect restored transition: %+v", tr)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("restored transitions = %q", lines)
	}
}
