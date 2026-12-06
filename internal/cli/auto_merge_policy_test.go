package cli_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestWorkstreamAutoMergePolicyCLI(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.ok("pat", "workstream", "create", "team")
	e.ok("pat", "workstream", "set", "team", "--auto-tiers", "3,1,1", "--merge-approvers", " Team[bot] ,team", "--auto-merge-delay", "600s")
	check := func(tiers, approvers int) {
		t.Helper()
		text := e.ok("pat", "workstream", "list", "--json")
		var views []flow.WorkstreamView
		if err := json.Unmarshal([]byte(text), &views); err != nil {
			t.Fatal(text, err)
		}
		for _, view := range views {
			if view.Name == "team" && (len(view.Merge.AutoTiers) != tiers || len(view.Merge.Approvers) != approvers || view.Merge.AutoMergeDelay != "10m0s") {
				t.Fatal(view)
			}
		}
	}
	check(2, 1)
	e.ok("pat", "workstream", "set", "team", "--auto-tiers", "", "--merge-approvers", "")
	check(0, 0)
	for _, args := range [][]string{{"--auto-tiers", "4"}, {"--auto-tiers", "bad"}, {"--merge-approvers", "bad/login"}, {"--merge-approvers", "bad-", "--auto-merge-delay", "2s"}, {"--merge-approvers", "bad-[bot]"}, {"--auto-merge-delay", "0s"}, {"--auto-merge-delay", ""}, {"--auto-tiers", "1", "--inherit", "merge.approvers"}} {
		output, code := e.run("pat", append([]string{"workstream", "set", "team"}, args...)...)
		if code == 0 {
			t.Fatal(args, output)
		}
	}
	check(0, 0)
	output, code := e.run("other", "workstream", "set", "team", "--auto-tiers", "1")
	if code == 0 || !strings.Contains(output, "owner or operator") {
		t.Fatal(code, output)
	}
}
