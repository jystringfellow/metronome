package ado

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/github"
)

func TestBacklogClaimTags(t *testing.T) {
	for _, test := range []struct {
		instance string
		tags     []string
		claimed  string
	}{
		{"laptop-a", []string{"Metronome:Claimed:laptop-a"}, ""},
		{"laptop-a", []string{"metronome:claimed:laptop-c", "metronome:claimed:laptop-a", "metronome:claimed:laptop-b"}, "laptop-b,laptop-c"},
		{"", []string{"metronome:claimed:laptop-a"}, "laptop-a"},
		{"laptop-a", []string{"metronome:claimed:"}, "pat@example.com"},
		{"laptop-a", []string{"metronome:claimed:", "metronome:claimed:laptop-b"}, "laptop-b"},
	} {
		item := WorkItem{ID: 12, Title: "Export", State: "Committed", AssignedTo: "pat@example.com", Tags: append(slices.Clone(test.tags), "export")}
		result, err := Backlog([]WorkItem{item}, "pat", []string{"New"}, test.instance, "bot")
		if err != nil || len(result.Items) != 1 || result.Items[0].ClaimedBy != test.claimed || !slices.Equal(result.Items[0].Labels, []string{"export"}) {
			t.Fatal(result, err)
		}
	}
}

func TestBacklogMapping(t *testing.T) {
	items, err := ParseWorkItems([]byte(batchFixture))
	if err != nil {
		t.Fatal(err)
	}
	items[0].Description += `<p>Repo: acme/app</p>`
	items[0].Predecessors = append(items[0].Predecessors, 3, 99)
	items = append(items, WorkItem{ID: 3, State: "Done", Tags: []string{"tier:bad"}}, WorkItem{ID: 4, State: "Removed"}, WorkItem{ID: 5, Title: "Committed", State: "Committed"}, WorkItem{ID: 6, Title: "Ready", State: "To Do", Rank: items[0].Rank, AcceptanceCriteria: "<p>Repo: acme/app</p><p>Check one</p>"})
	result, err := Backlog(items, "pat", strings.Split(DefaultReadyStates, ","), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 4 {
		t.Fatal(result)
	}
	first, second, third, last := result.Items[0], result.Items[1], result.Items[2], result.Items[3]
	if first.Ref != "AB#1" || first.Intent != `"Export" <records>` || first.Owner != "pat" || first.ClaimedBy != "" || *first.PredictedTier != 0 || !reflect.DeepEqual(first.Labels, []string{"export"}) || first.Slices[0].Repo != "acme/app" || !reflect.DeepEqual(first.Slices[0].Criteria, []string{"CSV"}) {
		t.Fatal(first)
	}
	if second.Ref != "AB#6" || !reflect.DeepEqual(second.Slices[0].Criteria, []string{"Check one"}) || third.Ref != "AB#2" || third.Owner != "rev@example.com" || third.ClaimedBy != third.Owner || len(third.Slices) != 0 || last.Ref != "AB#5" || last.ClaimedBy != "state Committed" {
		t.Fatal(second, third, last)
	}
	notes := strings.Join(result.Notes, "\n")
	for _, want := range []string{"AB#3 is Done", "AB#4 is Removed", "AB#1 waits on AB#99, which is outside"} {
		if !strings.Contains(notes, want) {
			t.Fatal(notes)
		}
	}
	if strings.Contains(notes, "waits on AB#3") || strings.Contains(notes, "waits on AB#2") || !slices.Equal(first.After, []string{"AB#2", "AB#3"}) || !reflect.DeepEqual(result.Predecessors["AB#1"], []string{"AB#2", "AB#3", "AB#99"}) {
		t.Fatal(result)
	}
	result, err = Backlog(items, "pat", []string{"committed", "done"}, "", "")
	if err != nil || len(result.Items) != 4 || result.Items[3].ClaimedBy != "" || result.Items[0].ClaimedBy != "state New" {
		t.Fatal(result, err)
	}
}

func TestBacklogDetails(t *testing.T) {
	const directives = "<p>Repo: acme/app</p><p>PR: acme/app#7</p>"
	long := strings.Repeat("界", 4001)
	for _, tc := range []struct{ name, description, intent, details string }{
		{"formatted", "<h2>Problem</h2><p>Exports fail:</p><ul><li>one</li><li>two &#27;x</li></ul>" + directives + "<p>Proposal text</p>", "Exports fail:", "Problem\n\nExports fail:\n\n- one\n\n- two x\n\nProposal text"},
		{"capped", "<h2>" + long + "</h2>", "", github.CapDetails(long)},
		{"directives only", directives, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := Backlog([]WorkItem{{ID: 1, State: "New", Title: "Export", Description: tc.description, AcceptanceCriteria: "<p>Check output</p>"}}, "pat", []string{"New"}, "", "")
			if err != nil || len(result.Items) != 1 {
				t.Fatal(result, err)
			}
			item := result.Items[0]
			if item.Intent != tc.intent || item.Details != tc.details || utf8.RuneCountInString(item.Details) > 4000 ||
				(tc.name == "capped" && !strings.HasSuffix(item.Details, "…")) {
				t.Fatalf("intent = %q, details = %q", item.Intent, item.Details)
			}
		})
	}
}

