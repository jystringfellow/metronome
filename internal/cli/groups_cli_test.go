package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestWorkstreamGroupsCLI(t *testing.T) {
	e := newEnv(t)
	e.ok("pat", "workstream", "create", "billing")
	e.ok("sam", "workstream", "create", "search")

	e.ok("pat", "workstream", "set", "billing", "--groups", "Platform,pat,platform")
	e.ok("sam", "workstream", "set", "search", "--groups", "platform")

	text := e.ok("pat", "workstream", "list")
	if !strings.Contains(text, "billing groups: pat, platform\n") || !strings.Contains(text, "search groups: platform\n") {
		t.Fatalf("unexpected workstream list output:\n%s", text)
	}

	var views []flow.WorkstreamView
	if err := json.Unmarshal([]byte(e.ok("pat", "workstream", "list", "--group", "pat", "--json")), &views); err != nil {
		t.Fatal(err)
	}
	if len(views) != 1 || views[0].Name != "billing" || !reflect.DeepEqual(views[0].Groups, []string{"pat", "platform"}) {
		t.Fatalf("unexpected grouped list: %+v", views)
	}

	if err := json.Unmarshal([]byte(e.ok("pat", "workstream", "list", "--group", "platform", "--json")), &views); err != nil {
		t.Fatal(err)
	}
	if len(views) != 2 || views[0].Name != "billing" || views[1].Name != "search" {
		t.Fatalf("unexpected platform list: %+v", views)
	}

	dir := t.TempDir()
	billingFile := filepath.Join(dir, "billing.json")
	searchFile := filepath.Join(dir, "search.json")
	if err := os.WriteFile(billingFile, []byte(`{"items":[{"ref":"ACME-1","title":"Billing task","owner":"pat"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(searchFile, []byte(`{"items":[{"ref":"ACME-2","title":"Search task","owner":"sam"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	e.ok("pat", "backlog", "sync", "--workstream", "billing", billingFile)
	e.ok("sam", "backlog", "sync", "--workstream", "search", searchFile)

	var board api.Board
	if err := json.Unmarshal([]byte(e.ok("pat", "board", "--group", "pat", "--json")), &board); err != nil {
		t.Fatal(err)
	}
	if len(board.Workstreams) != 1 || board.Workstreams[0].Name != "billing" || len(board.Items) != 1 || board.Items[0].Ref != "ACME-1" {
		t.Fatalf("unexpected grouped board: %+v", board)
	}

	if _, code := e.run("pat", "workstream", "set", "billing", "--groups", "pat", "--execute", "3"); code == 0 {
		t.Fatal("expected error combining --groups with --execute")
	}

	e.ok("pat", "workstream", "set", "billing", "--groups", "")
	if text := e.ok("pat", "workstream", "list"); strings.Contains(text, "billing groups:") {
		t.Fatalf("expected cleared groups for billing:\n%s", text)
	}
}
