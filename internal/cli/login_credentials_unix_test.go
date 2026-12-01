//go:build unix

package cli_test

import (
	"os"
	"testing"
)

func assertCredentialsPrivate(t *testing.T, dir, file string) {
	t.Helper()
	for name, want := range map[string]os.FileMode{dir: 0700, file: 0600} {
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("credential permissions: %v, %v", info, err)
		}
	}
}

func exposeCredentials(t *testing.T, file string) {
	t.Helper()
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
}

func credentialEnvProbe() []string {
	return []string{"sh", "-ec",
		`test "${METRONOME_TOKEN-unset}:${METRONOME_RUN_TOKEN-unset}:${METRONOME_CREDENTIALS-}" = unset:unset:none; printf '%s\n' '{"items":[]}'`}
}
