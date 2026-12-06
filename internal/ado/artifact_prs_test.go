package ado

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const artifactProjectID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
const artifactRepoID = "11111111-2222-4333-8444-555555555555"

func artifactFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/github_artifact_" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func artifactWork(t *testing.T) WorkItem {
	t.Helper()
	var relations []struct {
		Rel, URL   string
		Attributes struct{ Name, Comment string }
	}
	if err := json.Unmarshal(artifactFixture(t, "relations"), &relations); err != nil {
		t.Fatal(err)
	}
	work := WorkItem{ID: 101, Title: "Example", State: "Active", AssignedTo: "pat@example.com", LinkedPRs: 1}
	for index, rel := range relations {
		work.Relations = append(work.Relations, Relation{Index: index, Rel: rel.Rel, URL: rel.URL, Attributes: rel.Attributes})
	}
	return work
}

func argValue(args []string, key string) string {
	index := slices.Index(args, key)
	if index < 0 || index+1 >= len(args) {
		return ""
	}
	return args[index+1]
}

func TestArtifactRecordedLookup(t *testing.T) {
	for _, project := range []string{"acme", artifactProjectID} {
		t.Run(project, func(t *testing.T) {
			work := artifactWork(t)
			duplicate := work.Relations[0]
			duplicate.URL = strings.Replace(duplicate.URL, "%2f", "%2F", 1)
			work.Relations = append(work.Relations, duplicate)
			work.LinkedPRs++
			calls, projects := 0, 0
			var fileName string
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > artifactTimeout {
					t.Fatal("lookup lacks bounded deadline")
				}
				if args[0] == "devops" {
					projects++
					if !slices.Equal(args, []string{"devops", "project", "show", "--org", "https://dev.azure.com/example", "--project", "acme", "--detect", "false", "--output", "json"}) {
						t.Fatal(args)
					}
					return []byte(`{"id":"` + artifactProjectID + `"}`), nil
				}
				calls++
				if argValue(args, "--url") != "https://dev.azure.com/example/_apis/Contribution/HierarchyQuery/project/"+artifactProjectID+"?api-version=7.1-preview.1" || argValue(args, "--resource") != "499b84ac-1321-427f-aa17-267ca6975798" || argValue(args, "--method") != "post" {
					t.Fatal(args)
				}
				fileName = strings.TrimPrefix(argValue(args, "--body"), "@")
				info, err := os.Stat(fileName)
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatal(info, err)
				}
				data, err := os.ReadFile(fileName)
				if err != nil {
					t.Fatal(err)
				}
				var actual, expected map[string]any
				if json.Unmarshal(data, &actual) != nil || json.Unmarshal(artifactFixture(t, "request"), &expected) != nil {
					t.Fatal(string(data))
				}
				// The captured panel requests commits too; intake only requests PRs.
				properties := expected["dataProviderContext"].(map[string]any)["properties"].(map[string]any)
				properties["identifiers"] = properties["identifiers"].([]any)[:1]
				if !reflect.DeepEqual(actual, expected) {
					t.Fatal(actual, expected)
				}
				return artifactFixture(t, "response"), nil
			}}
			items := EnrichArtifactPRs(t.Context(), az, Target{Org: "https://dev.azure.com/example", Project: project}, []WorkItem{work, work}, []string{work.AssignedTo})
			if calls != 2 || projects != map[bool]int{true: 0, false: 1}[project == artifactProjectID] {
				t.Fatal(calls, projects)
			}
			if _, err := os.Stat(fileName); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("request retained", err)
			}
			if items[0].LinkedPRs != 2 || len(items[0].Relations) != 3 || work.ArtifactPRs != nil {
				t.Fatal(items, work)
			}
			result, err := Backlog(items[:1], "", nil, "", "", work.AssignedTo)
			if err != nil || len(result.Items) != 1 {
				t.Fatal(result, err)
			}
			item := result.Items[0]
			if !slices.Equal(item.PRs, []string{"example-org/example-service#42"}) || !item.PRsComplete || item.ClaimedBy != "" || item.Started != "" || item.Owner != work.AssignedTo || item.Takeover == nil || len(item.Slices) != 1 || item.Slices[0].Repo != "example-org/example-service" || len(result.Notes) != 0 {
				t.Fatal(item, result.Notes)
			}
		})
	}
}