func TestBacklogCarriesFinishedPredecessors(t *testing.T) {
	items := []WorkItem{{ID: 1, Title: "Predecessor", State: "Closed"}, {ID: 2, Title: "Successor", State: "New", Predecessors: []int{1, 1}}}
	result, err := Backlog(items, "pat", []string{"New"}, "", "")
	if err != nil || len(result.Items) != 1 || result.Items[0].Ref != "AB#2" || !slices.Equal(result.Items[0].After, []string{"AB#1"}) || !strings.Contains(strings.Join(result.Notes, "\n"), "AB#1 is Closed") {
		t.Fatal(result, err)
	}
	items[1].Description = "PR: acme/app#7"
	result, err = Backlog(items, "pat", []string{"New"}, "", "")
	if err != nil || len(result.Items) != 1 || len(result.Items[0].After) != 0 || !slices.Equal(result.Items[0].PRs, []string{"acme/app#7"}) || strings.Count(strings.Join(result.Notes, "\n"), "AB#2 names PRs; after AB#1 is not carried") != 1 {
		t.Fatal(result, err)
	}
}

func TestBacklogOmitsPredecessorsForAdoption(t *testing.T) {
	items := []WorkItem{{ID: 1, Title: "Predecessor", State: "New"}, {ID: 2, Title: "Adoption", State: "New", Description: "<p>PR: acme/app#7</p>", LinkedPRs: 1, Predecessors: []int{1, 1}}, {ID: 3, Title: "Other work", State: "New"}}
	result, err := Backlog(items, "pat", []string{"New"}, "", "")
	if err != nil || len(result.Items) != 3 || len(result.Items[1].After) != 0 || !slices.Equal(result.Items[1].PRs, []string{"acme/app#7"}) || !slices.Equal(result.Predecessors["AB#2"], []string{"AB#1", "AB#1"}) || strings.Count(strings.Join(result.Notes, "\n"), "AB#2 names PRs; after AB#1 is not carried") != 1 {
		t.Fatal(result, err)
	}
}

func TestBacklogLiteralAnglesAndRepo(t *testing.T) {
	items := []WorkItem{{
		ID: 1, Title: "Check values", State: "New",
		Description:        "Check x < y\nRepo: acme/app",
		AcceptanceCriteria: "<ul><li>a < b</li><li>a<b</li></ul>",
	}}
	result, err := Backlog(items, "pat", []string{"New"}, "", "")
	if err != nil || len(result.Items) != 1 {
		t.Fatal(result, err)
	}
	got := result.Items[0]
	if got.Intent != "Check x < y" || len(got.Slices) != 1 || got.Slices[0].Repo != "acme/app" || !reflect.DeepEqual(got.Slices[0].Criteria, []string{"a < b", "a<b"}) {
		t.Fatal(got)
	}
}

func TestBacklogPRReferences(t *testing.T) {
	work := WorkItem{ID: 1, Title: "Export", State: "New", Description: "<p>PR: https://github.com/acme/app/pull/12</p><p>Export records</p>", AcceptanceCriteria: "<p>PR: acme/app#13</p><p>CSV</p>", LinkedPRs: 1}
	result, err := Backlog([]WorkItem{work}, "pat", []string{"New"}, "", "")
	if err != nil || len(result.Items) != 1 {
		t.Fatal(result, err)
	}
	item := result.Items[0]
	if !reflect.DeepEqual(item.PRs, []string{"acme/app#12", "acme/app#13"}) || item.Intent != "Export records" || item.Slices[0].Repo != "acme/app" || !reflect.DeepEqual(item.Slices[0].Criteria, []string{"CSV"}) || item.ClaimedBy != "" || !strings.Contains(strings.Join(result.Notes, " "), "cannot resolve") {
		t.Fatal(result)
	}
	work.Description = "Export records"
	work.AcceptanceCriteria = "CSV"
	result, err = Backlog([]WorkItem{work}, "pat", []string{"New"}, "", "")
	if err != nil || len(result.Items) != 1 || result.Items[0].ClaimedBy != "linked pull request" || !strings.Contains(strings.Join(result.Notes, " "), "add a PR:") {
		t.Fatal(result, err)
	}
	work.Description = "PR: bad"
	if _, err := Backlog([]WorkItem{work}, "pat", []string{"New"}, "", ""); err == nil {
		t.Fatal("expected invalid PR")
	}
}

