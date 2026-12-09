//go:build unix

package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/secretenv"
)

func TestServeSourceCredentialDecodeDiagnostics(t *testing.T) {
	// Exercise Main and the real secret handoff, rather than only config check's redactor.
	binary := filepath.Join(t.TempDir(), "metronome")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../../cmd/metronome")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v: %s", err, output)
	}
	const name = "EXAMPLE_ACCESS"
	for _, delivery := range []string{"direct", "file"} {
		for _, value := range []string{"example-source-sentinel", "example-source-line-one\nexample-source-line-two\"quoted\\value\t<end>"} {
			shape := "plain"
			if strings.Contains(value, "\n") {
				shape = "escaped"
			}
			t.Run(delivery+"/"+shape, func(t *testing.T) {
				dir := t.TempDir()
				data, err := json.Marshal(map[string]any{
					"version":       1,
					"actor":         "example",
					"skill_sources": []any{map[string]string{"repo": "acme/skills", "token_env": name}},
					value:           true, // The decoder includes unknown field names in its error.
				})
				if err != nil {
					t.Fatal(err)
				}
				config := filepath.Join(dir, "instance.json")
				if err := os.WriteFile(config, data, 0600); err != nil {
					t.Fatal(err)
				}
				db := filepath.Join(dir, "never-created.db")
				command := exec.CommandContext(t.Context(), binary, "serve", "--config="+config, "--db="+db)
				private := map[string]bool{name: true, name + "_FILE": true}
				for _, key := range secretenv.Names("", data) {
					private[key] = true
				}
				for _, entry := range os.Environ() {
					key, _, _ := strings.Cut(entry, "=")
					if !private[key] {
						command.Env = append(command.Env, entry)
					}
				}
				if delivery == "file" {
					path := filepath.Join(dir, "credential")
					if err := os.WriteFile(path, []byte(value), 0600); err != nil {
						t.Fatal(err)
					}
					command.Env = append(command.Env, name+"_FILE="+path)
					command.Args = append(command.Args, "--secret-file="+name, "--secret-files-only")
				} else {
					command.Env = append(command.Env, name+"="+value)
				}
				output, err := command.CombinedOutput()
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 2 {
					t.Fatalf("want config refusal, got %v: %s", err, output)
				}
				if !strings.Contains(string(output), "unknown field") || !strings.Contains(string(output), "[redacted]") {
					t.Error("expected a redacted decode diagnostic")
				}
				quoted := strconv.Quote(value)
				encoded, _ := json.Marshal(value)
				for _, form := range []string{value, quoted[1 : len(quoted)-1], string(encoded[1 : len(encoded)-1]), "example-source-line-one"} {
					if strings.Contains(string(output), form) {
						t.Error("source credential leaked in startup diagnostic")
					}
				}
				if _, err := os.Stat(db); !os.IsNotExist(err) {
					t.Fatalf("invalid config reached database: %v", err)
				}
			})
		}
	}
}
