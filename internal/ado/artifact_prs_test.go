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
					if !slices.Equal(args, []string{"devops", "project", "show", "--org", "https://dev.azure.com/example", "--project=acme", "--detect", "false", "--output", "json"}) {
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
	id := artifactIdentifier{1, "abcdefab-cdef-4abc-8def-abcdefabcdef", "42"}
	valid := `{"itemType":1,"repoInternalId":"` + id.RepoInternalID + `","numberOrSHA":"42","repoNameWithOwner":"example-org/example-service","state":"Open","providerKey":"github.com","url":"https://github.com/example-org/example-service/pull/42"}`
	wrap := func(items string) string {
		return `{"dataProviders":{"` + githubLinkProvider + `":{"resolvedLinkItems":[` + items + `]}}}`
	}
	for _, test := range []struct {
		name, data string
		want       bool
	}{
		{"upper GUID", wrap(strings.ReplaceAll(valid, id.RepoInternalID, strings.ToUpper(id.RepoInternalID))), true},
		{"missing provider key", wrap(strings.ReplaceAll(valid, `"github.com"`, `null`)), false},
		{"enterprise provider", wrap(strings.ReplaceAll(valid, `"github.com"`, `"git.example.com"`)), false},
		{"enterprise URL", wrap(strings.ReplaceAll(valid, `https://github.com/`, `https://git.example.com/`)), false},
		{"URL mismatch", wrap(strings.ReplaceAll(valid, `/pull/42`, `/pull/43`)), false},
		{"recording", strings.ReplaceAll(string(artifactFixture(t, "response")), artifactRepoID, id.RepoInternalID), true},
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
			if (refs[id].Ref != "") != test.want {
				t.Fatal(refs, err)
			}
			if err != nil && strings.Contains(err.Error(), "sentinel") {
				t.Fatal(err)
			}
		})
	}
}

func TestArtifactOptionalFailures(t *testing.T) {
	for _, failure := range []string{"process", "project", "shape"} {
		t.Run(failure, func(t *testing.T) {
			work := artifactWork(t)
			ctx := t.Context()
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if args[0] == "devops" && failure != "project" {
					return []byte(`{"id":"` + artifactProjectID + `"}`), nil
				}
				if failure == "shape" {
					return []byte(`{"sentinel":"private response"}`), nil
				}
				return nil, fmt.Errorf("HTTP %s sentinel secret diagnostic", failure)
			}}
			items := EnrichArtifactPRs(ctx, az, Target{Org: "https://dev.azure.com/example", Project: "acme"}, []WorkItem{work}, []string{work.AssignedTo})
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
		"vstfs:///GitHub/PullRequest/" + artifactRepoID + "%2f42x", "vstfs:///GitHub/PullRequest/" + artifactRepoID + "%252f42", "vstfs:///GitHub/PullRequest/" + artifactRepoID + "/42", "vstfs:///GitHub/PullRequest/bad%2f42", "vstfs:///GitHub/PullRequest/" + artifactRepoID + "%2f0", "vstfs:///GitHub/PullRequest/" + artifactRepoID + "%2f-1", "vstfs:///GitHub/PullRequest/" + artifactRepoID + "%2f9999999999999999999999", "vstfs:///GitHub/Commit/" + artifactRepoID + "%2f42", "vstfs:///Git/PullRequestId/" + artifactRepoID + "%2f42",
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

				} else {
					complete = false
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
			items := EnrichArtifactPRs(t.Context(), az, Target{Org: "https://dev.azure.com/example", Project: "acme"}, []WorkItem{work, work}, []string{work.AssignedTo})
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
	items := EnrichArtifactPRs(t.Context(), az, Target{Org: "https://dev.azure.com/example", Project: artifactProjectID}, []WorkItem{work}, []string{work.AssignedTo})
	if got := items[0].ArtifactPRs; got == nil || got.Unresolved != 1 || !slices.Equal(got.Refs, []string{"example-org/example-service#42"}) {
		t.Fatal(got)
	}
	result, err := Backlog(items, "", nil, "", "", work.AssignedTo)
	if err != nil || len(result.Items) != 1 {
		t.Fatal(result, err)
	}
	item := result.Items[0]
	if !slices.Equal(item.PRs, []string{"acme/app#7"}) || item.PRsComplete || item.ClaimedBy != "" || item.Started != "" || len(result.Notes) != 2 {
		t.Fatal(item, result.Notes)
	}
	az.Run = func(context.Context, ...string) ([]byte, error) { return nil, errors.New("sentinel") }
	items = EnrichArtifactPRs(t.Context(), az, Target{Org: "https://dev.azure.com/example", Project: artifactProjectID}, []WorkItem{work}, []string{work.AssignedTo})
	result, err = Backlog(items, "", nil, "", "", work.AssignedTo)
	if err != nil || len(result.Items) != 1 || !slices.Equal(result.Items[0].PRs, []string{"acme/app#7"}) || result.Items[0].PRsComplete || result.Items[0].ClaimedBy != "" {
		t.Fatal(result, err)
	}
}

func syntheticArtifacts(t *testing.T, count int, open bool) (WorkItem, []byte) {
	t.Helper()
	work := artifactWork(t)
	work.Relations = nil
	work.LinkedPRs = count
	var items []map[string]any
	for n := 1; n <= count; n++ {
		relation := Relation{Rel: "ArtifactLink", URL: fmt.Sprintf("vstfs:///GitHub/PullRequest/%s%%2f%d", artifactRepoID, n)}
		relation.Attributes.Name = "GitHub Pull Request"
		work.Relations = append(work.Relations, relation)
		state := "Closed"
		if open || n == 1 {
			state = "Open"
		}
		items = append(items, map[string]any{"itemType": 1, "repoInternalId": artifactRepoID, "numberOrSHA": fmt.Sprint(n), "repoNameWithOwner": "example-org/example-service", "providerKey": "github.com", "url": fmt.Sprintf("https://github.com/example-org/example-service/pull/%d", n), "state": state})
	}
	data, err := json.Marshal(map[string]any{"dataProviders": map[string]any{githubLinkProvider: map[string]any{"resolvedLinkItems": items}}})
	if err != nil {
		t.Fatal(err)
	}
	return work, data
}

func TestArtifactAdmissionThroughResolver(t *testing.T) {
	for _, test := range []struct {
		name                      string
		count                     int
		open, authored, hyperlink bool
		want                      int
		complete                  bool
	}{
		{"authored plus ten", 10, true, true, false, 1, false},
		{"authored plus open", 1, true, true, false, 1, false},
		{"hyperlink plus open", 1, true, false, true, 1, false},
		{"ten", 10, false, false, false, 10, true},
		{"eleven", 11, false, false, false, 0, false},
		{"two open", 2, true, false, false, 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			work, data := syntheticArtifacts(t, test.count, test.open)
			if test.authored {
				work.Description = "<p>PR: acme/app#7</p>"
			}
			if test.hyperlink {
				work.Hyperlinks = []Hyperlink{{URL: "https://github.com/acme/app/pull/7"}}
			}
			az := AZ{Run: func(context.Context, ...string) ([]byte, error) { return data, nil }}
			items := EnrichArtifactPRs(t.Context(), az, Target{Org: "https://dev.azure.com/example", Project: artifactProjectID}, []WorkItem{work}, []string{work.AssignedTo})
			result, err := Backlog(items, "", nil, "", "", work.AssignedTo)
			if err != nil || len(result.Items) != 1 {
				t.Fatal(result, err)
			}
			item := result.Items[0]
			claim := ""
			if test.want == 0 {
				claim = "linked pull request"
			}
			if len(item.PRs) != test.want || item.PRsComplete != test.complete || item.ClaimedBy != claim || item.Owner != work.AssignedTo || item.Takeover == nil || item.Started != "" {
				t.Fatal(item, result.Notes)
			}
			if test.authored || test.hyperlink {
				if !slices.Equal(item.PRs, []string{"acme/app#7"}) {
					t.Fatal(item)
				}
			}
		})
	}
}

