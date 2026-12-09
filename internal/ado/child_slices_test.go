package ado

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func childParent(children ...int) WorkItem {
	return WorkItem{ID: 10, Title: "Export records", State: "New", Project: "Team", Type: "Product Backlog Item", Description: "<p>Export the records.</p><p>Repo: acme/app</p>", Children: children}
}

func childTask(id int, title string, tags ...string) WorkItem {
	return WorkItem{ID: id, Title: title, State: "To Do", Project: "Team", Type: "Task", Parent: 10, Tags: tags, AcceptanceCriteria: "<ul><li>" + title + " works</li></ul>"}
}

func importChildren(t *testing.T, items []WorkItem, children []WorkItem) Result {
	t.Helper()
	result, err := Backlog(items, "pat", []string{"New", "To Do"}, "team", "bot")
	if err != nil {
		t.Fatal(err)
	}
	return ImportChildSlices(result, items, children, "Task", "team")
}

func notesContain(t *testing.T, result Result, text string) {
	t.Helper()
	if !strings.Contains(strings.Join(result.Notes, "\n"), text) {
		t.Fatalf("notes %q do not contain %q", result.Notes, text)
	}
}

func TestImportChildSlicesReadsOpenChildren(t *testing.T) {
	schema := childTask(11, "Schema")
	schema.Description = "<p>Migrate the schema.</p><p>Repo: acme/db</p><p>PR: acme/db#3</p>"
	schema.Hyperlinks = []Hyperlink{{URL: "https://github.com/acme/db/pull/4"}, {URL: "https://example.com/board/items/I1", Comment: "Metronome slice I1.1"}}
	export := childTask(12, "Export")
	export.Predecessors = []int{11, 99}
	docs := childTask(13, "Docs")
	docs.Type = "Bug"
	closed := childTask(14, "Closed")
	closed.State = "Done"
	result := importChildren(t, []WorkItem{childParent(11, 12, 13, 14)}, []WorkItem{schema, export, docs, closed})
	if len(result.Items) != 1 {
		t.Fatal(result)
	}
	got := result.Items[0]
	want := []flow.SliceSpec{
		{Title: "Schema", Repo: "acme/db", Criteria: []string{"Schema works"}, Approvers: []string{}, SourceRef: "AB#11", PRs: []string{"acme/db#3", "acme/db#4"}, Notes: "Migrate the schema."},
		{Title: "Export", Repo: "acme/app", Criteria: []string{"Export works"}, Approvers: []string{}, SourceRef: "AB#12", After: []int{1}},
	}
	if !slices.EqualFunc(got.Slices, want, func(a, b flow.SliceSpec) bool {
		return a.Title == b.Title && a.Repo == b.Repo && slices.Equal(a.Criteria, b.Criteria) && a.SourceRef == b.SourceRef && slices.Equal(a.PRs, b.PRs) && slices.Equal(a.After, b.After) && a.Notes == b.Notes
	}) {
		t.Fatalf("slices = %+v", got.Slices)
	}
	if len(got.PRs) != 0 || got.ClaimedBy != "" {
		t.Fatalf("child PRs or a hold leaked onto the parent: %+v", got)
	}
	notesContain(t, result, "AB#12 waits on AB#99, which is not an open Task sibling")
	if _, err := flowNormalise(result.Items); err != nil {
		t.Fatal(err)
	}
}

// flowNormalise runs the imported backlog through the engine's intake, so the ado output and the flow contract cannot drift apart.
func flowNormalise(items []flow.BacklogItem) (flow.Result, error) {
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	engine, err := flow.NewEngine(context.Background(), cfg, store.NewMemory(), time.Now)
	if err != nil {
		return flow.Result{}, err
	}
	return engine.IntakeBacklog(context.Background(), "pat", "", "default", items)
}

