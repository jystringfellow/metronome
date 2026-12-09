package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

type statusIssue struct {
	number int
	status string
	labels []string
}

func statusProjectJSON(issues []statusIssue) string {
	var nodes []string
	for _, issue := range issues {
		status := "null"
		if issue.status != "" {
			status = `{"__typename":"ProjectV2ItemFieldSingleSelectValue","name":"` + issue.status + `"}`
		}
		nodes = append(nodes, `{"content":{"__typename":"Issue","number":`+jsonNumber(issue.number)+`,"repository":{"nameWithOwner":"acme/app"}},"fieldValueByName":null,"status":`+status+`}`)
	}
	return `{"data":{"repositoryOwner":{"projectV2":{"field":{"__typename":"ProjectV2Field","dataType":"NUMBER"},"statusField":{"__typename":"ProjectV2SingleSelectField"},"items":{"pageInfo":{"hasNextPage":false},"nodes":[` + strings.Join(nodes, ",") + `]}}}}}`
}

func jsonNumber(n int) string {
	data, _ := json.Marshal(n)
	return string(data)
}

func runReadyStatuses(t *testing.T, issues []statusIssue, flags ...string) (string, string, int, [][]string) {
	t.Helper()
	var listed []map[string]any
	for _, issue := range issues {
		var labels []map[string]string
		for _, label := range issue.labels {
			labels = append(labels, map[string]string{"name": label})
		}
		listed = append(listed, map[string]any{"number": issue.number, "title": "Issue " + jsonNumber(issue.number), "labels": labels})
	}
	data, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, args)
		if args[1] != "graphql" {
			return data, nil
		}
		if strings.Contains(args[4], "closedByPullRequestsReferences") {
			return []byte(noLinkedIssues), nil
		}
		if !strings.Contains(args[4], "statusField") {
			return []byte(`{"data":{"repositoryOwner":{"projectV2":{"field":{"__typename":"ProjectV2Field","dataType":"NUMBER"},"items":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`), nil
		}
		return []byte(statusProjectJSON(issues)), nil
	}}
	var out, stderr bytes.Buffer
	args := append([]string{"github", "issues", "--repo", "acme/app", "--owner", "pat", "--instance", "example", "--assignee", "pat"}, flags...)
	code := cli.RunWithDeps(t.Context(), args, &out, &stderr, cli.Deps{Issues: gh})
	return out.String(), stderr.String(), code, calls
}

func outputRefs(t *testing.T, out string) []string {
	t.Helper()
	var req api.IntakeRequest
	if err := json.Unmarshal([]byte(out), &req); err != nil || req.Items == nil {
		t.Fatal(out, err)
	}
	refs := []string{}
	for _, item := range *req.Items {
		refs = append(refs, item.Ref)
	}
	return refs
}

func TestGitHubIssuesReadyStatusesUsage(t *testing.T) {
	for _, test := range []struct {
		flags   []string
		message string
	}{
		{[]string{"--ready-statuses", "Ready"}, "--ready-statuses requires --project"},
		{[]string{"--project", "acme/3", "--status-field", "State"}, "--status-field requires --ready-statuses"},
		{[]string{"--project", "acme/3", "--ready-statuses", "Ready,,Done"}, "--ready-statuses must list nonempty statuses"},
		{[]string{"--project", "acme/3", "--ready-statuses", ""}, "--ready-statuses must list nonempty statuses"},
		{[]string{"--project", "acme/3", "--ready-statuses", "Ready", "--status-field", " "}, "--status-field cannot be empty"},
	} {
		out, stderr, code, calls := runReadyStatuses(t, nil, test.flags...)
		if code != 2 || out != "" || len(calls) != 0 || !strings.Contains(stderr, test.message) {
			t.Fatal(test.flags, code, out, stderr, calls)
		}
	}
}

func TestGitHubIssuesReadyStatusesUnsetIsUnchanged(t *testing.T) {
	issues := []statusIssue{{number: 1, status: "Done"}, {number: 2}}
	out, stderr, code, calls := runReadyStatuses(t, issues, "--project", "acme/3")
	if code != 0 || stderr != "" || !reflect.DeepEqual(outputRefs(t, out), []string{"acme/app#1", "acme/app#2"}) {
		t.Fatal(code, out, stderr)
	}
	if len(calls) != 3 || strings.Contains(calls[2][4], "statusField") || !reflect.DeepEqual(calls[2][5:], []string{"-f", "owner=acme", "-F", "number=3", "-f", "field=Rank"}) {
		t.Fatal(calls)
	}
}