func TestArtifactResponseValidation(t *testing.T) {
	id := artifactIdentifier{1, artifactRepoID, "42"}
	valid := `{"itemType":1,"repoInternalId":"` + artifactRepoID + `","numberOrSHA":"42","repoNameWithOwner":"example-org/example-service","state":"Open"}`
	wrap := func(items string) string {
		return `{"dataProviders":{"` + githubLinkProvider + `":{"resolvedLinkItems":[` + items + `]}}}`
	}
	for _, test := range []struct {
		name, data string
		want       bool
	}{
		{"recording", string(artifactFixture(t, "response")), true},
		{"omitted", string(artifactFixture(t, "unknown_repo")), false},
		{"unknown PR", wrap(string(artifactFixture(t, "unknown_pr"))), false},
		{"reordered", wrap(`{"itemType":2},` + valid + `,{"itemType":1,"repoInternalId":"other","numberOrSHA":"42"}`), true},
		{"duplicate", wrap(valid + "," + valid), true},
		{"conflicting duplicate", wrap(valid + "," + strings.Replace(valid, "example-org/example-service", "acme/app", 1)), false},
		{"null duplicate", wrap(valid + "," + strings.Replace(valid, `"Open"`, `null`, 1)), false},
		{"null state", wrap(strings.Replace(valid, `"Open"`, `null`, 1)), false},
		{"empty state", wrap(strings.Replace(valid, `"Open"`, `""`, 1)), false},
		{"item error", wrap(strings.Replace(valid, `"Open"`, `"Open","errorMessage":"sentinel"`, 1)), false},
		{"invalid repo", wrap(strings.Replace(valid, "example-org/example-service", "bad#repo", 1)), false},
		{"wrong number", wrap(strings.Replace(valid, `"42"`, `"042"`, 1)), false},
		{"null entry", wrap(valid + ",null"), false},
		{"envelope error", strings.Replace(wrap(valid), `"dataProviders"`, `"errorMessage":"sentinel","dataProviders"`, 1), false},
		{"malformed", `{`, false},
		{"missing provider", `{"dataProviders":{}}`, false},
		{"null provider", `{"dataProviders":{"` + githubLinkProvider + `":null}}`, false},
		{"null items", `{"dataProviders":{"` + githubLinkProvider + `":{"resolvedLinkItems":null}}}`, false},
		{"missing items", `{"dataProviders":{"` + githubLinkProvider + `":{}}}`, false},
		{"wrong items", `{"dataProviders":{"` + githubLinkProvider + `":{"resolvedLinkItems":{}}}}`, false},
		{"provider error", strings.Replace(wrap(valid), `"resolvedLinkItems"`, `"errorMessage":"sentinel","resolvedLinkItems"`, 1), false},
		{"wrong state type", wrap(strings.Replace(valid, `"Open"`, `42`, 1)), false},
		{"wrong identity type", wrap(strings.Replace(valid, `"itemType":1`, `"itemType":"1"`, 1)), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			refs, err := parseArtifactPRs([]byte(test.data), []artifactIdentifier{id})
			if (refs[id] != "") != test.want {
				t.Fatal(refs, err)
			}
			if err != nil && strings.Contains(err.Error(), "sentinel") {
				t.Fatal(err)
			}
		})
	}
}

