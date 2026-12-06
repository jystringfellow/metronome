package cli_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// childLauncher adds environment entries only to the launched process. Arguments
// remain separate from shell source, including fixture paths containing quotes.
func childLauncher(t *testing.T, env []string, args ...string) []string {
	t.Helper()
	var script strings.Builder
	script.WriteString("#!/bin/sh\nexec /usr/bin/env")
	for _, entry := range env {
		script.WriteString(" '")
		script.WriteString(strings.ReplaceAll(entry, "'", "'\"'\"'"))
		script.WriteString("'")
	}
	script.WriteString(" '" + strings.ReplaceAll(args[0], "'", "'\"'\"'") + "' \"$@\"\n")
	path := filepath.Join(t.TempDir(), "child")
	if err := os.WriteFile(path, []byte(script.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	return append([]string{path}, args[1:]...)
}

func TestChildLauncherIsolationAndExitStatus(t *testing.T) {
	t.Parallel()
	marker, wasSet := os.LookupEnv("METRONOME_TEST_HELPER")
	t.Cleanup(func() {
		if got, set := os.LookupEnv("METRONOME_TEST_HELPER"); got != marker || set != wasSet {
			t.Error("launcher changed the parent helper marker")
		}
	})
	for _, value := range []string{"first ' fixture", "second $fixture"} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			args := childLauncher(t, []string{"EXAMPLE_FIXTURE=" + value}, "/bin/sh", "-c", `printf '%s' "$EXAMPLE_FIXTURE"; exit 7`)
			out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).Output()
			var exit *exec.ExitError
			if string(out) != value || !errors.As(err, &exit) || exit.ExitCode() != 7 {
				t.Fatalf("child output %q, exit %v", out, err)
			}
			args = helper(t, "stdout", value)
			out, err = exec.CommandContext(t.Context(), args[0], args[1:]...).Output()
			if err != nil || string(out) != value+"\n" {
				t.Fatalf("helper dispatch output %q, exit %v", out, err)
			}
		})
	}
}
