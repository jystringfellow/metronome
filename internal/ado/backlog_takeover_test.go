package ado

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestTakeAssignedBacklog(t *testing.T) {
	work := WorkItem{ID: 12, Title: "Export", State: "Active", AssignedTo: "PAT@example.com"}
	read := func(t *testing.T, work WorkItem, assignee string, take ...string) Result {
		t.Helper()
		result, err := Backlog([]WorkItem{work}, "", []string{"New"}, "laptop-a", assignee, take...)
		if err != nil || len(result.Items) != 1 {
			t.Fatal(result, err)
		}
		return result
	}
	if item := read(t, work, "").Items[0]; item.ClaimedBy != work.AssignedTo || item.Takeover != nil || item.Started != "" {
		t.Fatal(item)
	}
	for _, assignee := range []string{"", "pat@example.com"} {
		own := work
		own.Tags = []string{claimTag}
		item := read(t, own, assignee, "pat@example.com").Items[0]
		if item.ClaimedBy != "" || item.Owner != work.AssignedTo || item.OwnerDefaulted || item.Takeover == nil || item.Takeover.Assignee != work.AssignedTo || item.Takeover.State != "Active" || item.Started != "Active" {
			t.Fatal(item)
		}
	}
	foreign := work
	foreign.Tags = []string{claimTag, "metronome:claimed:other"}
	if _, err := Backlog([]WorkItem{foreign}, "", []string{"New"}, "laptop-a", ""); err == nil || !strings.Contains(err.Error(), "pass --assignee") {
		t.Fatal(err)
	}
	if item := read(t, foreign, "", "pat@example.com").Items[0]; item.ClaimedBy != "other" || item.Started != "" || item.Takeover == nil {
		t.Fatal(item)
	}
	ready := work
	ready.State = "new"
	if item := read(t, ready, "", "pat@example.com").Items[0]; item.Started != "" || item.Takeover == nil || item.ClaimedBy != "" {
		t.Fatal(item)
	}
	long := work
	long.State = " \x00" + strings.Repeat("é", 250)
	if item := read(t, long, "", "pat@example.com").Items[0]; item.Started != strings.Repeat("é", 200) || item.Takeover == nil || item.Takeover.State != item.Started {
		t.Fatal(item)
	}
	if result := read(t, work, "", "lee@example.com"); !slices.Equal(result.Notes, []string{"take_assigned matches no Assigned To in the query result"}) {
		t.Fatal(result.Notes)
	}
	work.State = "Done"
	if result, err := Backlog([]WorkItem{work}, "", nil, "", "", "pat@example.com"); err != nil || len(result.Items) != 0 || len(result.Notes) != 1 || !strings.Contains(result.Notes[0], "finished") {
		t.Fatal(result, err)
	}
}

func TestTakeAssignedPRDiscovery(t *testing.T) {
	work := WorkItem{ID: 12, Title: "Export", State: "Active", AssignedTo: "pat@example.com", Hyperlinks: []Hyperlink{
		{URL: prURL + "/files"}, {URL: prURL + "/checks"}, {URL: "acme/app#13"},
		{URL: "https://github.com/acme/app/issues/14"}, {URL: "https://github.com/acme/app/pull/15", Comment: "Metronome slice I3.1"},
	}}
	check := func(prs []string, claim, note string, take ...string) {
		t.Helper()
		result, err := Backlog([]WorkItem{work}, "", nil, "", "", take...)
		if err != nil || len(result.Items) != 1 {
			t.Fatal(result, err)
		}
		item := result.Items[0]
		if !slices.Equal(item.PRs, prs) || item.ClaimedBy != claim || item.Started != "" || !strings.Contains(strings.Join(result.Notes, "\n"), note) {
			t.Fatal(item, result.Notes)
		}
	}
	check(nil, work.AssignedTo, "")
	check([]string{"acme/app#12"}, "", "", work.AssignedTo)
	work.Description = "<p>PR: acme/app#12</p>"
	for number := 20; number < 30; number++ {
		work.Hyperlinks = append(work.Hyperlinks, Hyperlink{URL: fmt.Sprintf("https://github.com/acme/app/pull/%d", number)})
	}
	check([]string{"acme/app#12"}, "too many linked pull requests", "more than 10 linked pull requests", work.AssignedTo)
	work.Hyperlinks, work.Description, work.LinkedPRs = nil, "", 1
	check(nil, "linked pull request", "add a PR: OWNER/NAME#N line or a Hyperlink", work.AssignedTo)
}
