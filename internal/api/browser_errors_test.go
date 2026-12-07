package api_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"testing"
)

type browserErrorEntry struct {
	Path   string
	Status int
}

type browserLogEntry struct{ Level, URL, Text string }

var browserHTTPStatus = regexp.MustCompile(`\bstatus of (\d{3})\b`)

func (entry browserLogEntry) httpError() (browserErrorEntry, bool) {
	parsed, err := url.Parse(entry.URL)
	match := browserHTTPStatus.FindStringSubmatch(entry.Text)
	if err != nil || parsed.Path == "" || match == nil {
		return browserErrorEntry{}, false
	}
	status, _ := strconv.Atoi(match[1])
	return browserErrorEntry{parsed.Path, status}, true
}

type errorAllowance struct{ remaining, optional []browserErrorEntry }

func (allowance *errorAllowance) observe(entry browserErrorEntry) error {
	if index := slices.Index(allowance.remaining, entry); index >= 0 {
		allowance.remaining = slices.Delete(allowance.remaining, index, index+1)
		return nil
	}
	if slices.Contains(allowance.optional, entry) {
		return nil
	}
	return fmt.Errorf("unexpected Chromium error: %s status %d", entry.Path, entry.Status)
}

func (allowance errorAllowance) missing() []browserErrorEntry {
	return allowance.remaining
}

func TestBrowserErrorAllowance(t *testing.T) {
	whoami := browserErrorEntry{"/v1/whoami", 401}
	allowance := errorAllowance{remaining: []browserErrorEntry{whoami}}
	if !slices.Equal(allowance.missing(), []browserErrorEntry{whoami}) {
		t.Fatal("unobserved expectation did not fail the allowance")
	}
	if err := allowance.observe(browserErrorEntry{"/v1/board", 401}); err == nil {
		t.Fatal("unexpected entry was allowed")
	}
	var details struct{ Entry browserLogEntry }
	if err := json.Unmarshal([]byte(`{"entry":{"level":"error","url":"https://example.com/v1/whoami?example=1","text":"Failed to load resource: the server responded with a status of 401 (Unauthorized)"}}`), &details); err != nil {
		t.Fatal(err)
	}
	entry, ok := details.Entry.httpError()
	if !ok || entry != whoami {
		t.Fatalf("parsed entry: %+v, valid: %t", entry, ok)
	}
	if err := allowance.observe(entry); err != nil || len(allowance.missing()) != 0 {
		t.Fatalf("expected exact match, got %v and missing %v", err, allowance.missing())
	}
	if err := allowance.observe(entry); err == nil {
		t.Fatal("duplicate entry was allowed")
	}
	board := browserErrorEntry{"/v1/board", 401}
	allowance.optional = []browserErrorEntry{board}
	if len(allowance.missing()) != 0 || allowance.observe(board) != nil || allowance.observe(board) != nil || allowance.observe(entry) == nil {
		t.Fatal("optional entries should match any number of times without allowing unrelated errors")
	}
}