func TestArtifactOptionalFailures(t *testing.T) {
	for _, failure := range []string{"401", "403", "429", "500", "process", "timeout", "project", "shape"} {
		t.Run(failure, func(t *testing.T) {
			work := artifactWork(t)
			ctx := t.Context()
			if failure == "timeout" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if args[0] == "devops" && failure != "project" {
					return []byte(`{"id":"` + artifactProjectID + `"}`), nil
				}
				if failure == "timeout" {
					return nil, ctx.Err()
				}
				if failure == "shape" {
					return []byte(`{"sentinel":"private response"}`), nil
				}
				return nil, fmt.Errorf("HTTP %s sentinel secret diagnostic", failure)
			}}
			items := EnrichArtifactPRs(ctx, az, Target{Project: "acme"}, []WorkItem{work}, []string{work.AssignedTo})
			result, err := Backlog(items, "", nil, "", "", work.AssignedTo)
			if err != nil || len(result.Items) != 1 {
				t.Fatal(result, err)
			}
			item := result.Items[0]
			if item.ClaimedBy != "linked pull request" || item.Started != "" || item.PRsComplete || len(item.PRs) != 0 || len(result.Notes) == 0 || strings.Contains(strings.Join(result.Notes, " "), "sentinel") {
				t.Fatal(result)
			}
		})
	}
}

func TestArtifactEligibilityAndParsing(t *testing.T) {
	work := artifactWork(t)
	for _, kind := range []string{"untaken", "finished", "slice", "no artifacts"} {
		t.Run(kind, func(t *testing.T) {
			item := work
			take := []string{work.AssignedTo}
			switch kind {
			case "untaken":
				take = nil
			case "finished":
				item.State = "Done"
			case "slice":
				item.Tags = []string{"metronome:slice:I1.1"}
			case "no artifacts":
				item.Relations = nil
				item.LinkedPRs = 0
			}
			az := AZ{Run: func(context.Context, ...string) ([]byte, error) { t.Fatal("unexpected optional call"); return nil, nil }}
			before, err := Backlog([]WorkItem{item}, "", nil, "", "", take...)
			if err != nil {
				t.Fatal(err)
			}
			after, err := Backlog(EnrichArtifactPRs(t.Context(), az, Target{}, []WorkItem{item}, take), "", nil, "", "", take...)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal(before, after, err)
			}
		})
	}
	for _, value := range []string{
		"vstfs:///GitHub/PullRequest/bad%2f42", "vstfs:///GitHub/PullRequest/" + artifactRepoID + "%2f0", "vstfs:///GitHub/PullRequest/" + artifactRepoID + "%2f-1", "vstfs:///GitHub/PullRequest/" + artifactRepoID + "%2f9999999999999999999999", "vstfs:///GitHub/Commit/" + artifactRepoID + "%2f42", "vstfs:///Git/PullRequestId/" + artifactRepoID + "%2f42",
	} {
		if _, ok := artifactID(Relation{URL: value}); ok {
			t.Fatal(value)
		}
	}
}

func TestArtifactCombinedCoverage(t *testing.T) {
	for _, kind := range []string{"duplicate", "partial", "unreadable", "foreign", "publisher", "ten", "eleven", "no URLs", "unsupported"} {
		t.Run(kind, func(t *testing.T) {
			work := artifactWork(t)
			work.ArtifactPRs = &ArtifactResolution{Refs: []string{"example-org/example-service#42"}}
			complete, claim, wantCount := true, "", 1
			switch kind {
			case "duplicate":
				work.Description = "<p>PR: EXAMPLE-ORG/EXAMPLE-SERVICE#42</p>"
				work.Hyperlinks = []Hyperlink{{URL: "https://github.com/example-org/example-service/pull/42"}}
			case "partial":
				work.ArtifactPRs.Unresolved = 1
				complete = false
			case "unreadable":
				work.Hyperlinks = []Hyperlink{{URL: "https://git.example.com/acme/app/pull/1"}}
				complete = false
			case "foreign":
				work.Tags = []string{"metronome:claimed:other"}
				claim = "other"
			case "publisher":
				work.Hyperlinks = []Hyperlink{{URL: "https://github.com/acme/app/pull/1", Comment: "Metronome slice I1.1"}}
			case "ten", "eleven":
				work.Description = "<p>PR: example-org/example-service#42</p>"
				limit := 9
				if kind == "eleven" {
					limit = 10
					complete = false
					claim = "too many linked pull requests"
				} else {
					wantCount = 10
				}
				for i := 1; i <= limit; i++ {
					work.ArtifactPRs.Refs = append(work.ArtifactPRs.Refs, fmt.Sprintf("acme/app#%d", i))
				}
			case "no URLs":
				work.Relations = nil
				work.ArtifactPRs = nil
				complete = false
				claim = "linked pull request"
				wantCount = 0
			case "unsupported":
				work.Relations[0].URL = "vstfs:///Git/PullRequestId/example"
				work.ArtifactPRs = nil
				complete = false
				claim = "linked pull request"
				wantCount = 0
			}
			result, err := Backlog([]WorkItem{work}, "", nil, "", "", work.AssignedTo)
			if err != nil || len(result.Items) != 1 {
				t.Fatal(result, err)
			}
			item := result.Items[0]
			if item.PRsComplete != complete || item.ClaimedBy != claim || len(item.PRs) != wantCount || item.Started != "" || item.Owner != work.AssignedTo || item.Takeover == nil {
				t.Fatal(item, result.Notes)
			}
		})
	}
}

