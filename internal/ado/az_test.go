package ado

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestRunAZStripsSlackToken(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "az"), []byte("#!/bin/sh\ntest \"${METRONOME_SLACK_BOT_TOKEN-unset}:${METRONOME_SLACK_APP_TOKEN-unset}\" = unset:unset\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("METRONOME_SLACK_BOT_TOKEN", "slack-token-sentinel")
	t.Setenv("METRONOME_SLACK_APP_TOKEN", "slack-app-sentinel")
	if _, err := runAZ(t.Context(), "devops", "invoke"); err != nil {
		t.Fatal("az inherited the Slack token", err)
	}
}

func TestRunAZPatchFailureDiscardsOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AZURE_DEVOPS_EXT_PAT", "pat-token-sentinel")
	script := `#!/bin/sh
case "$8" in
workitemsbatch) printf '%s\n' '` + batch(typedFixtureItem(12, 3, "New", claimTag, "Feature")).response + `' ;;
workitemtypes) printf '%s\n' '` + strings.Replace(featureMetadata, "In Progress", "Committed", 1) + `' ;;
workitems)
  printf '%s\n' "stdout-sentinel $AZURE_DEVOPS_EXT_PAT"
  printf '%s\n' "stderr-sentinel $AZURE_DEVOPS_EXT_PAT" >&2
  exit 7 ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "az"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	data, err := runAZ(t.Context(), "devops", "invoke", "--org", "https://dev.azure.com/example", "--area", "wit", "--resource", "workitems")
	if data != nil || err == nil {
		t.Fatal(data, err)
	}
	out, notes, err := publishRound(t, AZ{}, publishOptions(t, "null"), strings.Replace(claimRecord, `"claimed"`, `"adopted"`, 1))
	var exit *azExitError
	if !errors.As(err, &exit) || !strings.Contains(err.Error(), "wit/workitems PATCH: exit status 7") || out != "" || notes != "" {
		t.Fatal(out, notes, err)
	}
	for _, sentinel := range []string{"stdout-sentinel", "stderr-sentinel", "pat-token-sentinel"} {
		if strings.Contains(err.Error(), sentinel) {
			t.Fatal(err)
		}
	}
}

func TestRunAZHidesOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "az"), []byte("#!/bin/sh\nprintf 'stdout %s\\n' \"$AZURE_DEVOPS_EXT_PAT\"\nprintf 'stderr %s\\n' \"$AZURE_DEVOPS_EXT_PAT\" >&2\nexit 3\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AZURE_DEVOPS_EXT_PAT", "pat-token-example")
	_, err := (AZ{}).WorkItems(t.Context(), "https://dev.azure.com/example", "acme", []int{12})
	if err == nil || !strings.Contains(err.Error(), "workitemsbatch POST: exit status 3") || strings.Contains(err.Error(), "pat-token-example") || strings.Contains(err.Error(), "stdout") || strings.Contains(err.Error(), "stderr") {
		t.Fatal(err)
	}
}

const queryFixture = `{"queryType":"flat","queryResultType":"workItem","workItems":[{"id":2},{"id":1}]}`
const batchFixture = `{"count":2,"value":[{"id":1,"fields":{"System.Title":"Export","System.State":"New","System.Description":"<p>&quot;Export&quot; &lt;records&gt;</p>","Microsoft.VSTS.Common.AcceptanceCriteria":"<ul><li>CSV</li></ul>","System.Tags":" tier:0; export ; export ","Microsoft.VSTS.Common.BacklogPriority":1.5},"relations":[{"rel":"System.LinkTypes.Dependency-Reverse","url":"https://dev.azure.com/example/_apis/wit/workItems/2"},{"rel":"System.LinkTypes.Dependency-Forward","url":"https://dev.azure.com/example/_apis/wit/workItems/5"}]},{"id":2,"fields":{"System.Title":"Import","System.State":"Active","System.AssignedTo":{"uniqueName":"rev@example.com","displayName":"rev"},"Microsoft.VSTS.Common.StackRank":2.5}}]}`

func TestParseQuery(t *testing.T) {
	ids, err := ParseQuery([]byte(queryFixture))
	if err != nil || !reflect.DeepEqual(ids, []int{2, 1}) {
		t.Fatal(ids, err)
	}
	ids, err = ParseQuery([]byte(`{"queryResultType":"workItem","workItems":[]}`))
	if err != nil || ids == nil || len(ids) != 0 {
		t.Fatal(ids, err)
	}
	for _, data := range []string{`{`, `{"queryResultType":"workItem"}`, `{"queryResultType":"workItemLink","workItems":[]}`, `{"queryResultType":"workItem","workItems":[{"id":1},{"id":1}]}`, `{"queryResultType":"workItem","workItems":[{"id":0}]}`} {
		if _, err := ParseQuery([]byte(data)); err == nil {
			t.Fatal(data)
		}
	}
}

func TestParseWorkItems(t *testing.T) {
	withLink, err := ParseWorkItems([]byte(`{"count":1,"value":[{"id":12,"rev":3,"fields":{"System.TeamProject":"acme","System.State":"New"},"relations":[{"rel":"Hyperlink","url":"https://github.com/acme/app/pull/12"}]}]}`))
	if err != nil || len(withLink) != 1 || withLink[0].Rev != 3 || withLink[0].Project != "acme" || !slices.Equal(withLink[0].Links, []string{"https://github.com/acme/app/pull/12"}) || withLink[0].LinkedPRs != 0 {
		t.Fatal(withLink, err)
	}
	items, err := ParseWorkItems([]byte(batchFixture))
	if err != nil || len(items) != 2 {
		t.Fatal(items, err)
	}
	if items[0].Title != "Export" || *items[0].Rank != 1.5 || !reflect.DeepEqual(items[0].Tags, []string{"tier:0", "export", "export"}) || !reflect.DeepEqual(items[0].Predecessors, []int{2}) || items[1].AssignedTo != "rev@example.com" || *items[1].Rank != 2.5 {
		t.Fatal(items)
	}
	for _, data := range []string{`{"count":1,"value":[]}`, `{"count":1,"value":[{"id":1}]}`, `{"count":1,"value":[{"id":1,"fields":{"System.State":"New"},"relations":[{"rel":"System.LinkTypes.Dependency-Reverse","url":"https://example.com/bad"}]}]}`} {
		if _, err := ParseWorkItems([]byte(data)); err == nil {
			t.Fatal(data)
		}
	}
}

func TestParseWorkItemPRLinks(t *testing.T) {
	items, err := ParseWorkItems([]byte(`{"count":1,"value":[{"id":1,"fields":{"System.Title":"Export","System.State":"New"},"relations":[{"rel":"ArtifactLink","url":"vstfs:///GitHub/PullRequest/example%2F12","attributes":{"name":"GitHub Pull Request"}},{"rel":"ArtifactLink","url":"vstfs:///Git/PullRequestId/example%2F13","attributes":{"name":"Pull Request"}},{"rel":"ArtifactLink","url":"https://example.com/commit","attributes":{"name":"Commit"}}]}]}`))
	if err != nil || len(items) != 1 || items[0].LinkedPRs != 2 {
		t.Fatal(items, err)
	}
}

func TestAZArgumentsAndCleanup(t *testing.T) {
	const org = "https://dev.azure.com/example"
	const project = "acme"
	base := []string{"devops", "invoke", "--org", org, "--area", "wit", "--resource"}
	suffix := []string{"--api-version", "7.1", "--detect", "false", "--output", "json", "--debug"}
	for _, mode := range []string{"wiql", "batch", "failed"} {
		t.Run(mode, func(t *testing.T) {
			var file string
			az := AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
				resource := "wiql"
				if mode == "batch" {
					resource = "workitemsbatch"
				}
				want := append(slices.Clone(base), resource, "--route-parameters", "project="+project)
				file = args[slices.Index(args, "--in-file")+1]
				want = append(want, "--http-method", "POST", "--in-file", file)
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				body := `{"query":"SELECT [System.Id] FROM WorkItems"}`
				if mode == "batch" {
					body = `{"$expand":"relations","errorPolicy":"fail","ids":[2,1]}`
				}
				if string(data) != body {
					t.Fatal(string(data))
				}
				info, err := os.Stat(file)
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatal(info, err)
				}
				want = append(want, suffix...)
				if !slices.Equal(args, want) {
					t.Fatal(args, want)
				}
				if mode == "failed" {
					return nil, errors.New("denied")
				}
				if mode == "batch" {
					return []byte(batchFixture), nil
				}
				return []byte(queryFixture), nil
			}}
			var err error
			if mode == "batch" {
				var items []WorkItem
				items, err = az.WorkItems(context.Background(), org, project, []int{2, 1})
				if err == nil && (items[0].ID != 2 || items[1].ID != 1) {
					t.Fatal(items)
				}
			} else {
				_, err = az.Query(context.Background(), Target{Org: org, Project: project, WIQL: "SELECT [System.Id] FROM WorkItems"})
			}
			if (err != nil) != (mode == "failed") {
				t.Fatal(err)
			}
			if file != "" {
				if _, err := os.Stat(file); !os.IsNotExist(err) {
					t.Fatal("temporary file remains", err)
				}
			}
		})
	}
}

func TestAZSavedQueryPostsItsWIQL(t *testing.T) {
	const org = "https://dev.azure.com/example"
	const guid = "12345678-1234-1234-1234-123456789abc"
	const wiql = "SELECT [System.Id] FROM WorkItems WHERE [System.TeamProject] = @project"
	suffix := []string{"--api-version", "7.1", "--detect", "false", "--output", "json", "--debug"}
	var calls [][]string
	az := AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, args)
		if len(calls) == 1 {
			want := append([]string{"devops", "invoke", "--org", org, "--area", "wit", "--resource", "queries",
				"--route-parameters", "project=acme", "query=" + guid, "--query-parameters", "$expand=wiql", "--http-method", "GET"}, suffix...)
			if !slices.Equal(args, want) {
				t.Fatal(args, want)
			}
			return []byte(`{"id":"` + guid + `","name":"Ready","isFolder":false,"wiql":"` + wiql + `"}`), nil
		}
		file := args[slices.Index(args, "--in-file")+1]
		want := append([]string{"devops", "invoke", "--org", org, "--area", "wit", "--resource", "wiql",
			"--route-parameters", "project=acme", "--http-method", "POST", "--in-file", file}, suffix...)
		if !slices.Equal(args, want) {
			t.Fatal(args, want)
		}
		data, err := os.ReadFile(file)
		if err != nil || string(data) != `{"query":"`+wiql+`"}` {
			t.Fatal(string(data), err)
		}
		return []byte(queryFixture), nil
	}}
	ids, err := az.Query(context.Background(), Target{Org: org, Project: "acme", QueryID: guid})
	if err != nil || !slices.Equal(ids, []int{2, 1}) || len(calls) != 2 {
		t.Fatal(ids, err, len(calls))
	}
}

func TestAZSavedQueryStopsWhenItCannotReadTheQuery(t *testing.T) {
	for name, reply := range map[string]string{"folder": `{"name":"Team","isFolder":true}`, "denied": ""} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			az := AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
				calls++
				if reply == "" {
					return nil, errors.New("denied")
				}
				return []byte(reply), nil
			}}
			_, err := az.Query(context.Background(), Target{Org: "https://dev.azure.com/example", Project: "acme", QueryID: "12345678-1234-1234-1234-123456789abc"})
			if err == nil || calls != 1 {
				t.Fatal(err, calls)
			}
			if reply == "" && !strings.Contains(err.Error(), "wit/queries GET") {
				t.Fatal(err)
			}
		})
	}
}

func TestParseSavedQuery(t *testing.T) {
	wiql, err := ParseSavedQuery([]byte(`{"isFolder":false,"wiql":"SELECT [System.Id] FROM WorkItems"}`))
	if err != nil || wiql != "SELECT [System.Id] FROM WorkItems" {
		t.Fatal(wiql, err)
	}
	for _, data := range []string{`{`, `{"isFolder":true}`, `{"isFolder":false,"wiql":"  "}`, `{"isFolder":false}`} {
		if _, err := ParseSavedQuery([]byte(data)); err == nil {
			t.Fatal(data)
		}
	}
}

func TestAZBatches(t *testing.T) {
	ids := make([]int, 201)
	for index := range ids {
		ids[index] = index + 1
	}
	for _, drop := range []bool{false, true} {
		var sizes []int
		az := AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
			data, err := os.ReadFile(args[slices.Index(args, "--in-file")+1])
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				IDs []int `json:"ids"`
			}
			if err := json.Unmarshal(data, &body); err != nil {
				t.Fatal(err)
			}
			sizes = append(sizes, len(body.IDs))
			var entries []json.RawMessage
			for _, id := range slices.Backward(body.IDs) {
				if drop && id == 1 {
					continue
				}
				entries = append(entries, json.RawMessage(fmt.Sprintf(`{"id":%d,"fields":{"System.State":"New"}}`, id)))
			}
			return json.Marshal(map[string]any{"count": len(entries), "value": entries})
		}}
		items, err := az.WorkItems(context.Background(), "https://dev.azure.com/example", "acme", ids)
		if drop {
			if err == nil {
				t.Fatal("missing ID accepted")
			}
			continue
		}
		if err != nil || !slices.Equal(sizes, []int{200, 1}) || len(items) != 201 {
			t.Fatal(sizes, len(items), err)
		}
		for index, item := range items {
			if item.ID != ids[index] {
				t.Fatal(item)
			}
		}
	}
}

func TestAZPreHTTPClassification(t *testing.T) {
	for name, want := range map[string]string{
		"login_missing":        azLoginRequired,
		"login_expired":        azLoginRequired,
		"no_subscription":      azLoginRequired,
		"subscription_unknown": azLoginRequired,
		"account_login":        azLoginRequired,
		"token_rejected":       azLoginRequired,
		"network_dns":          azNetwork,
		"network_refused":      azNetwork,
		"network_unreachable":  azNetwork,
	} {
		t.Run(name, func(t *testing.T) {
			stderr, err := os.ReadFile(filepath.Join("testdata", "az_stderr_"+name+".txt"))
			if err != nil || len(stderr) == 0 {
				t.Fatal("missing stderr fixture captured from real az 2.94.1 / azure-devops 1.0.12", err)
			}
			if status, kind := classifyAZFailure(stderr); status != 0 || kind != want {
				t.Fatal("real az 2.94.1 / azure-devops 1.0.12 stderr was not classified as a pre-HTTP failure", status, kind)
			}
			check := func(err error) {
				t.Helper()
				var exit *azExitError
				if !errors.As(err, &exit) || exit.Kind != want || exit.StatusCode != 0 || roundHoldCode(err) != want {
					t.Fatalf("pre-HTTP Kind must be set and StatusCode must be zero: %+v %v", exit, err)
				}
				for _, leaked := range []string{"ERROR", "TF400813", "proxy", "login command"} {
					if strings.Contains(err.Error(), leaked) {
						t.Fatal("diagnostic text leaked", err)
					}
				}
			}
			raw := &exec.ExitError{Stderr: stderr}
			_, err = (AZ{Run: func(context.Context, ...string) ([]byte, error) { return nil, raw }}).invoke(t.Context(), "https://dev.azure.com/example", "acme", "wiql", nil, nil, "POST", "", nil)
			check(err)
			if runtime.GOOS == "windows" {
				return
			}
			dir := t.TempDir()
			script := "#!/bin/sh\ncat '" + filepath.Join(dir, "stderr") + "' >&2\nexit 1\n"
			if os.WriteFile(filepath.Join(dir, "stderr"), stderr, 0600) != nil || os.WriteFile(filepath.Join(dir, "az"), []byte(script), 0700) != nil {
				t.Fatal("fixture setup")
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			_, err = (AZ{}).invoke(t.Context(), "https://dev.azure.com/example", "acme", "workitemtypes", nil, nil, "GET", "", nil)
			check(err)
		})
	}
	t.Run("missing binary", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		_, err := runAZ(t.Context(), "devops", "invoke")
		var exit *azExitError
		if !errors.As(err, &exit) || exit.Kind != azUnavailable || exit.StatusCode != 0 || roundHoldCode(err) != azUnavailable {
			t.Fatal(err)
		}
		_, err = (AZ{}).invoke(t.Context(), "https://dev.azure.com/example", "acme", "wiql", nil, nil, "POST", "", nil)
		if !errors.As(err, &exit) || exit.Kind != azUnavailable {
			t.Fatal(err)
		}
	})
	t.Run("HTTP status wins", func(t *testing.T) {
		login, _ := os.ReadFile(filepath.Join("testdata", "az_stderr_login_missing.txt"))
		if status, kind := classifyAZFailure(append([]byte("HTTP 403\n"), login...)); status != 403 || kind != "" {
			t.Fatal(status, kind)
		}
	})
}
