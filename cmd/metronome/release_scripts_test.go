package main

import (
	"os/exec"
	"testing"
)

func TestReleaseScripts(t *testing.T) {
	for _, tool := range []string{"sh", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required: %v", tool, err)
		}
	}
	cmd := exec.Command("sh", ".github/release/test.sh")
	cmd.Dir = "../.."
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("release scripts: %v\n%s", err, output)
	}
}