func TestBacklogErrors(t *testing.T) {
	items := []WorkItem{{ID: 1, State: "New", Tags: []string{"tier:9"}}, {ID: 2, Title: "Export", State: "New", Tags: []string{"tier:1", "tier:2"}, Description: "Repo: acme/app\nRepo: acme/other"}, {ID: 3, Title: "Import", State: "New", Description: "Repo: bad"}}
	_, err := Backlog(items, "", []string{"New"}, "", "")
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"has no Assigned To", "needs a title", "invalid tier label", "conflicting tier labels", "conflicting Repo:", "invalid Repo:"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatal(err)
		}
	}
}

func TestBacklogNormalisesTagsIntoLabels(t *testing.T) {
	tags := []string{"tier:1", "Shared  Library", "shared library", "C#", "metronome"}
	for i := 0; i < 30; i++ {
		tags = append(tags, fmt.Sprintf("tag %02d", i))
	}
	result, err := Backlog([]WorkItem{{ID: 7, Title: "Adopt", State: "New", Tags: tags, Description: "<p>Repo: acme/app</p>"}}, "pat", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	labels := result.Items[0].Labels
	if len(labels) != 20 || labels[0] != "shared library" || labels[1] != "metronome" || slices.Contains(labels, "c#") {
		t.Fatalf("labels = %q", labels)
	}
}

func TestBacklogEmailOwners(t *testing.T) {
	for _, tc := range []struct{ unique, display, raw, owner string }{
		{"Pat.Lee@EXAMPLE.COM", "Pat Lee", "Pat.Lee@EXAMPLE.COM", "pat.lee@example.com"},
		{"TEAM\\Pat", "Pat.Lee@example.com", "TEAM\\Pat", "TEAM\\Pat"},
		{"", "Pat Lee", "Pat Lee", "Pat Lee"},
		{"", "Pat.Lee@example.com", "Pat.Lee@example.com", "pat.lee@example.com"},
		{"Pat.K@EXAMPLE.COM", "Pat", "Pat.K@EXAMPLE.COM", "pat.K@example.com"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			raw := fmt.Sprintf(`{"count":1,"value":[{"id":12,"fields":{"System.Title":"Export","System.State":"New","System.AssignedTo":{"uniqueName":%q,"displayName":%q}}}]}`, tc.unique, tc.display)
			work, err := ParseWorkItems([]byte(raw))
			if err != nil || len(work) != 1 || work[0].AssignedTo != tc.raw {
				t.Fatal(work, err)
			}
			for _, taken := range []bool{false, true} {
				var take []string
				if taken {
					take = []string{tc.raw}
				}
				result, err := Backlog(work, "Fallback@EXAMPLE.COM", []string{"New"}, "", "", take...)
				if err != nil || len(result.Items) != 1 {
					t.Fatal(result, err)
				}
				item := result.Items[0]
				if item.Owner != tc.owner || item.OwnerDefaulted {
					t.Fatal(item)
				}
				if taken {
					if item.Takeover == nil || item.Takeover.Assignee != tc.raw || item.ClaimedBy != "" {
						t.Fatal(item)
					}
				} else if item.ClaimedBy != tc.raw || item.Takeover != nil {
					t.Fatal(item)
				}
			}
		})
	}
	for _, own := range []bool{false, true} {
		work := WorkItem{ID: 12, Title: "Export", State: "New"}
		if own {
			work.AssignedTo = "BOT@example.com"
			work.Tags = []string{"metronome:claimed:laptop"}
		}
		result, err := Backlog([]WorkItem{work}, "Pat.Lee@example.com", []string{"New"}, "laptop", "bot@example.com")
		if err != nil || len(result.Items) != 1 || result.Items[0].Owner != "Pat.Lee@example.com" || !result.Items[0].OwnerDefaulted {
			t.Fatal(result, err)
		}
	}
}