func TestArtifactProjectFailureCached(t *testing.T) {
	for _, data := range []string{`{`, `null`, `{}`, `{"id":null}`, `{"id":42}`, `{"id":"acme"}`} {
		t.Run(data, func(t *testing.T) {
			calls := 0
			az := AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
				calls++
				if args[0] != "devops" {
					t.Fatal("lookup after failed project read", args)
				}
				return []byte(data), nil
			}}
			work := artifactWork(t)
			items := EnrichArtifactPRs(t.Context(), az, Target{Project: "acme"}, []WorkItem{work, work}, []string{work.AssignedTo})
			if calls != 1 {
				t.Fatal(calls)
			}
			for _, item := range items {
				if item.ArtifactPRs == nil || item.ArtifactPRs.Unresolved != 1 || len(item.ArtifactPRs.Refs) != 0 {
					t.Fatal(item)
				}
			}
		})
	}
}

func TestArtifactPartialLookupKeepsAuthoredRefs(t *testing.T) {
	work := artifactWork(t)
	extra := work.Relations[0]
	extra.URL = strings.Replace(extra.URL, "%2f42", "%2f999999", 1)
	work.Relations = append(work.Relations, extra)
	work.LinkedPRs++
	work.Description = "<p>PR: acme/app#7</p>"
	az := AZ{Run: func(context.Context, ...string) ([]byte, error) { return artifactFixture(t, "response"), nil }}
	items := EnrichArtifactPRs(t.Context(), az, Target{Project: artifactProjectID}, []WorkItem{work}, []string{work.AssignedTo})
	if got := items[0].ArtifactPRs; got == nil || got.Unresolved != 1 || !slices.Equal(got.Refs, []string{"example-org/example-service#42"}) {
		t.Fatal(got)
	}
	result, err := Backlog(items, "", nil, "", "", work.AssignedTo)
	if err != nil || len(result.Items) != 1 {
		t.Fatal(result, err)
	}
	item := result.Items[0]
	if !slices.Equal(item.PRs, []string{"acme/app#7", "example-org/example-service#42"}) || item.PRsComplete || item.ClaimedBy != "" || item.Started != "" || len(result.Notes) != 1 {
		t.Fatal(item, result.Notes)
	}
	az.Run = func(context.Context, ...string) ([]byte, error) { return nil, errors.New("sentinel") }
	items = EnrichArtifactPRs(t.Context(), az, Target{Project: artifactProjectID}, []WorkItem{work}, []string{work.AssignedTo})
	result, err = Backlog(items, "", nil, "", "", work.AssignedTo)
	if err != nil || len(result.Items) != 1 || !slices.Equal(result.Items[0].PRs, []string{"acme/app#7"}) || result.Items[0].PRsComplete || result.Items[0].ClaimedBy != "" {
		t.Fatal(result, err)
	}
}
