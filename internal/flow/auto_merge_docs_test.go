package flow_test

import (
	"os"
	"strings"
	"testing"
)

func TestRunnerGuideAutoMergeLifecycleIsCurrent(t *testing.T) {
	data, err := os.ReadFile("../../docs/runners.md")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(string(data)), " ")
	if strings.Contains(text, "hold lifecycle and automated merge execution arrive in later slices") {
		t.Fatal("runner guide incorrectly defers the implemented hold lifecycle")
	}
	for _, required := range []string{
		"can enter an `auto_merge_hold`",
		"immediately before one SHA-pinned merge PUT",
	} {
		if !strings.Contains(text, required) {
			t.Errorf("runner guide must describe current holds and fenced execution: missing %q", required)
		}
	}
}

func TestMergeDecisionDocsDistinguishSnapshotAndActivityNull(t *testing.T) {
	for _, path := range []string{"../../SPEC.md", "../../docs/runners.md"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(string(data)), " ")
		for _, required := range []string{
			"A null or omitted PR snapshot decision is unknown",
			"GraphQL activity",
			"cannot repair a null or omitted snapshot decision",
		} {
			if !strings.Contains(text, required) {
				t.Errorf("%s must distinguish unknown snapshot evidence from explicit activity null: missing %q", path, required)
			}
		}
	}
}
