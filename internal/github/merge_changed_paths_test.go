package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/githubapp"
)

func TestMergeChangedPathsBracket(t *testing.T) {
	const endpoint = "repos/acme/app/pulls/7"
	metadata := func(head, base, state string, number, count int) string {
		return fmt.Sprintf(`{"number":%d,"state":%q,"head":{"sha":%q},"base":{"ref":%q},"changed_files":%d}`, number, state, head, base, count)
	}
	const rename = `{"filename":"new.go","status":"renamed","previous_filename":"old.go"}`
	const malformedRename = `{"filename":"new.go","status":"renamed"}`
	page := []map[string]string{}
	for index := range 100 {
		page = append(page, map[string]string{"filename": fmt.Sprintf("file-%d", index), "status": "modified"})
	}
	full, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, before, after string
		count, want         int
		pages               []string
		invalid, truncated  bool
	}{
		{name: "two pages including rename", count: 101, pages: []string{string(full), "[" + rename + "]"}, want: 102},
		{name: "same count different head before files", count: 101, before: metadata("next", "main", "open", 7, 101), invalid: true},
		{name: "same count different head during pagination", count: 101, pages: []string{string(full), "[" + rename + "]"}, after: metadata("next", "main", "open", 7, 101), invalid: true},
		{name: "base moved", count: 1, pages: []string{"[" + rename + "]"}, after: metadata("head", "other", "open", 7, 1), invalid: true},
		{name: "wrong PR", count: 1, before: metadata("head", "main", "open", 8, 1), invalid: true},
		{name: "closed PR", count: 1, before: metadata("head", "main", "closed", 7, 1), invalid: true},
		{name: "different count", count: 1, before: metadata("head", "main", "open", 7, 2), invalid: true},
		{name: "incomplete rename", count: 1, pages: []string{"[" + malformedRename + "]"}, invalid: true},
		{name: "incomplete rename and changed head", count: 1, pages: []string{"[" + malformedRename + "]"}, after: metadata("next", "main", "open", 7, 1), invalid: true},
		{name: "short list", count: 101, pages: []string{string(full), "[]"}, invalid: true},
		{name: "overlong list", count: 1, pages: []string{string(full)}, invalid: true},
		{name: "not a list", count: 1, pages: []string{"null"}, invalid: true},
		{name: "zero entries", count: 0, pages: []string{"[]"}},
		{name: "entry cap", count: 301, truncated: true},
		{name: "head changed before entry cap", count: 301, before: metadata("next", "main", "open", 7, 301), invalid: true},
		{name: "byte cap", count: 1, pages: []string{fmt.Sprintf(`[{"filename":%q}]`, strings.Repeat("x", 64<<10))}, truncated: true},
		{name: "head changed before byte cap", count: 1, pages: []string{fmt.Sprintf(`[{"filename":%q}]`, strings.Repeat("x", 64<<10))}, after: metadata("next", "main", "open", 7, 1), invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defaultMetadata := metadata("head", "main", "open", 7, tc.count)
			before := tc.before
			if before == "" {
				before = defaultMetadata
			}
			commands := []ghExchange{{args: []string{"api", "--method", "GET", endpoint}, response: before}}
			for index, response := range tc.pages {
				commands = append(commands, ghExchange{args: []string{"api", "--method", "GET", fmt.Sprintf("%s/files?per_page=100&page=%d", endpoint, index+1)}, response: response})
			}
			if len(tc.pages) > 0 || tc.after != "" {
				after := tc.after
				if after == "" {
					after = defaultMetadata
				}
				commands = append(commands, ghExchange{args: []string{"api", "--method", "GET", endpoint}, response: after})
			}
			gh, check := exchanges(t, commands)
			paths, truncated, err := gh.PRMergeChangedPaths(context.Background(), "acme/app", 7, "head", tc.count)
			if (err != nil) != tc.invalid || truncated != tc.truncated || len(paths) != tc.want || ((tc.invalid || tc.truncated) && paths != nil) {
				t.Fatalf("paths=%v truncated=%v err=%v", paths, truncated, err)
			}
			if tc.invalid {
				want := ErrMergeHeadUnverified
				if len(tc.pages) > 0 && tc.after == "" {
					want = ErrMergePathsUnavailable
				}
				if !errors.Is(err, want) {
					t.Fatalf("expected %v, got %v", want, err)
				}
			}
			if tc.want == 102 && (!slices.Contains(paths, "old.go") || !slices.Contains(paths, "new.go")) {
				t.Fatal("both rename paths must be present")
			}
			check()
		})
	}
}

func TestMergeChangedPathsTransportErrors(t *testing.T) {
	const endpoint = "repos/acme/app/pulls/7"
	metadata := ghExchange{args: []string{"api", "--method", "GET", endpoint}, response: `{"number":7,"state":"open","head":{"sha":"head"},"base":{"ref":"main"},"changed_files":1}`}
	for _, cause := range []error{githubapp.ErrNotInstalled, context.Canceled} {
		for _, stage := range []string{"before", "files", "after"} {
			t.Run(cause.Error()+"/"+stage, func(t *testing.T) {
				before, after := metadata, metadata
				files := ghExchange{args: []string{"api", "--method", "GET", endpoint + "/files?per_page=100&page=1"}, response: `[{"filename":"example.go"}]`}
				want := ErrMergeHeadUnverified
				switch stage {
				case "before":
					before.err = cause
				case "files":
					files.err, want = cause, ErrMergePathsUnavailable
				case "after":
					after.err = cause
				}
				commands := []ghExchange{before}
				if stage != "before" {
					commands = append(commands, files, after)
				}
				gh, check := exchanges(t, commands)
				paths, truncated, err := gh.PRMergeChangedPaths(t.Context(), "acme/app", 7, "head", 1)
				if paths != nil || truncated || !errors.Is(err, want) || !errors.Is(err, cause) {
					t.Fatalf("lost error classification or cause: %v, %v, %v", paths, truncated, err)
				}
				check()
			})
		}
	}
}
