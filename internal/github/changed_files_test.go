package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestPRChangedFiles(t *testing.T) {
	for _, test := range []struct {
		name                          string
		changed, available, calls     int
		failPage, want                int
		truncated, malformed, invalid bool
		overlap                       bool
	}{
		{name: "two pages", changed: 150, available: 150, calls: 2, want: 150},
		{name: "exact cap", changed: 300, available: 300, calls: 3, want: 300},
		{name: "beyond cap", changed: 301, available: 301, calls: 3, want: 300, truncated: true},
		{name: "zero", calls: 1},
		{name: "short", changed: 150, available: 149, calls: 2, invalid: true},
		{name: "page error", changed: 150, available: 150, calls: 2, failPage: 2, invalid: true},
		{name: "overlapping pages", changed: 150, available: 150, calls: 2, overlap: true, invalid: true},
		{name: "malformed filename", changed: 1, calls: 1, malformed: true, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			reader := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				calls++
				want := []string{"api", "--method", "GET", fmt.Sprintf("repos/acme/app/pulls/7/files?per_page=100&page=%d", calls)}
				if !slices.Equal(args, want) {
					t.Fatalf("command: %v, want %v", args, want)
				}
				if calls == test.failPage {
					return nil, errors.New("private failure")
				}
				if test.malformed {
					return []byte(`[{"filename":null}]`), nil
				}
				files := []map[string]string{}
				for idx := (calls - 1) * 100; idx < min(test.available, calls*100); idx++ {
					pathIndex := idx
					if test.overlap && idx == 100 {
						pathIndex--
					}
					files = append(files, map[string]string{"filename": fmt.Sprintf("src/%03d", pathIndex), "patch": "ignored"})
				}
				return json.Marshal(files)
			}}
			paths, truncated, err := reader.PRChangedFiles(t.Context(), "acme/app", 7, test.changed)
			if (err != nil) != test.invalid || err != nil && strings.Contains(err.Error(), "private") || calls != test.calls || len(paths) != test.want || truncated != test.truncated {
				t.Fatalf("paths=%d truncated=%v calls=%d err=%v", len(paths), truncated, calls, err)
			}
			for idx, name := range paths {
				if name != fmt.Sprintf("src/%03d", idx) {
					t.Fatalf("out of order path: %s", name)
				}
			}
		})
	}
}

func TestPRChangedFilesEncodedByteCap(t *testing.T) {
	name := strings.Repeat("é\"<", 6553) + "ab"
	for _, test := range []struct {
		label     string
		changed   int
		extra     bool
		truncated bool
		invalid   bool
	}{
		{label: "another filename exceeds cap", changed: 2, extra: true, truncated: true},
		{label: "exact fit complete", changed: 1},
		{label: "exact fit on incomplete short page", changed: 2, invalid: true},
	} {
		t.Run(test.label, func(t *testing.T) {
			calls := 0
			reader := GH{Run: func(context.Context, ...string) ([]byte, error) {
				calls++
				files := []map[string]string{{"filename": name}}
				if test.extra {
					files = append(files, map[string]string{"filename": "next"})
				}
				return json.Marshal(files)
			}}
			paths, truncated, err := reader.PRChangedFiles(t.Context(), "acme/app", 7, test.changed)
			if test.invalid {
				if calls != 1 || err == nil || paths != nil || truncated {
					t.Fatalf("calls=%d paths=%d truncated=%v err=%v", calls, len(paths), truncated, err)
				}
				return
			}
			encoded, _ := json.Marshal(paths)
			if calls != 1 || err != nil || truncated != test.truncated || !slices.Equal(paths, []string{name}) || len(encoded) != 64<<10 {
				t.Fatalf("calls=%d paths=%d encoded=%d truncated=%v err=%v", calls, len(paths), len(encoded), truncated, err)
			}
		})
	}
}

func TestPRChangedFilesEncodedByteCapAcrossPages(t *testing.T) {
	const pageSize, changed, wantPaths, maxBytes = 100, 201, 163, 64 << 10
	allPaths := make([]string, changed)
	for index := range allPaths {
		allPaths[index] = fmt.Sprintf("src/%03d", index)
		if index >= pageSize {
			allPaths[index] += "/" + strings.Repeat("x", 1013)
		}
	}
	calls := 0
	reader := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		calls++
		if calls > 2 {
			t.Fatalf("requested page %d after hitting the byte cap: %v", calls, args)
		}
		want := []string{"api", "--method", "GET", fmt.Sprintf("repos/acme/app/pulls/7/files?per_page=100&page=%d", calls)}
		if !slices.Equal(args, want) {
			t.Fatalf("command: %v, want %v", args, want)
		}
		files := make([]map[string]string, 0, pageSize)
		for _, name := range allPaths[(calls-1)*pageSize : calls*pageSize] {
			files = append(files, map[string]string{"filename": name})
		}
		return json.Marshal(files)
	}}
	paths, truncated, err := reader.PRChangedFiles(t.Context(), "acme/app", 7, changed)
	if err != nil || calls != 2 || !truncated || !slices.Equal(paths, allPaths[:wantPaths]) {
		t.Fatalf("calls=%d paths=%d truncated=%v err=%v; want two pages and the first %d paths", calls, len(paths), truncated, err, wantPaths)
	}
	encoded, _ := json.Marshal(paths)
	withNext, _ := json.Marshal(allPaths[:wantPaths+1])
	if len(encoded) > maxBytes || len(withNext) <= maxBytes {
		t.Fatalf("encoded prefix=%d bytes, with next filename=%d bytes, cap=%d", len(encoded), len(withNext), maxBytes)
	}
}

func TestNumberedPRRouteMetadata(t *testing.T) {
	reader := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		fields := strings.Split(args[len(args)-1], ",")
		if !slices.Contains(fields, "baseRefOid") || !slices.Contains(fields, "baseRefName") || !slices.Contains(fields, "changedFiles") {
			t.Fatalf("missing route fields: %v", args)
		}
		return []byte(`{"number":7,"headRefOid":"head","baseRefOid":"base","baseRefName":"main","changedFiles":0}`), nil
	}}
	pr, err := reader.PR(t.Context(), "acme/app", 7)
	if err != nil || pr.HeadSHA != "head" || pr.BaseSHA != "base" || pr.BaseRef != "main" || pr.ChangedFiles == nil || *pr.ChangedFiles != 0 {
		t.Fatalf("numbered PR: %+v (%v)", pr, err)
	}
	missing, err := ParsePR("acme/app", []byte(`{"number":7}`))
	if err != nil || missing.ChangedFiles != nil {
		t.Fatalf("absent changedFiles: %+v (%v)", missing, err)
	}
}