func TestArtifactRoundBounds(t *testing.T) {
	for _, project := range []string{"--example", artifactProjectID} {
		t.Run(project, func(t *testing.T) {
			work, data := syntheticArtifacts(t, 20, false)
			items := make([]WorkItem, 60)
			for i := range items {
				items[i] = work
			}
			calls := 0
			az := AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
				calls++
				if args[0] == "devops" {
					if !slices.Contains(args, "--project=--example") {
						t.Fatal(args)
					}
					return []byte(`{"id":"` + artifactProjectID + `"}`), nil
				}
				body, err := os.ReadFile(strings.TrimPrefix(argValue(args, "--body"), "@"))
				if err != nil {
					t.Fatal(err)
				}
				var req struct {
					DataProviderContext struct {
						Properties struct{ Identifiers []artifactIdentifier }
					}
				}
				if json.Unmarshal(body, &req) != nil || len(req.DataProviderContext.Properties.Identifiers) != 11 {
					t.Fatal(string(body))
				}
				return data, nil
			}}
			for round := 0; round < 2; round++ {
				calls = 0
				results := az.ResolveArtifactPRs(t.Context(), Target{Org: "https://dev.azure.com/example", Project: project}, items)
				if calls != artifactCallLimit || len(results) != 60 || results[0].Unresolved != 9 || results[59].Unresolved != 20 {
					t.Fatal(calls, results)
				}
			}
		})
	}
}

