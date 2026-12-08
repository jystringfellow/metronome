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
		"No GitHub merge write occurs until Slice 3",
	} {
		if !strings.Contains(text, required) {
			t.Errorf("runner guide must describe current holds and manual expiry: missing %q", required)
		}
	}
}