func TestImportChildSlicesMarkers(t *testing.T) {
	for _, test := range []struct {
		name  string
		tags  [][]string
		held  string
		slice []string
	}{
		{name: "own active", tags: [][]string{{"metronome:slice:team:I3.1:g1"}}, slice: []string{"AB#11"}},
		{name: "own retired prior generation", tags: [][]string{{"Metronome:Slice-Retired:team:I3.1:g1"}}, slice: []string{"AB#11"}},
		{name: "foreign retired", tags: [][]string{{"metronome:slice-retired:other:I9.1:g2"}}, slice: []string{"AB#11"}},
		{name: "mixed own and unmarked", tags: [][]string{{"metronome:slice-retired:team:I3.1:g1"}, nil, {"metronome:slice:team:I3.2:g1"}}, slice: []string{"AB#11", "AB#12", "AB#13"}},
		{name: "foreign active", tags: [][]string{nil, {"metronome:slice:other:I9.1:g1"}}, held: "child work item AB#12 carries another instance's slice marker (other)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := childParent()
			var children []WorkItem
			for index, tags := range test.tags {
				id := 11 + index
				parent.Children = append(parent.Children, id)
				children = append(children, childTask(id, "Child", tags...))
			}
			result := importChildren(t, []WorkItem{parent}, children)
			got := result.Items[0]
			if test.held != "" {
				notesContain(t, result, "AB#10 is held: "+test.held)
				if got.ClaimedBy == "" || got.Slices != nil {
					t.Fatalf("foreign child did not hold the parent: %+v", got)
				}
				return
			}
			var refs []string
			for _, spec := range got.Slices {
				refs = append(refs, spec.SourceRef)
			}
			if !slices.Equal(refs, test.slice) || got.ClaimedBy != "" {
				t.Fatalf("slices %v, claimed %q", refs, got.ClaimedBy)
			}
		})
	}
}

func TestImportChildSlicesHolds(t *testing.T) {
	t.Run("parent names PRs", func(t *testing.T) {
		parent := childParent(11)
		parent.Description += "<p>PR: acme/app#9</p>"
		result := importChildren(t, []WorkItem{parent}, []WorkItem{childTask(11, "Schema")})
		notesContain(t, result, "AB#10 is held: it names PRs acme/app#9 and has open Task children")
		if got := result.Items[0]; got.ClaimedBy == "" || got.Slices != nil {
			t.Fatal(got)
		}
	})
	t.Run("child parse error holds only that parent", func(t *testing.T) {
		parent := childParent(11)
		parent.Description = "<p>No repo here.</p>"
		other := WorkItem{ID: 20, Title: "Other", State: "New", Project: "Team", Type: "Product Backlog Item", Description: "<p>Repo: acme/app</p>"}
		result := importChildren(t, []WorkItem{parent, other}, []WorkItem{childTask(11, "Schema")})
		notesContain(t, result, "AB#10 is held: child work item AB#11: needs a Repo: OWNER/NAME line")
		if len(result.Items) != 2 || result.Items[0].ClaimedBy == "" || result.Items[1].ClaimedBy != "" || len(result.Items[1].Slices) != 1 {
			t.Fatalf("%+v", result.Items)
		}
	})
	t.Run("children in the query result are not offered twice", func(t *testing.T) {
		child := childTask(11, "Schema")
		child.Description = "<p>Repo: acme/app</p>"
		result := importChildren(t, []WorkItem{childParent(11), child}, nil)
		if len(result.Items) != 1 || result.Items[0].Ref != "AB#10" || !slices.Equal(result.Ignored, []string{"AB#11"}) {
			t.Fatalf("%+v ignored %v", result.Items, result.Ignored)
		}
		notesContain(t, result, "AB#11 is an open child of AB#10")
	})
}

func TestBacklogWithoutSliceTypeIgnoresChildren(t *testing.T) {
	parent := childParent(11, 12)
	child := childTask(11, "Schema")
	child.Description = "<p>Repo: acme/app</p>"
	result, err := Backlog([]WorkItem{parent, child}, "pat", []string{"New", "To Do"}, "team", "bot")
	if err != nil || len(result.Items) != 2 || len(result.Ignored) != 0 {
		t.Fatal(result, err)
	}
	if got := result.Items[0]; len(got.Slices) != 1 || got.Slices[0].SourceRef != "" || got.Slices[0].Title != "Export records" {
		t.Fatalf("default adoption changed: %+v", got.Slices)
	}
}
