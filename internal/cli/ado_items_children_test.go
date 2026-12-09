package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
)

func childBoards(t *testing.T, batches *[][]int) ado.AZ {
	items := map[int]string{
		10: `{"id":10,"rev":1,"fields":{"System.TeamProject":"acme","System.WorkItemType":"Product Backlog Item","System.Title":"Export","System.State":"New","System.Description":"<p>Export records.</p><p>Repo: acme/app</p>"},"relations":[{"rel":"System.LinkTypes.Hierarchy-Forward","url":"https://dev.azure.com/example/_apis/wit/workItems/11"},{"rel":"System.LinkTypes.Hierarchy-Forward","url":"https://dev.azure.com/example/_apis/wit/workItems/12"}]}`,
		11: `{"id":11,"rev":1,"fields":{"System.TeamProject":"acme","System.WorkItemType":"Task","System.Title":"Schema","System.State":"To Do","Microsoft.VSTS.Common.AcceptanceCriteria":"<ul><li>schema migrates</li></ul>"},"relations":[{"rel":"System.LinkTypes.Hierarchy-Reverse","url":"https://dev.azure.com/example/_apis/wit/workItems/10"},{"rel":"Hyperlink","url":"https://github.com/acme/app/pull/7"}]}`,
		12: `{"id":12,"rev":1,"fields":{"System.TeamProject":"acme","System.WorkItemType":"Task","System.Title":"Export","System.State":"To Do"},"relations":[{"rel":"System.LinkTypes.Hierarchy-Reverse","url":"https://dev.azure.com/example/_apis/wit/workItems/10"},{"rel":"System.LinkTypes.Dependency-Reverse","url":"https://dev.azure.com/example/_apis/wit/workItems/11"}]}`,
	}
	return ado.AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
		switch args[7] {
		case "queries":
			return []byte(adoSavedQuery), nil
		case "wiql":
			return []byte(`{"queryResultType":"workItem","workItems":[{"id":10}]}`), nil
		}
		var body struct{ IDs []int }
		data, err := os.ReadFile(args[slices.Index(args, "--in-file")+1])
		if err != nil || json.Unmarshal(data, &body) != nil {
			t.Fatal(args, err)
		}
		*batches = append(*batches, body.IDs)
		var values []json.RawMessage
		for _, id := range body.IDs {
			values = append(values, json.RawMessage(items[id]))
		}
		return json.Marshal(map[string]any{"count": len(values), "value": values})
	}}
}

func TestADOItemsSliceTypeReadsChildren(t *testing.T) {
	for _, sliceType := range []string{"", "Task"} {
		var batches [][]int
		args := append(adoArgs(), "--instance", "team")
		if sliceType != "" {
			args = append(args, "--slice-type", sliceType)
		}
		var out, notes bytes.Buffer
		if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{Boards: childBoards(t, &batches)}); code != 0 {
			t.Fatal(code, notes.String())
		}
		var req api.BacklogRequest
		if err := json.Unmarshal(out.Bytes(), &req); err != nil || len(req.Items) != 1 {
			t.Fatal(out.String(), err)
		}
		got := req.Items[0]
		if sliceType == "" {
			if len(batches) != 1 || len(got.Slices) != 1 || got.Slices[0].SourceRef != "" {
				t.Fatalf("default intake changed: batches %v slices %+v", batches, got.Slices)
			}
			continue
		}
		if len(batches) != 2 || !slices.Equal(batches[1], []int{11, 12}) {
			t.Fatalf("child fetch %v", batches)
		}
		if len(got.Slices) != 2 || got.Slices[0].SourceRef != "AB#11" || !slices.Equal(got.Slices[0].PRs, []string{"acme/app#7"}) || !slices.Equal(got.Slices[0].Criteria, []string{"schema migrates"}) || got.Slices[1].Repo != "acme/app" || !slices.Equal(got.Slices[1].After, []int{1}) {
			t.Fatalf("slices %+v", got.Slices)
		}
	}
	var out, notes bytes.Buffer
	if code := cli.RunWithDeps(t.Context(), append(adoArgs(), "--slice-type", "-Task"), &out, &notes, cli.Deps{}); code != 2 {
		t.Fatal(code, notes.String())
	}
}
