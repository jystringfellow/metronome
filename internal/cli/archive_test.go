package cli_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestArchiveCLIAndMCP(t *testing.T) {
	e := newEnv(t)
	e.ok("operator", "workstream", "create", "example")
	file := e.file("backlog.json", map[string]any{"workstream": "example", "items": []flow.BacklogItem{{Ref: "ref", Title: "Old item", Owner: "operator"}}})
	e.ok("operator", "backlog", "sync", file)
	var result flow.Result
	if text := e.ok("operator", "--request-id", "archive", "workstream", "archive", "example", "--json"); json.Unmarshal([]byte(text), &result) != nil || len(result.DroppedItems) != 1 {
		t.Fatal(text)
	}
	for _, args := range [][]string{{"workstream", "list", "--json"}, {"board", "--json"}} {
		if text := e.ok("operator", args...); strings.Contains(text, `"name": "example"`) {
			t.Fatal(text)
		}
	}
	for _, args := range [][]string{{"workstream", "list", "--archived", "--json"}, {"board", "--archived", "--json"}, {"workstream", "show", "example", "--json"}} {
		if text := e.ok("operator", args...); !strings.Contains(text, `"archived": true`) {
			t.Fatal(text)
		}
	}
	for _, args := range [][]string{{"workstream", "list", "--archived"}, {"board", "--archived"}} {
		if text := e.ok("operator", args...); !strings.Contains(text, "archived") {
			t.Fatal(text)
		}
	}
	p := startMCP(t, e.deps(), "--server", e.url, "--as", "operator", "mcp")
	var work struct {
		Workstreams []struct {
			Name     string
			Archived bool
		}
	}
	p.ok("list_work", nil, &work)
	if len(work.Workstreams) != 1 || work.Workstreams[0].Name != "default" {
		t.Fatal(work)
	}
	p.ok("list_work", map[string]any{"archived": true}, &work)
	if len(work.Workstreams) != 2 || !work.Workstreams[1].Archived {
		t.Fatal(work)
	}
	var item struct{ Item flow.Item }
	p.ok("get_item", map[string]any{"item_id": "I1"}, &item)
	if item.Item.ID != "I1" || item.Item.Status != flow.ItemDropped {
		t.Fatal(item)
	}
	e.ok("operator", "workstream", "unarchive", "example")
	e.ok("operator", "backlog", "sync", file)
	if text := e.ok("operator", "board", "--json"); !strings.Contains(text, `"id": "I2"`) {
		t.Fatal(text)
	}
	text := e.ok("operator", "--request-id", "archive", "workstream", "archive", "example", "--json")
	if err := json.Unmarshal([]byte(text), &result); err != nil || !result.Duplicate || len(result.DroppedItems) != 1 || result.DroppedItems[0] != "I1" {
		t.Fatal(text, err)
	}
}

func TestArchiveCLIText(t *testing.T) {
	for _, test := range []struct {
		name    string
		items   []flow.BacklogItem
		dropped string
	}{
		{name: "empty", dropped: "none"},
		{name: "one", items: []flow.BacklogItem{{Ref: "ref", Title: "Work", Owner: "operator"}}, dropped: "I1"},
		{name: "multiple", items: []flow.BacklogItem{{Ref: "first", Title: "First", Owner: "operator"}, {Ref: "second", Title: "Second", Owner: "operator"}}, dropped: "I1, I2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := newEnv(t)
			e.ok("operator", "workstream", "create", "example")
			if len(test.items) > 0 {
				file := e.file("backlog.json", map[string]any{"workstream": "example", "items": test.items})
				e.ok("operator", "backlog", "sync", file)
			}
			if text := e.ok("operator", "workstream", "archive", "example"); text != "archive example; dropped items: "+test.dropped+"\n" {
				t.Fatalf("archive output = %q", text)
			}
			if text := e.ok("operator", "workstream", "unarchive", "example"); text != "unarchive example\n" {
				t.Fatalf("unarchive output = %q", text)
			}
		})
	}
}
