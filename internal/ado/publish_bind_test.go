package ado

import (
	"strings"
	"testing"
)

func sourceChild(m *mirrorServer, id int, tags string) {
	m.items[id] = map[string]any{"id": id, "rev": 1, "fields": map[string]any{
		"System.TeamProject": "acme", "System.WorkItemType": "Task", "System.State": "To Do", "System.Title": "Squad title", "System.Tags": tags,
	}, "relations": []any{map[string]any{"rel": "System.LinkTypes.Hierarchy-Reverse", "url": "https://dev.azure.com/example/acme/_apis/wit/workItems/12"}}}
}

func childTags(m *mirrorServer, id int) string {
	tags, _ := m.items[id]["fields"].(map[string]any)["System.Tags"].(string)
	return tags
}

func TestMirrorBindsImportedChildInsteadOfCreating(t *testing.T) {
	for _, test := range []struct {
		name, tags, want string
		gen              int
		bound            bool
	}{
		{name: "unmarked", tags: "squad", want: "squad; metronome:slice:laptop-a:I3.1:g1", gen: 1, bound: true},
		{name: "own retired prior generation", tags: "squad; metronome:slice-retired:laptop-a:I3.1:g1", want: "squad; metronome:slice:laptop-a:I3.1:g2", gen: 2, bound: true},
		{name: "foreign active", tags: "metronome:slice:laptop-b:I7.1:g1", want: "metronome:slice:laptop-b:I7.1:g1", gen: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newMirrorServer(t)
			sourceChild(m, 150, test.tags)
			o := mirrorOptions(t)
			r := mirrorRecord(1, 1, "slice_created")
			r.PlanGen, r.SliceSourceRef = test.gen, "AB#150"
			input := mirrorInput(r)
			if _, notes, err := publishRound(t, m.az(), o, input); err != nil {
				t.Fatal(err, notes)
			}
			if m.posts != 0 {
				t.Fatalf("created %d children for an imported slice", m.posts)
			}
			if got := childTags(m, 150); got != test.want {
				t.Fatalf("tags %q, want %q", got, test.want)
			}
			state := mirrorState(t, o)
			bound := false
			for _, work := range state.Slices {
				bound = bound || work.ID == 150
			}
			if bound != test.bound {
				t.Fatalf("binding %v, want %v: %+v", bound, test.bound, state.Slices)
			}
			if !test.bound {
				if !strings.Contains(strings.Join(issueCodes(state), ","), "marker_elsewhere") {
					t.Fatalf("foreign child not reported: %+v", state.MetronomeHealth.Issues)
				}
				return
			}
			patches := len(m.patches[150])
			if _, notes, err := publishRound(t, m.az(), o, input); err != nil || m.posts != 0 || childTags(m, 150) != test.want {
				t.Fatal(err, notes, m.posts, childTags(m, 150))
			}
			if len(m.patches[150]) != patches {
				t.Fatalf("replaying the batch patched the child again: %v", m.patches[150])
			}
		})
	}
}

func issueCodes(state publishState) []string {
	var codes []string
	for _, issue := range state.MetronomeHealth.Issues {
		codes = append(codes, issue.Code)
	}
	return codes
}