func TestGitHubIssuesReadyStatusesFilters(t *testing.T) {
	issues := []statusIssue{
		{number: 1, status: "ready"},
		{number: 2, status: "Done"},
		{number: 3},
		{number: 4, status: "Done", labels: []string{"metronome:claimed:example"}},
		{number: 5, status: "Done", labels: []string{"metronome:claimed:other"}},
		{number: 6, status: "Done"},
		{number: 7, status: "In Review"},
	}
	snapshot := filepath.Join(t.TempDir(), "items.json")
	if err := os.WriteFile(snapshot, []byte(`{"workstream":"default","items":[{"ref":"acme/app#6","id":"I6","status":"executing"},{"ref":"acme/app#2","id":"I2","status":"ready"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("METRONOME_ITEMS", snapshot)
	out, stderr, code, calls := runReadyStatuses(t, issues, "--project", "acme/3", "--ready-statuses", "READY, in review", "--status-field", "State")
	if code != 0 || !reflect.DeepEqual(outputRefs(t, out), []string{"acme/app#1", "acme/app#4", "acme/app#5", "acme/app#6", "acme/app#7"}) {
		t.Fatal(code, out, stderr)
	}
	if !strings.Contains(stderr, `acme/app#2 has project Status "Done"; not a ready status, left out`) || !strings.Contains(stderr, "acme/app#3 has no project Status; not a ready status, left out") {
		t.Fatal(stderr)
	}
	if len(calls) != 3 || !reflect.DeepEqual(calls[2][5:], []string{"-f", "owner=acme", "-F", "number=3", "-f", "field=Rank", "-f", "status=State"}) {
		t.Fatal(calls)
	}
	var req api.IntakeRequest
	if err := json.Unmarshal([]byte(out), &req); err != nil || (*req.Items)[2].ClaimedBy != "other" {
		t.Fatal(out, err)
	}
}

func TestGitHubIssuesReadyStatusesShelvesTrackedItemsButNotHeldOnes(t *testing.T) {
	e := newEnv(t)
	output := filepath.Join(e.dir, "github-issues.json")
	snapshot := filepath.Join(e.dir, "snapshot.json")
	round := func(issues []statusIssue) string {
		t.Helper()
		out, stderr, code, _ := runReadyStatuses(t, issues, "--project", "acme/3", "--ready-statuses", "Ready")
		if code != 0 {
			t.Fatal(code, stderr)
		}
		if err := os.WriteFile(output, []byte(out), 0o600); err != nil {
			t.Fatal(err)
		}
		return e.ok("pat", "intake", "--workstream", "default", "--", "sh", "-c", `cp "$METRONOME_ITEMS" "$1" && cat "$2"`, "sh", snapshot, output)
	}
	ready := []statusIssue{{number: 1, status: "Ready"}, {number: 2, status: "Ready"}, {number: 3, status: "Done"}}
	if result := round(ready); strings.Count(result, "item_added") != 2 {
		t.Fatal(result)
	}
	e.ok("agent", "plan", "start")
	e.ok("agent", "plan", "propose", "I1", "--slices", e.file("slices.json", []flow.SliceSpec{{Title: "Do it", Repo: "acme/app", Approvers: []string{}}}))
	e.ok("pat", "plan", "approve", "I1")
	if result := round(ready); !strings.Contains(result, "no change") {
		t.Fatal(result)
	}
	t.Setenv("METRONOME_ITEMS", snapshot)
	moved := []statusIssue{{number: 1, status: "Done"}, {number: 2, status: "Done"}, {number: 3, status: "Done"}}
	result := round(moved)
	if !strings.Contains(result, "shelved") || strings.Contains(result, "a person must decide") {
		t.Fatal(result)
	}
	board := e.board()
	statuses := map[string]flow.ItemStatus{}
	for _, item := range board.Items {
		statuses[item.Ref] = item.Status
	}
	if statuses["acme/app#2"] != flow.ItemShelved || statuses["acme/app#1"] == flow.ItemShelved || statuses["acme/app#1"] == flow.ItemReady || len(statuses) != 2 {
		t.Fatal(statuses)
	}
}
