package ado

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestBacklogSkipsSliceMarkers(t *testing.T) {
	for _, instance := range []string{"", "local", "other"} {
		for _, tag := range []string{"metronome:slice:local:I1.1", "METRONOME:SLICE:other:anything", "metronome:slice-retired:old:I2.3"} {
			items := []WorkItem{
				{ID: 1, Type: "Feature", Title: "Parent", State: "New", Predecessors: []int{2, 3}},
				{ID: 2, Type: "Product Backlog Item", Tags: []string{tag}, Description: "<p>Repo: invalid</p>"},
				{ID: 3, Title: "Done", State: "Done"},
			}
			before, _ := json.Marshal(items)
			got, err := Backlog(items, "pat", []string{"New"}, instance, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Items) != 1 || !slices.Equal(got.Ignored, []string{"AB#2"}) || !slices.Equal(got.Items[0].After, []string{"AB#3"}) || !slices.Equal(got.Predecessors["AB#1"], []string{"AB#2", "AB#3"}) || !strings.Contains(strings.Join(got.Notes, "\n"), "AB#2 carries a slice marker; ignored") {
				t.Fatalf("%s/%s: %+v", instance, tag, got)
			}
			after, _ := json.Marshal(items)
			if string(before) != string(after) {
				t.Fatal("mutated input")
			}
		}
	}
	for _, tag := range []string{"metronome:slice:", "metronome:slice-retired:", "xmetronome:slice:a", "metronome:slices:a", "metronome:claimed:local"} {
		if sliceMarked([]string{tag}) {
			t.Fatalf("false marker: %q", tag)
		}
	}
}

func TestChildTargetStateAndIdentityHelpers(t *testing.T) {
	for _, test := range []struct {
		mapping                map[string]string
		typed                  map[string]map[string]string
		kind, transition, want string
	}{
		{map[string]string{"done": "Closed"}, nil, "Task", "merged", ""},
		{map[string]string{"merged": "", "done": "Closed"}, nil, "Task", "merged", ""},
		{map[string]string{"done": "Closed"}, map[string]map[string]string{"Task": {}}, "task", "merged", ""},
		{map[string]string{"done": "Closed"}, map[string]map[string]string{"Task": {"done": "Done"}}, "TASK", "merged", "Done"},
		{map[string]string{"done": "Closed"}, map[string]map[string]string{"Task": {"merged": "", "done": "Done"}}, "Task", "merged", ""},
		{map[string]string{"done": "Closed"}, map[string]map[string]string{"Task": {"merged": "Merged"}}, "Other", "merged", ""},
		{map[string]string{"done": "Closed"}, nil, "", "claimed", ""},
	} {
		options := PublishOptions{Mapping: test.mapping, TypeMapping: test.typed}
		if got := options.childTargetState(test.kind, test.transition); got != test.want {
			t.Fatalf("%+v: %q", test, got)
		}
	}
	options := PublishOptions{Mapping: map[string]string{"done": "Done"}}
	if options.targetState("Task", "merged") != "" {
		t.Fatal("parent merged changed")
	}
	for _, length := range []int{0, 254, 255, 256} {
		title := strings.Repeat("界", length)
		if got := childTitle(title); len([]rune(got)) != min(length, 255) || !strings.HasPrefix(title, got) {
			t.Fatal(length, got)
		}
	}
	for _, id := range []string{"I1.1", "I123.456"} {
		if !validSliceID(id) {
			t.Fatal(id)
		}
	}
	for _, id := range []string{"I0.1", "I1.0", "I01.1", "I1.01", "i1.1", "I1.1\n", " I1.1", "I1.1.1", "I1"} {
		if validSliceID(id) {
			t.Fatal(id)
		}
	}
	if !includesFold([]string{"Tag"}, "TAG") || includesFold([]string{"tags"}, "tag") {
		t.Fatal("tag matching must be exact")
	}
}

