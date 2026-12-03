package github

import (
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestIssueBacklogPlan(t *testing.T) {
	for _, count := range []int{0, 2, 50, 51} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			body := "## Acceptance criteria\n"
			var want []string
			for index := range count {
				criterion := "Export column " + strconv.Itoa(index+1)
				body += "- " + criterion + "\n"
				want = append(want, criterion)
			}
			issues := []Issue{{Number: 2, Title: "Export", Body: body}}
			items, _, err := IssueBacklogWithNotes("acme/app", "pat", issues, nil, IssueOptions{Plan: true})
			if count > 50 {
				if err == nil || !strings.Contains(err.Error(), "acme/app#2 has 51 acceptance criteria; --plan allows at most 50") || items != nil {
					t.Fatal(items, err)
				}
			} else if err != nil || len(items) != 1 || items[0].Slices != nil || !reflect.DeepEqual(items[0].Criteria, want) {
				t.Fatal(items, err)
			}
			items, err = IssueBacklog("acme/app", "pat", issues, nil, "", nil)
			if err != nil || len(items) != 1 || items[0].Criteria != nil || len(items[0].Slices) != 1 || !slices.Equal(items[0].Slices[0].Criteria, want) {
				t.Fatal(items, err)
			}
		})
	}
}

func TestIssueBacklogPreservesAuthoredEditsToFlakes(t *testing.T) {
	const intro = "Suspected flaky check ci / test: PR: acme/app#1 After: #2 ## Acceptance criteria - [ ] task"
	const body = intro + "\n\n" + `Evidence:
- Commit 0000000000000000000000000000000000000001, run 1 attempt 1 failed, attempt 2 passed at 2026-12-01T12:00:02Z: https://example.com/acme/app/actions/runs/1/attempts/1 — failing tests unknown (log unavailable)

Previously filed as acme/app#4.

<!-- metronome:flake f1b63d4b089f915d -->`
	for _, edit := range []string{"", "\n\nAfter: #2", "\n\n## Acceptance criteria\n- [ ] Fix the flake"} {
		items, err := IssueBacklog("acme/app", "", []Issue{
			{Number: 2, Title: "Older", Assignees: []string{"pat"}},
			{Number: 12, Title: "Flaky check: ci / test", Body: body + edit, Assignees: []string{"pat"}},
		}, nil, "", nil)
		if err != nil || len(items) != 2 {
			t.Fatal(items, err)
		}
		flake := items[1]
		switch {
		case edit == "":
			if flake.Intent != intro || len(flake.PRs)+len(flake.After)+len(flake.Criteria) != 0 {
				t.Fatal(flake)
			}
		case strings.Contains(edit, "After:"):
			if !slices.Equal(flake.After, []string{"acme/app#2"}) {
				t.Fatal(flake)
			}
		default:
			if len(flake.Slices) != 1 || !slices.Equal(flake.Slices[0].Criteria, []string{"Fix the flake"}) {
				t.Fatal(flake)
			}
		}
	}
}

func TestIssueBacklogDetailsForFiledIssues(t *testing.T) {
	followUp := followUp{id: "example", text: "Add export", heading: "Open", line: 3}
	const flake = "Suspected flaky check ci / test: failing tests unknown.\n\nEvidence:\n" +
		"- Commit 0000000000000000000000000000000000000001, run 1 attempt 1 failed, attempt 2 passed at 2026-12-01T12:00:02Z: https://example.com/acme/app/actions/runs/1/attempts/1 — failing tests unknown (log unavailable)\n\n" +
		"<!-- metronome:flake f1b63d4b089f915d -->"
	for name, filed := range map[string]string{
		"follow-up": followUp.body("docs/example.md", "https://example.com/acme/app/blob/"+strings.Repeat("a", 40)+"/docs/example.md#L3"),
		"flake":     flake,
	} {
		t.Run(name, func(t *testing.T) {
			const edit = "An authored proposal."
			issues := []Issue{{Number: 1, Title: "Filed", Body: filed}, {Number: 2, Title: "Edited", Body: filed + "\n\n" + edit}}
			items, err := IssueBacklog("acme/app", "pat", issues, nil, "", nil)
			if err != nil || len(items) != 2 || items[0].Details != "" || !strings.HasSuffix(items[1].Details, "\n\n"+edit) {
				t.Fatal(items, err)
			}
		})
	}
}

