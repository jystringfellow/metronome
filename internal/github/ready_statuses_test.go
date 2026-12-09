package github

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

const statusField = `{"__typename":"ProjectV2SingleSelectField"}`

func statusPage(status, nodes, more string) string {
	return `{"data":{"repositoryOwner":{"projectV2":{"field":` + rankField + `,"statusField":` + status + `,"items":{"pageInfo":{"hasNextPage":` + more + `},"nodes":[` + nodes + `]}}}}}`
}

func statusNode(number int, repo, rank, status string) string {
	return `{"content":{"__typename":"Issue","number":` + strconv.Itoa(number) + `,"repository":{"nameWithOwner":"` + repo + `"}},"fieldValueByName":` + rank + `,"status":` + status + `}`
}

func selectValue(name string) string {
	return `{"__typename":"ProjectV2ItemFieldSingleSelectValue","name":"` + name + `"}`
}

const numberOne = `{"__typename":"ProjectV2ItemFieldNumberValue","number":1}`

func TestGHReadsRanksAndStatusesInOneQuery(t *testing.T) {
	var calls [][]string
	gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, args)
		nodes := statusNode(4, "Acme/App", numberOne, selectValue("Ready")) + "," +
			statusNode(5, "acme/app", "null", selectValue("Done")) + "," +
			statusNode(6, "acme/app", numberOne, "null") + "," +
			statusNode(7, "acme/other", numberOne, selectValue("Ready"))
		return []byte(statusPage(statusField, nodes, "false")), nil
	}}
	ranks, statuses, err := gh.ProjectRanksAndStatuses(context.Background(), Project{Owner: "acme", Number: 3}, "Rank", "State", "acme/app")
	want := []string{"api", "graphql", "--paginate", "-f", "query=" + projectRanksAndStatusesQuery, "-f", "owner=acme", "-F", "number=3", "-f", "field=Rank", "-f", "status=State"}
	if err != nil || len(calls) != 1 || !reflect.DeepEqual(calls[0], want) {
		t.Fatal(calls, err)
	}
	if !reflect.DeepEqual(ranks, map[int]float64{4: 1, 6: 1}) || !reflect.DeepEqual(statuses, map[int]string{4: "Ready", 5: "Done"}) {
		t.Fatal(ranks, statuses)
	}
}

func TestParseProjectStatusRejectsBadStatusFields(t *testing.T) {
	for data, message := range map[string]string{
		statusPage("null", "", "false"):        "no status field",
		statusPage(rankField, "", "false"):     "not a single-select field",
		statusPage(statusField, "", "true"):    "EOF",
		`{"errors":[{"message":"forbidden"}]}`: "forbidden",
	} {
		if _, _, err := parseProject("acme/app", []byte(data), true); err == nil || !strings.Contains(err.Error(), message) {
			t.Fatalf("%s: %v", data, err)
		}
	}
	if _, err := ParseProjectRanks("acme/app", []byte(statusPage("null", "", "false"))); err != nil {
		t.Fatal("rank-only read checked the status field", err)
	}
}

func TestIssueBacklogReadyStatuses(t *testing.T) {
	issues := []Issue{
		{Number: 1, Title: "Ready"},
		{Number: 2, Title: "Done"},
		{Number: 3, Title: "No status"},
		{Number: 4, Title: "Not in project"},
		{Number: 5, Title: "Lower case", Body: "After: #2"},
		{Number: 6, Title: "Own claim", Labels: []string{"metronome:claimed:example"}},
		{Number: 7, Title: "Foreign claim", Labels: []string{"metronome:claimed:other"}},
		{Number: 8, Title: "Comment claim", CommentClaims: []CommentClaim{{Instance: "other", Author: "sam"}}},
		{Number: 9, Title: "Executing", Body: "Metronome: MET-9\nRun it."},
		{Number: 10, Title: "Planning legacy ref", Body: "Metronome: MET-10\nPlan it."},
	}
	statuses := map[int]string{1: "Ready", 2: "Done", 3: "", 5: " ready ", 6: "Done", 7: "Done", 8: "Done", 9: "Done", 10: "In progress"}
	items, notes, err := IssueBacklogWithNotes("acme/app", "pat", issues, nil, IssueOptions{
		Instance: "example", Assignee: "pat", ReadyStatuses: []string{"READY"}, Statuses: statuses, Held: map[string]bool{"MET-9": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, item := range items {
		refs = append(refs, item.Ref)
	}
	if want := []string{"acme/app#1", "acme/app#5", "acme/app#6", "acme/app#7", "acme/app#8", "MET-9"}; !reflect.DeepEqual(refs, want) {
		t.Fatal(refs)
	}
	if items[1].After == nil || items[1].After[0] != "acme/app#2" || items[3].ClaimedBy != "other" || items[2].ClaimedBy != "" {
		t.Fatal(items)
	}
	joined := strings.Join(notes, "\n")
	for _, want := range []string{
		`acme/app#2 has project Status "Done"; not a ready status, left out`,
		"acme/app#3 has no project Status; not a ready status, left out",
		"acme/app#4 has no project Status; not a ready status, left out",
		`acme/app#10 has project Status "In progress"; not a ready status, left out`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %s", want, joined)
		}
	}
	unfiltered, _, err := IssueBacklogWithNotes("acme/app", "pat", issues, nil, IssueOptions{Instance: "example", Assignee: "pat", Statuses: statuses})
	if err != nil || len(unfiltered) != len(issues) {
		t.Fatal(len(unfiltered), err)
	}
}

func TestIssueBacklogReadyStatusesKeepsRefsOfLeftOutIssues(t *testing.T) {
	issues := []Issue{
		{Number: 1, Title: "Parked", Body: "Metronome: MET-1\nParked."},
		{Number: 2, Title: "Next", Body: "After: #1\nAfter: MET-1\n\nNext."},
	}
	items, _, err := IssueBacklogWithNotes("acme/app", "pat", issues, nil, IssueOptions{ReadyStatuses: []string{"Ready"}, Statuses: map[int]string{2: "Ready"}})
	if err != nil || len(items) != 1 || !reflect.DeepEqual(items[0].After, []string{"MET-1"}) {
		t.Fatal(items, err)
	}
}