func TestHierarchyRelationsKeepOriginalIndices(t *testing.T) {
	data := []byte(`{"count":1,"value":[{"id":12,"fields":{"System.State":"New"},"relations":[{"rel":"other","url":"other"},{"rel":"System.LinkTypes.Hierarchy-Reverse","url":"https://example.com/1"},{"rel":"Hyperlink","url":"https://example.com/board","attributes":{"comment":"Board"}},{"rel":"System.LinkTypes.Hierarchy-Forward","url":"https://example.com/13"},{"rel":"System.LinkTypes.Dependency-Reverse","url":"https://example.com/2"},{"rel":"ArtifactLink","url":"artifact","attributes":{"name":"Pull Request"}}]}]}`)
	items, err := ParseWorkItems(data)
	if err != nil {
		t.Fatal(err)
	}
	item := items[0]
	if item.Parent != 1 || !slices.Equal(item.Children, []int{13}) || !slices.Equal(item.Predecessors, []int{2}) || item.LinkedPRs != 1 || len(item.Relations) != 6 {
		t.Fatal(item)
	}
	for i, rel := range item.Relations {
		if rel.Index != i {
			t.Fatal(rel)
		}
	}
	for _, id := range []string{"bad", "0", "-1"} {
		if _, err := ParseWorkItems([]byte(strings.Replace(string(data), "example.com/13", "example.com/"+id, 1))); err == nil {
			t.Fatal(id)
		}
	}
}

func TestPatchPreservesOmittedRelations(t *testing.T) {
	original := WorkItem{ID: 12, Rev: 3, Project: "acme", Type: "Feature", State: "New", Links: []string{"old"}, Hyperlinks: []Hyperlink{{"old", "comment"}}, LinkedPRs: 2, Parent: 1, Children: []int{13}, Predecessors: []int{2}, Relations: []Relation{{Index: 4, Rel: "Hyperlink", URL: "old"}}}
	for _, returned := range []string{"", `,"relations":[]`} {
		az := AZ{Run: func(context.Context, ...string) ([]byte, error) {
			return []byte(`{"id":12,"rev":4,"fields":{"System.State":"New","System.TeamProject":"acme"}` + returned + `}`), nil
		}}
		got, err := az.patch(t.Context(), PublishOptions{}, original, []patchOp{{"add", "/relations/-", map[string]any{"rel": "Hyperlink", "url": "new", "attributes": map[string]string{"comment": "new comment"}}}}, "new")
		if err != nil {
			t.Fatal(err)
		}
		if returned != "" {
			if got.Parent != 0 || len(got.Links)+len(got.Children)+len(got.Relations)+got.LinkedPRs != 0 {
				t.Fatal(got)
			}
			continue
		}
		if got.Parent != 1 || got.LinkedPRs != 2 || !slices.Equal(got.Children, original.Children) || !slices.Equal(got.Predecessors, original.Predecessors) || len(got.Links) != 2 || !reflect.DeepEqual(got.Hyperlinks, []Hyperlink{{"old", "comment"}, {"new", "new comment"}}) {
			t.Fatal(got)
		}
		got.Links[0] = "changed"
		got.Hyperlinks[0].Comment = "changed"
		got.Children[0] = 99
		got.Predecessors[0] = 99
		got.Relations[0].URL = "changed"
		if original.Links[0] != "old" || original.Hyperlinks[0].Comment != "comment" || original.Children[0] != 13 || original.Predecessors[0] != 2 || original.Relations[0].URL != "old" {
			t.Fatal("aliased relations")
		}
	}
}