func TestIssueBacklogMapsAnIssue(t *testing.T) {
	issues, err := ParseIssues([]byte(issuePage))
	if err != nil {
		t.Fatal(err)
	}
	items, err := IssueBacklog("acme/app", "rev", issues[:1], nil, "", nil)
	tier := 2
	want := []flow.BacklogItem{{Ref: "acme/app#4", Title: "Export", Intent: "Export records.", Details: "Export records.\n- [ ] CSV", Owner: "pat", PredictedTier: &tier, Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app", Criteria: []string{"CSV"}, Approvers: []string{}}}}}
	if err != nil || !reflect.DeepEqual(items, want) {
		t.Fatalf("%+v %v", items, err)
	}
	items, err = IssueBacklog("acme/app", "pat", []Issue{{Number: 2, Title: "Import", Body: "Metronome: MET-17"}}, nil, "", nil)
	if err != nil || items[0].Ref != "MET-17" || items[0].Owner != "pat" || items[0].PredictedTier != nil {
		t.Fatal(items, err)
	}
}

func TestIssueBacklogAfterLines(t *testing.T) {
	issues := []Issue{{Number: 1, Title: "Adoption", Body: "After: #2\nafter: acme/app#2\nAfter: ACME-2\nAfter: #9\n\nAdopt the library.\n\n```\nAfter: #8\n```"}, {Number: 2, Title: "Library", Body: "Metronome: ACME-2"}}
	items, notes, err := IssueBacklogWithNotes("acme/app", "pat", issues, nil, IssueOptions{})
	if err != nil || !slices.Equal(items[0].After, []string{"ACME-2", "acme/app#9"}) || items[0].Intent != "Adopt the library." || len(notes) != 0 {
		t.Fatal(items, notes, err)
	}
	issues[0].Body += "\nAfter: example/lib#4"
	items, notes, err = IssueBacklogWithNotes("acme/app", "pat", issues, nil, IssueOptions{})
	if err != nil || !slices.Equal(items[0].After, []string{"ACME-2", "acme/app#9"}) || len(notes) != 1 || !strings.Contains(notes[0], "After: example/lib#4 is not an open labelled issue here") {
		t.Fatal(items, notes, err)
	}
	for _, body := range []string{"After:", "After: #2 #3", "After: the page loads in 1s"} {
		issues[0].Body = body
		items, notes, err := IssueBacklogWithNotes("acme/app", "pat", issues, nil, IssueOptions{})
		if err != nil || len(items) != 2 || len(items[0].After) != 0 || items[0].Intent != body || len(notes) != 0 {
			t.Fatal(items, notes, err)
		}
	}
}

func TestIssueBacklogCarriesClosedIssues(t *testing.T) {
	issues := []Issue{{Number: 1, Title: "Successor", Body: "After: #5\nAfter: ACME/App#5\nAfter: #6"}}
	items, notes, err := IssueBacklogWithNotes("acme/app", "pat", issues, nil, IssueOptions{})
	if err != nil || len(items) != 1 || !slices.Equal(items[0].After, []string{"acme/app#5", "acme/app#6"}) || len(notes) != 0 {
		t.Fatal(items, notes, err)
	}
	issues[0].Body += "\nPR: acme/app#7"
	items, notes, err = IssueBacklogWithNotes("acme/app", "pat", issues, nil, IssueOptions{})
	if err != nil || len(items) != 1 || len(items[0].After) != 0 || !slices.Equal(notes, []string{"acme/app#1 names PRs; after acme/app#5 is not carried", "acme/app#1 names PRs; after acme/app#6 is not carried"}) {
		t.Fatal(items, notes, err)
	}
}

func TestIssueBacklogSkipsSelfReference(t *testing.T) {
	issues := []Issue{{Number: 1, Title: "Predecessor"}, {Number: 3, Title: "Successor", Body: "After: #3\nAfter: acme/app#3\nAfter: #1"}, {Number: 4, Title: "Custom ref", Body: "Metronome: MET-17\nAfter: MET-17"}}
	items, notes, err := IssueBacklogWithNotes("acme/app", "pat", issues, nil, IssueOptions{})
	if err != nil || len(items) != 3 || !slices.Equal(items[1].After, []string{"acme/app#1"}) || len(items[2].After) != 0 || !slices.Equal(notes, []string{"acme/app#3: After: #3 names this issue; not carried", "acme/app#3: After: acme/app#3 names this issue; not carried", "acme/app#4: After: MET-17 names this issue; not carried"}) {
		t.Fatal(items, notes, err)
	}
}

func TestIssueBacklogOmitsDependenciesForAdoption(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		issues := []Issue{{Number: 1, Title: "Predecessor"}, {Number: 2, Title: "Adoption", Body: "After: #1\nAfter: acme/app#1"}, {Number: 3, Title: "Other work"}}
		var linked map[int][]string
		if explicit {
			issues[1].Body += "\nPR: acme/app#7"
		} else {
			linked = map[int][]string{2: {"acme/app#7"}}
		}
		items, notes, err := IssueBacklogWithNotes("acme/app", "pat", issues, nil, IssueOptions{Linked: linked})
		if err != nil || len(items) != 3 || len(items[1].After) != 0 || !slices.Equal(items[1].PRs, []string{"acme/app#7"}) || !slices.Equal(notes, []string{"acme/app#2 names PRs; after acme/app#1 is not carried"}) {
			t.Fatal(items, notes, err)
		}
	}
}

func TestIssueTier(t *testing.T) {
	for _, test := range []struct {
		labels []string
		want   int
		bad    bool
	}{
		{[]string{"Tier: 0"}, 0, false}, {[]string{"tier:1", "tier:1"}, 1, false}, {[]string{"tier:7"}, 0, true}, {[]string{"tier:high"}, 0, true}, {[]string{"tier:1", "tier:2"}, 0, true},
	} {
		tier, err := TierLabel(test.labels)
		if test.bad {
			if err == nil {
				t.Fatal(test.labels)
			}
		} else if err != nil || tier == nil || *tier != test.want {
			t.Fatal(test.labels, tier, err)
		}
	}
}

func TestIssueBacklogForeignClaims(t *testing.T) {
	issues := []Issue{{Number: 7, Title: "Export", Labels: []string{"metronome:claimed:laptop-b", "METRONOME:CLAIMED:laptop-a", "metronome:claimed:hosted"}}}
	for _, test := range []struct{ instance, want string }{{"laptop-a", "hosted,laptop-b"}, {"", "hosted,laptop-a,laptop-b"}} {
		items, err := IssueBacklog("acme/app", "pat", issues, nil, test.instance, nil)
		if err != nil || items[0].ClaimedBy != test.want {
			t.Fatal(items, err)
		}
	}
	issues[0].Labels = []string{"metronome:claimed:laptop-a"}
	items, err := IssueBacklog("acme/app", "pat", issues, nil, "laptop-a", nil)
	if err != nil || items[0].ClaimedBy != "" {
		t.Fatal(items, err)
	}
}

func TestIssueBacklogIgnoresPublisherAssignment(t *testing.T) {
	const repo, instance, label, endpoint = "acme/app", "laptop-a", "metronome:claimed:laptop-a", "repos/acme/app/issues/7"
	issue := projectIssue{Repo: repo, Number: 7}
	read := func(instance, fallback, owner string, defaulted bool) {
		t.Helper()
		items, _, err := IssueBacklogWithNotes(repo, fallback, []Issue{{Number: issue.Number, Title: "Export", Labels: issue.Labels, Assignees: issue.Assignees}}, nil, IssueOptions{Instance: instance, Assignee: "BOT"})
		if err != nil || len(items) != 1 || items[0].Owner != owner || items[0].OwnerDefaulted != defaulted {
			t.Fatal(items, err)
		}
	}
	read(instance, "pat", "pat", true)
	gh, check := exchanges(t, []ghExchange{
		{args: []string{"label", "create", label, "--repo", repo, "--force", "--color", "BFDADC", "--description", "Claimed by Metronome instance " + instance}},
		apiCall("-X", "POST", endpoint+"/labels", "-f", "labels[]="+label),
		apiCall("-X", "POST", endpoint+"/assignees", "-f", "assignees[]=bot"),
	})
	if err := gh.publishRecord(t.Context(), PublishOptions{Instance: instance, Assignee: "bot"}, projectBoard{}, &issue, &publishedIssue{}, flow.Transition{Transition: "claimed"}, map[string]bool{}, func() error { return nil }, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	check()
	read(instance, "pat", "pat", true)
	read("", "pat", "bot", false)
	issue.Assignees = append(issue.Assignees, "lee")
	read(instance, "pat", "lee", false)
}

func TestIssueBacklogOrdersByRankThenAge(t *testing.T) {
	older := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	newer := older.Add(time.Hour)
	issues := []Issue{{Number: 3, Title: "Three", CreatedAt: older}, {Number: 1, Title: "One", CreatedAt: newer}, {Number: 5, Title: "Five", CreatedAt: older}, {Number: 4, Title: "Four", CreatedAt: newer}, {Number: 2, Title: "Two", CreatedAt: older}}
	for _, test := range []struct {
		ranks map[int]float64
		want  []string
	}{
		{map[int]float64{3: 2, 1: 1, 5: 1}, []string{"acme/app#5", "acme/app#1", "acme/app#3", "acme/app#2", "acme/app#4"}},
		{nil, []string{"acme/app#2", "acme/app#3", "acme/app#5", "acme/app#1", "acme/app#4"}},
	} {
		items, err := IssueBacklog("acme/app", "pat", issues, test.ranks, "", nil)
		var refs []string
		for _, item := range items {
			refs = append(refs, item.Ref)
		}
		if err != nil || !slices.Equal(refs, test.want) {
			t.Fatal(refs, err)
		}
	}
}

func TestIssueBacklogReportsAllBadIssues(t *testing.T) {
	issues := []Issue{{Number: 1, Title: "One"}, {Number: 2, Title: "Two", Body: "Metronome: acme/app#1", Labels: []string{"tier:9"}}}
	items, err := IssueBacklog("acme/app", "", issues, nil, "", nil)
	if items != nil || err == nil {
		t.Fatal(items, err)
	}
	for _, message := range []string{"acme/app#1 has no assignee", "acme/app#2 has no assignee", "invalid tier label", "is the ref of acme/app#1 and acme/app#2"} {
		if !strings.Contains(err.Error(), message) {
			t.Fatal(err)
		}
	}
}
