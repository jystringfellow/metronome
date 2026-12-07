package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
)

const (
	takeoverQuery = `{"queryResultType":"workItem","workItems":[{"id":12}]}`
	activeItem    = `{"count":1,"value":[{"id":12,"fields":{"System.Title":"Export","System.State":"Active","System.AssignedTo":{"uniqueName":"pat@example.com","displayName":"Pat"}}}]}`
)

func fakeTakeoverBoards(t *testing.T, query, batch string) ado.AZ {
	t.Helper()
	return ado.AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
		switch args[7] {
		case "queries":
			return []byte(adoSavedQuery), nil
		case "wiql":
			return []byte(query), nil
		case "workitemsbatch":
			return []byte(batch), nil
		default:
			t.Fatal(args)
			return nil, nil
		}
	}}
}

func TestADOTakeAssignedFlags(t *testing.T) {
	var out, notes bytes.Buffer
	intake := adoArgs()[:8]
	deps := cli.Deps{Boards: fakeTakeoverBoards(t, takeoverQuery, activeItem)}
	const legacy = `{
  "items": [
    {
      "ref": "AB#12",
      "title": "Export",
      "intent": "",
      "owner": "pat@example.com",
      "value": 0,
      "claimed_by": "pat@example.com"
    }
  ]
}` + "\n"
	if code := cli.RunWithDeps(t.Context(), intake, &out, &notes, deps); code != 0 || notes.Len() != 0 || out.String() != legacy {
		t.Fatal(code, out.String(), notes.String())
	}
	out.Reset()
	var backlog api.BacklogRequest
	if code := cli.RunWithDeps(t.Context(), append(slices.Clone(intake), "--take-assigned", " PAT@example.com "), &out, &notes, deps); code != 0 || json.Unmarshal(out.Bytes(), &backlog) != nil || len(backlog.Items) != 1 {
		t.Fatal(code, out.String(), notes.String())
	}
	item := backlog.Items[0]
	if item.Owner != "pat@example.com" || item.OwnerDefaulted || item.ClaimedBy != "" || item.Started != "Active" || item.Takeover == nil || *item.Takeover != (flow.Takeover{Assignee: "pat@example.com", State: "Active"}) {
		t.Fatal(out.String())
	}
	for _, invalid := range []string{"", "a,,b", "a\n", strings.Repeat("é", 201)} {
		out.Reset()
		notes.Reset()
		if code := cli.RunWithDeps(t.Context(), append(slices.Clone(intake), "--take-assigned", invalid), &out, &notes, deps); code != 2 || out.Len() != 0 || !strings.Contains(notes.String(), "--take-assigned must list nonempty entries") {
			t.Fatal(invalid, code, out.String(), notes.String())
		}
	}
	publish := []string{"ado", "publish", "--org", "https://dev.azure.com/example", "--project", "acme", "--take-assigned", "pat@example.com, lee@example.com", "--instance", "laptop-a", "--assignee", "team@example.com"}
	called := 0
	deps.ADOPublisher = adoPublisherStub(func(options ado.PublishOptions, _ io.Reader) error {
		called++
		if !slices.Equal(options.TakeAssigned, []string{"pat@example.com", "lee@example.com"}) || options.Assignee != "team@example.com" {
			t.Fatal(options)
		}
		return nil
	})
	for _, args := range [][]string{publish[:8], publish[:10], append(slices.Clone(publish), "--take-assigned=")} {
		if code := cli.RunWithDeps(t.Context(), args, &out, &notes, deps); code != 2 || called != 0 {
			t.Fatal(code, called, notes.String())
		}
	}
	if code := cli.RunWithDeps(t.Context(), publish, &out, &notes, deps); code != 0 || called != 1 {
		t.Fatal(code, called, notes.String())
	}
}