func TestBacklogItemCriteriaFromAcceptanceCriteria(t *testing.T) {
	for _, test := range []struct {
		name, description, criteria string
		want                        []string
		repo                        string
	}{
		{"list items", "<p>Export records</p>", "<p>Context</p><ul><li>CSV &amp; JSON</li><li>Keep <b>tags</b></li></ul><ol><li>Third</li></ol>", []string{"CSV & JSON", "Keep tags", "Third"}, ""},
		{"paragraphs", "<p>Export records</p>", "<p>First check</p><div>Second check</div>", []string{"First check", "Second check"}, ""},
		{"marker in criteria", "<p>Export records</p>", "<p>Repo: acme/app</p><ul><li>CSV</li><li>JSON</li></ul>", []string{"CSV", "JSON"}, "acme/app"},
		{"marker in description", "<p>Export records</p><p>Repo: acme/app</p>", "<p>Only check</p>", []string{"Only check"}, "acme/app"},
		{"empty", "<p>Export records</p>", "", nil, ""},
		{"markup only", "<p>Export records</p>", "<ul><li> </li></ul><p></p>", nil, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			work := WorkItem{ID: 7, Title: "Export", State: "New", Description: test.description, AcceptanceCriteria: test.criteria}
			result, err := Backlog([]WorkItem{work}, "pat", []string{"New"}, "", "")
			if err != nil || len(result.Items) != 1 {
				t.Fatal(result, err)
			}
			got := result.Items[0]
			if !reflect.DeepEqual(got.Criteria, test.want) {
				t.Fatalf("item criteria = %#v; want %#v", got.Criteria, test.want)
			}
			if test.repo == "" {
				if len(got.Slices) != 0 {
					t.Fatal(got.Slices)
				}
				return
			}
			want := test.want
			if want == nil {
				want = []string{}
			}
			if len(got.Slices) != 1 || got.Slices[0].Repo != test.repo || !reflect.DeepEqual(got.Slices[0].Criteria, want) {
				t.Fatal(got.Slices)
			}
		})
	}
}

func TestBacklogItemCriteriaMarkerWithoutCriteria(t *testing.T) {
	work := WorkItem{ID: 7, Title: "Export", State: "New", Description: "<p>Repo: acme/app</p>"}
	result, err := Backlog([]WorkItem{work}, "pat", []string{"New"}, "", "")
	if err != nil || len(result.Items) != 1 || result.Items[0].Criteria != nil || len(result.Items[0].Slices) != 1 || !reflect.DeepEqual(result.Items[0].Slices[0].Criteria, []string{}) {
		t.Fatal(result, err)
	}
}

func TestBacklogItemCriteriaLimit(t *testing.T) {
	var list strings.Builder
	for index := range 51 {
		fmt.Fprintf(&list, "<li>Check %d</li>", index+1)
	}
	work := WorkItem{ID: 7, Title: "Export", State: "New", AcceptanceCriteria: "<ul>" + list.String() + "</ul>"}
	marked := WorkItem{ID: 8, Title: "Import", State: "New", Description: "<p>Repo: acme/app</p>", AcceptanceCriteria: work.AcceptanceCriteria}
	other := WorkItem{ID: 9, Title: "Other", State: "New", AcceptanceCriteria: "<ul><li>One</li></ul>"}
	result, err := Backlog([]WorkItem{work, marked, other}, "pat", []string{"New"}, "", "")
	if err != nil || len(result.Items) != 3 {
		t.Fatal(result, err)
	}
	if result.Items[0].Criteria != nil || !result.Items[0].CriteriaWithheld || len(result.Items[0].Slices) != 0 || !slices.Contains(result.Notes, "AB#7 has 51 acceptance criteria; an item allows at most 50, so the item carries none") {
		t.Fatal(result.Items[0], result.Notes)
	}
	if got := result.Items[1]; got.Criteria != nil || !got.CriteriaWithheld || len(got.Slices) != 1 || len(got.Slices[0].Criteria) != 51 || got.Slices[0].Criteria[50] != "Check 51" || !slices.Contains(result.Notes, "AB#8 has 51 acceptance criteria; an item allows at most 50, so the item carries none") {
		t.Fatal(got, result.Notes)
	}
	if !reflect.DeepEqual(result.Items[2].Criteria, []string{"One"}) || result.Items[2].CriteriaWithheld {
		t.Fatal(result.Items[2])
	}
	work.AcceptanceCriteria = strings.Replace(work.AcceptanceCriteria, "<li>Check 51</li>", "", 1)
	if result, err := Backlog([]WorkItem{work}, "pat", []string{"New"}, "", ""); err != nil || len(result.Items[0].Criteria) != 50 || result.Items[0].CriteriaWithheld {
		t.Fatal(result, err)
	}
}