func TestAZExitStatusRedaction(t *testing.T) {
	for _, tc := range []struct {
		diagnostic string
		want       int
	}{
		{"msrest.http_logger: Operation returned an invalid status code 'Forbidden'", 403},
		{"msrest.http_logger: Operation returned an invalid status code 'TooManyRequests'", 429},
		{"msrest.http_logger: Response status: Forbidden", 403},
		{"msrest.http_logger: Response status: TooManyRequests", 429},
		{"unrelated row 429 403", 0}, {"HTTP 403 and HTTP 429", 0},
		{"HTTP 4030", 0}, {"(403) Forbidden", 403}, {"403 (Forbidden)", 403},
		{"HTTP 403", 403}, {"HTTP 429", 429},
		{"HTTP 400", 400}, {"HTTP 404", 404}, {"HTTP 408", 408}, {"HTTP 422", 422}, {"HTTP 500", 500}, {"HTTP 503", 503},
		{"HTTP 409", 409}, {"HTTP 412", 412},
		{"Operation returned an invalid status code 'Conflict'", 409},
		{"Operation returned an invalid status code 'Precondition Failed'", 412},
		{"Operation returned an invalid status code 'PreconditionFailed'", 412},
		{"msrest.http_logger: Response status: Conflict", 409},
		{"msrest.http_logger: Response status: Precondition Failed", 412},
		{"msrest.http_logger: Response status: PreconditionFailed", 412},
		{"409 (Conflict)", 409}, {"(409) Conflict", 409},
		{"412 (Precondition Failed)", 412}, {"(412) PreconditionFailed", 412},
		{"exit status 409", 0}, {"rows: 409 and 412", 0},
	} {
		t.Run(tc.diagnostic, func(t *testing.T) {
			if got := classifyAZStatus([]byte(tc.diagnostic)); got != tc.want {
				t.Fatal(got, tc.want)
			}
			raw := &exec.ExitError{Stderr: []byte(tc.diagnostic + " stderr-sentinel pat-sentinel")}
			_, err := (AZ{Run: func(context.Context, ...string) ([]byte, error) { return []byte("stdout-sentinel"), raw }}).invoke(t.Context(), "", "", "wiql", nil, nil, "GET", "", nil)
			var classified *azExitError
			if !errors.As(err, &classified) || classified.StatusCode != tc.want || strings.Contains(err.Error(), "sentinel") || errors.Unwrap(classified) != nil {
				t.Fatal(err)
			}
		})
	}
	var bounded azStderr
	data := []byte(strings.Repeat("x", maxAZStderr) + " HTTP 403")
	// The tail is kept: --debug logs the HTTP status line near the end of az's stderr.
	if n, err := bounded.Write(data); n != len(data) || err != nil || len(bounded.data) != maxAZStderr || classifyAZStatus(bounded.data) != 403 {
		t.Fatal(n, err, len(bounded.data))
	}
	var head azStderr
	data = []byte("HTTP 403 " + strings.Repeat("x", maxAZStderr))
	if n, err := head.Write(data); n != len(data) || err != nil || len(head.data) != maxAZStderr || classifyAZStatus(head.data) != 0 {
		t.Fatal(n, err, len(head.data))
	}
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("AZURE_DEVOPS_EXT_PAT", "pat-sentinel")
	script := `#!/bin/sh
printf '%s' 'stdout-sentinel'
printf '%s' "HTTP 403 stderr-sentinel $AZURE_DEVOPS_EXT_PAT" >&2
exit 7
`
	if err := os.WriteFile(filepath.Join(dir, "az"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, invoke := range []bool{false, true} {
		var data []byte
		var err error
		if invoke {
			data, err = (AZ{}).invoke(t.Context(), "https://example.com", "acme", "workitems", nil, nil, "POST", "", nil)
		} else {
			data, err = runAZ(t.Context())
		}
		var exit *azExitError
		if data != nil || !errors.As(err, &exit) || exit.StatusCode != 403 || exit.ExitCode != 7 {
			t.Fatalf("%v %+v %v", invoke, exit, err)
		}
		for _, secret := range []string{"stdout-sentinel", "stderr-sentinel", "pat-sentinel"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatal(err)
			}
		}
		if errors.Unwrap(exit) != nil {
			t.Fatal("raw cause exposed")
		}
	}
	exit := &exec.ExitError{Stderr: []byte("HTTP 429 stderr-sentinel")}
	_, err := (AZ{Run: func(context.Context, ...string) ([]byte, error) { return []byte("stdout-sentinel"), exit }}).invoke(t.Context(), "", "", "wiql", nil, nil, "GET", "", nil)
	var classified *azExitError
	if !errors.As(err, &classified) || classified.StatusCode != 429 || strings.Contains(err.Error(), "sentinel") {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = (AZ{Run: func(context.Context, ...string) ([]byte, error) { return nil, exit }}).invoke(canceled, "", "", "wiql", nil, nil, "GET", "", nil)
	if errors.As(err, &classified) {
		t.Fatal("canceled exit classified")
	}
}