func TestArtifactDeadlineOpensCircuit(t *testing.T) {
	work := artifactWork(t)
	calls := 0
	var filename string
	az := AZ{artifactTimeout: 5 * time.Millisecond, Run: func(ctx context.Context, args ...string) ([]byte, error) {
		calls++
		filename = strings.TrimPrefix(argValue(args, "--body"), "@")
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	for round := 0; round < 2; round++ {
		calls = 0
		start := time.Now()
		results := az.ResolveArtifactPRs(t.Context(), Target{Org: "https://dev.azure.com/example", Project: artifactProjectID}, []WorkItem{work, work, work})
		if time.Since(start) < 5*time.Millisecond || time.Since(start) > time.Second || calls != 1 {
			t.Fatal(calls, time.Since(start))
		}
		if _, err := os.Stat(filename); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		for _, result := range results {
			if result.Unresolved != 1 || len(result.Refs) != 0 {
				t.Fatal(results)
			}
		}
	}
}

func TestArtifactRepositoryPolicy(t *testing.T) {
	for _, test := range []struct {
		name    string
		repos   []string
		invalid bool
		want    int
	}{
		{"unset", nil, false, 1}, {"empty", []string{}, false, 1}, {"case", []string{"EXAMPLE-ORG/EXAMPLE-SERVICE"}, false, 1}, {"excluded", []string{"acme/app"}, false, 0}, {"invalid", nil, true, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			work := artifactWork(t)
			az := AZ{Run: func(context.Context, ...string) ([]byte, error) { return artifactFixture(t, "response"), nil }}
			items := EnrichArtifactPRs(t.Context(), az, Target{Org: "https://dev.azure.com/example", Project: artifactProjectID, ArtifactRepos: test.repos, ArtifactPolicyInvalid: test.invalid}, []WorkItem{work}, []string{work.AssignedTo})
			result, err := Backlog(items, "", nil, "", "", work.AssignedTo)
			if err != nil || len(result.Items) != 1 || len(result.Items[0].PRs) != test.want || result.Items[0].PRsComplete != (test.want == 1) {
				t.Fatal(result, err)
			}
		})
	}
}

func TestArtifactLookupDestination(t *testing.T) {
	for _, test := range []struct {
		org   string
		valid bool
	}{
		{"https://dev.azure.com/example", true}, {"https://example.visualstudio.com", true}, {"https://example.visualstudio.com/DefaultCollection", true},
		{"http://dev.azure.com/example", false}, {"https://dev.azure.com.example.com/example", false}, {"https://visualstudio.com/example", false},
		{"https://example.visualstudio.com.example.com", false}, {"https://dev.azure.com:443/example", false}, {"https://user@dev.azure.com/example", false},
		{"https://dev.azure.com/example?x=1", false}, {"https://dev.azure.com/example#fragment", false}, {"https://dev.azure.com/example/../other", false}, {"https://dev.azure.com/%2e%2e", false},
	} {
		t.Run(test.org, func(t *testing.T) {
			calls := 0
			work := artifactWork(t)
			az := AZ{Run: func(context.Context, ...string) ([]byte, error) { calls++; return artifactFixture(t, "response"), nil }}
			results := az.ResolveArtifactPRs(t.Context(), Target{Org: test.org, Project: artifactProjectID}, []WorkItem{work})
			if (calls == 1) != test.valid || (len(results[0].Refs) == 1) != test.valid {
				t.Fatal(calls, results)
			}
		})
	}
}

func TestArtifactAZProcessFailure(t *testing.T) {
	for _, diagnostic := range []string{"HTTP 401", "HTTP 403", "HTTP 429", "HTTP 500", "connection refused"} {
		t.Run(diagnostic, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			script := "#!/bin/sh\nprintf '%s\\n' '" + diagnostic + " synthetic-sensitive-diagnostic' >&2\nprintf x >> \"$TMPDIR/calls\"\nexit 1\n"
			if err := os.WriteFile(dir+"/az", []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			work := artifactWork(t)
			az := AZ{}
			items := EnrichArtifactPRs(t.Context(), az, Target{Org: "https://dev.azure.com/example", Project: artifactProjectID}, []WorkItem{work, work}, []string{work.AssignedTo})
			result, err := Backlog(items, "", nil, "", "", work.AssignedTo)
			if err != nil || len(result.Items) != 2 {
				t.Fatal(result, err)
			}
			encoded, _ := json.Marshal(result)
			if strings.Contains(string(encoded), "synthetic-sensitive-diagnostic") || strings.Contains(string(encoded), diagnostic) {
				t.Fatal(string(encoded))
			}
			for _, item := range result.Items {
				if item.ClaimedBy != "linked pull request" || item.PRsComplete {
					t.Fatal(item)
				}
			}
			calls, err := os.ReadFile(dir + "/calls")
			if err != nil || string(calls) != "x" {
				t.Fatal(string(calls), err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), "metronome-ado-artifacts-") {
					t.Fatal("request file retained", entry.Name())
				}
			}
		})
	}
}

func TestArtifactUpperGUIDRelation(t *testing.T) {
	value := "abcdefab-cdef-4abc-8def-abcdefabcdef"
	id, ok := artifactID(Relation{URL: "vstfs:///GitHub/PullRequest/" + strings.ToUpper(value) + "%2F42"})
	if !ok || id.RepoInternalID != value || id.NumberOrSHA != "42" {
		t.Fatal(id, ok)
	}
}
