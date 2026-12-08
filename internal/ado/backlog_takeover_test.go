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
		if item.ClaimedBy != "" || item.Owner != "pat@example.com" || item.OwnerDefaulted || item.Takeover == nil || item.Takeover.Assignee != work.AssignedTo || item.Takeover.State != "Active" || item.Started != "Active" {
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
	const noMatch = "take_assigned matches no Assigned To in the query result"
	if result := read(t, work, "", "lee@example.com"); !slices.Equal(result.Notes, []string{noMatch}) {
		t.Fatal(result.Notes)
	}
	if result := read(t, work, "", "pat@example.com"); slices.Contains(result.Notes, noMatch) {
		t.Fatal(result.Notes)
	}
	done := work
	done.ID, done.State = 13, "Done"
	const finishedNote = "AB#13 is Done; finished, not offered"
	if result, err := Backlog([]WorkItem{done}, "", nil, "", "", "pat@example.com"); err != nil || len(result.Items) != 0 || !slices.Equal(result.Notes, []string{finishedNote, noMatch}) {
		t.Fatal(result, err)
	}
	if result, err := Backlog([]WorkItem{done, work}, "", nil, "", "", "pat@example.com"); err != nil || len(result.Items) != 1 || !slices.Equal(result.Notes, []string{finishedNote}) {
		t.Fatal(result, err)
	}
}

func TestTakeAssignedPRDiscovery(t *testing.T) {
	work := WorkItem{ID: 12, Title: "Export", State: "Active", AssignedTo: "pat@example.com", Hyperlinks: []Hyperlink{
		{URL: prURL + "/files"}, {URL: prURL + "/checks"}, {URL: "acme/app#13"},
		{URL: "https://github.com/acme/app/issues/14"}, {URL: "https://github.com/acme/app/pull/15", Comment: "Metronome slice I3.1"},
	}}
	check := func(prs []string, claim, note string, take ...string) []string {
		t.Helper()
		result, err := Backlog([]WorkItem{work}, "", nil, "", "", take...)
		if err != nil || len(result.Items) != 1 {
			t.Fatal(result, err)
		}
		item := result.Items[0]
		if !slices.Equal(item.PRs, prs) || item.ClaimedBy != claim || item.Started != "" ||
			item.PRsComplete != (len(prs) > 0 && claim == "") ||
			!strings.Contains(strings.Join(result.Notes, "\n"), note) || (note == "" && len(result.Notes) != 0) {
			t.Fatal(item, result.Notes)
		}
		return result.Notes
	}
	check(nil, work.AssignedTo, "")
	check([]string{"acme/app#12"}, "", "", work.AssignedTo)
	work.Description = "<p>PR: acme/app#12</p>"
	refs := []string{"acme/app#12"}
	for number := 20; number < 29; number++ {
		work.Hyperlinks = append(work.Hyperlinks, Hyperlink{URL: fmt.Sprintf("https://github.com/acme/app/pull/%d", number)})
		refs = append(refs, fmt.Sprintf("acme/app#%d", number))
	}
	check(refs, "", "", work.AssignedTo)
	work.Hyperlinks = append(work.Hyperlinks, Hyperlink{URL: "https://github.com/acme/app/pull/29"})
	notes := check([]string{"acme/app#12"}, "too many linked pull requests", "remove PR: lines or pull request Hyperlinks until at most 10 remain", work.AssignedTo)
	if strings.Contains(strings.Join(notes, "\n"), "add PR:") {
		t.Fatal(notes)
	}
	work.Hyperlinks, work.Description, work.LinkedPRs = nil, "", 1
	check(nil, "linked pull request", "add a PR: OWNER/NAME#N line or a Hyperlink", work.AssignedTo)
}

func TestTakenPRCoverage(t *testing.T) {
	for _, test := range []struct {
		name       string
		extra      []Hyperlink
		artifacts  int
		complete   bool
		unreadable bool
	}{
		{name: "canonical", complete: true},
		{name: "query", extra: []Hyperlink{{URL: "https://github.com/acme/app/pull/13?x=1"}}, unreadable: true},
		{name: "enterprise", extra: []Hyperlink{{URL: "https://git.example.com/acme/app/Pulls/13"}}, unreadable: true},
		{name: "malformed", extra: []Hyperlink{{URL: "https://%invalid.example.com"}}, unreadable: true},
		{name: "artifact", artifacts: 1},
		{name: "ignored", extra: []Hyperlink{{URL: "https://example.com/doc"}, {URL: "https://example.com/pull/14", Comment: "Metronome slice I1.1"}}, complete: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			item := WorkItem{ID: 12, Title: "Export", State: "Active", AssignedTo: "pat@example.com", LinkedPRs: test.artifacts,
				Hyperlinks: append([]Hyperlink{{URL: prURL}}, test.extra...)}
			result, err := Backlog([]WorkItem{item}, "", nil, "", "", item.AssignedTo)
			if err != nil || len(result.Items) != 1 || result.Items[0].PRsComplete != test.complete ||
				strings.Contains(strings.Join(result.Notes, "\n"), "has a Hyperlink that looks like a pull request but Metronome cannot read it") != test.unreadable {
				t.Fatal(result, err)
			}
		})
	}
	item := WorkItem{ID: 12, Title: "Export", State: "New", Description: "<p>PR: acme/app#12</p>"}
	result, err := Backlog([]WorkItem{item}, "pat", nil, "", "")
	if err != nil || len(result.Items) != 1 || result.Items[0].PRsComplete {
		t.Fatal(result, err)
	}
}
