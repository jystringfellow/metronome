package cli

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/processenv"
)

func unsetSecretTestEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal("cannot unset test variable", name)
	}
}

func clearSecretTestEnv(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if knownServeCredential(name) || secretEnvName.MatchString(name) {
			unsetSecretTestEnv(t, name)
		}
	}
}

func writeSecretTestFile(t *testing.T, name, value string) string {
	t.Helper()
	unsetSecretTestEnv(t, name)
	path := filepath.Join(t.TempDir(), "fixture-path")
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal("cannot write secret fixture")
	}
	t.Setenv(name+"_FILE", path)
	return path
}

func TestResolveSecretFiles(t *testing.T) {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", serveDBEnv, appKeyEnv, "EXAMPLE_BEARER"} {
		t.Run(name, func(t *testing.T) {
			const value = " fixture-value\n"
			writeSecretTestFile(t, name, value)
			values, err := resolveSecretFiles([]string{name})
			if err != nil || values[name] != value || os.Getenv(name) != "" {
				t.Fatal("file overlay did not preserve the supplied bytes privately", err)
			}
			var out, stderr bytes.Buffer
			missingConfig := filepath.Join(t.TempDir(), "missing-config")
			code := Run(t.Context(), []string{"serve", "--secret-file", name, "--secret-files-only", "--config", missingConfig}, &out, &stderr)
			if code != 2 || !strings.Contains(stderr.String(), "config "+missingConfig+":") {
				t.Fatal("serve did not resolve the file before validating config")
			}
		})
	}
	value := strings.Repeat("x", maxSecretFile)
	writeSecretTestFile(t, "EXAMPLE_BEARER", value)
	values, err := resolveSecretFiles([]string{"EXAMPLE_BEARER"})
	if err != nil || values["EXAMPLE_BEARER"] != value {
		t.Fatal("1 MiB file did not resolve", err)
	}
}

func TestServeSecretFileUsageErrors(t *testing.T) {
	const name = "GH_TOKEN"
	const value = "fixture-private-value"
	for _, test := range []struct {
		label, declare, diagnostic string
		prepare                    func(*testing.T, string) []string
	}{
		{"PATH", "PATH", "invalid", nil},
		{"LD_PRELOAD", "LD_PRELOAD", "invalid", nil},
		{"METRONOME_TOKEN", "METRONOME_TOKEN", "invalid", nil},
		{"FOO_FILE", "FOO_FILE", "invalid", nil},
		{"direct", name, "also set directly", func(t *testing.T, _ string) []string { t.Setenv(name, value); return nil }},
		{"direct empty", name, "also set directly", func(t *testing.T, _ string) []string { t.Setenv(name, ""); return nil }},
		{"unset path", name, "unset or empty", func(t *testing.T, _ string) []string { unsetSecretTestEnv(t, name+"_FILE"); return nil }},
		{"empty path", name, "unset or empty", func(t *testing.T, _ string) []string { t.Setenv(name+"_FILE", ""); return nil }},
		{"unreadable", name, "cannot be read", func(t *testing.T, path string) []string { t.Setenv(name+"_FILE", path+"-missing"); return nil }},
		{"directory", name, "cannot be read", func(t *testing.T, path string) []string { t.Setenv(name+"_FILE", filepath.Dir(path)); return nil }},
		{"empty file", name, "1 byte to 1 MiB", func(t *testing.T, _ string) []string { writeSecretTestFile(t, name, ""); return nil }},
		{"oversize", name, "1 byte to 1 MiB", func(t *testing.T, _ string) []string {
			writeSecretTestFile(t, name, strings.Repeat("x", maxSecretFile+1))
			return nil
		}},
		{"NUL", name, "NUL byte", func(t *testing.T, _ string) []string { writeSecretTestFile(t, name, "a\x00b"); return nil }},
		{"duplicate", name, "declared twice", func(*testing.T, string) []string { return []string{"--secret-file", name} }},
	} {
		t.Run(test.label, func(t *testing.T) {
			clearSecretTestEnv(t)
			path := writeSecretTestFile(t, name, value)
			args := []string{"--secret-file", test.declare}
			if test.prepare != nil {
				args = append(args, test.prepare(t, path)...)
			}
			assertSecretStartupRefused(t, test.declare, test.diagnostic, args, path, value, "fixture-path")
		})
	}
}

func assertSecretStartupRefused(t *testing.T, name, diagnostic string, args []string, private ...string) {
	t.Helper()
	db := filepath.Join(t.TempDir(), "unused.db")
	var out, stderr bytes.Buffer
	code := RunWithDeps(t.Context(), append([]string{"serve", "--db", db}, args...), &out, &stderr, Deps{
		Getenv: func(name string) string {
			if strings.HasPrefix(name, "METRONOME_GITHUB_APP_") {
				t.Error("startup reached GitHub App setup before refusing the input")
				return "invalid fixture setting"
			}
			return ""
		},
	})
	if code != 2 || out.Len() != 0 || !strings.Contains(stderr.String(), name) || !strings.Contains(stderr.String(), diagnostic) {
		t.Fatalf("did not refuse %s for %s before serving (exit %d)", name, diagnostic, code)
	}
	for _, value := range private {
		if strings.Contains(stderr.String(), value) {
			t.Fatal("startup error disclosed private input")
		}
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatal("startup opened the store")
	}
}

func TestServeSecretFilesOnlyRefusals(t *testing.T) {
	clearSecretTestEnv(t)
	t.Run("GitHub", func(t *testing.T) {
		t.Setenv("GH_TOKEN", "abc")
		assertSecretStartupRefused(t, "GH_TOKEN", "--secret-files-only", []string{"--secret-files-only"}, "abc")
	})
	for _, name := range []string{processenv.SlackBotToken, processenv.SlackAppToken} {
		t.Run(name, func(t *testing.T) {
			const token = "example-slack-token"
			t.Setenv(name, token)
			assertSecretStartupRefused(t, name, "--secret-files-only", []string{"--secret-files-only"}, token)
		})
	}
	config := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(config, []byte(`{"version":1,"actor":"operator","connectors":[{"name":"feed","kind":"http","allowed_prefixes":["https://example.com/"],"token_envs":["EXAMPLE_BEARER","EXAMPLE_BEARER_FILE","EXAMPLE_SECOND"]}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--config", config, "--secret-files-only"}
	t.Run("connector", func(t *testing.T) {
		t.Setenv("EXAMPLE_BEARER", "abc")
		assertSecretStartupRefused(t, "EXAMPLE_BEARER", "--secret-files-only", args, "abc")
	})
	t.Run("connector path collision", func(t *testing.T) {
		path := writeSecretTestFile(t, "EXAMPLE_BEARER", "fixture-value")
		assertSecretStartupRefused(t, "EXAMPLE_BEARER_FILE", "cannot also be a connector", append(slices.Clone(args), "--secret-file", "EXAMPLE_BEARER"), path)
	})
	t.Run("connector DB collision", func(t *testing.T) {
		path := writeSecretTestFile(t, "EXAMPLE_SECOND", "fixture-value")
		assertSecretStartupRefused(t, "EXAMPLE_SECOND", "database and connector", append(slices.Clone(args), "--secret-file", "EXAMPLE_SECOND", "--db-env", "EXAMPLE_SECOND"), path)
	})
}

type secretServeStartup chan string

func (started secretServeStartup) Write(data []byte) (int, error) {
	if line, ok := strings.CutPrefix(string(data), "metronome serving on "); ok {
		address, _, _ := strings.Cut(line, " ")
		started <- address
	}
	return len(data), nil
}

func TestServeSecretFilesOnlyReady(t *testing.T) {
	clearSecretTestEnv(t)
	writeSecretTestFile(t, "GH_TOKEN", "example-file-token")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	started := make(secretServeStartup, 1)
	done := make(chan struct{})
	var stderr bytes.Buffer
	var code int
	args := []string{"serve", "--addr", "127.0.0.1:0", "--db", filepath.Join(t.TempDir(), "test.db"), "--secret-files-only", "--secret-file", "GH_TOKEN"}
	go func() {
		defer close(done)
		code = RunWithDeps(ctx, args, started, &stderr, Deps{Getenv: func(string) string { return "" }})
	}()
	defer func() {
		cancel()
		<-done
		if code != 0 {
			t.Errorf("serve exited %d: %s", code, stderr.String())
		}
	}()
	var address string
	select {
	case address = <-started:
	case <-done:
		t.Fatal("serve exited before listening")
	case <-ctx.Done():
		t.Fatal("serve did not start")
	}
	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address+"/readyz", nil)
	if err != nil {
		t.Fatal(err)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
		}
		select {
		case <-done:
			t.Fatal("serve exited before readiness")
		case <-ctx.Done():
			t.Fatal("serve did not return HTTP 200 from /readyz")
		case <-ticker.C:
		}
	}
}

func TestFileSecretChildScope(t *testing.T) {
	clearSecretTestEnv(t)
	const notionName = "EXAMPLE_NOTION_BEARER"
	profiles := []instance.Connector{{Kind: "notion", TokenEnv: notionName}}
	names := []string{"GH_TOKEN", serveDBEnv, appKeyEnv, "EXAMPLE_DB", notionName}
	for _, name := range names {
		writeSecretTestFile(t, name, "value-for-"+name)
	}
	files, err := resolveSecretFiles(names)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{fileSecrets: files}
	if err := a.configureSecretFiles("EXAMPLE_DB", profiles, true); err != nil {
		t.Fatal(err)
	}
	var connectorSecrets []string
	notion := a.captureNotionTokens(profiles, a.serveGetenv, &connectorSecrets)
	for _, provider := range []string{"", "http", "notion"} {
		var extra []string
		if provider == "notion" {
			extra = []string{notionName + "=" + notion[notionName]}
		}
		env, err := a.providerChildEnv(t.Context(), "", githubapp.ReadOnly, nil, provider, extra...)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]string{}
		for _, entry := range env {
			name, value, _ := strings.Cut(entry, "=")
			if _, exists := seen[name]; exists {
				t.Fatal("duplicate child environment key", name)
			}
			seen[name] = value
		}
		for _, name := range names {
			if _, exists := seen[name+"_FILE"]; exists {
				t.Fatal("child inherited a secret file variable", name)
			}
			value, exists := seen[name]
			want := (name == "GH_TOKEN" && provider == "") || (name == notionName && provider == "notion")
			if exists != want || (want && value != files[name]) {
				t.Fatal("incorrect credential scope", name, provider)
			}
		}
	}
	env, err := a.childEnv(t.Context(), "", githubapp.ReadOnly, nil, "GH_TOKEN=value")
	if err != nil || strings.Count("\n"+strings.Join(env, "\n"), "\nGH_TOKEN=") != 1 || !slices.Contains(env, "GH_TOKEN=value") {
		t.Fatal("childEnv did not replace a key")
	}
}

func TestFileSecretRedactsStartupErrorLikeEnvironment(t *testing.T) {
	clearSecretTestEnv(t)
	const value = "example-secret-value"
	var outputs []string
	for _, delivered := range []bool{false, true} {
		args := []string{"serve", "--addr", value, "--db", filepath.Join(t.TempDir(), "test.db")}
		if delivered {
			writeSecretTestFile(t, "GH_TOKEN", value)
			args = append(args, "--secret-file", "GH_TOKEN")
		} else {
			t.Setenv("GH_TOKEN", value)
		}
		var out, stderr bytes.Buffer
		if code := Run(t.Context(), args, &out, &stderr); code != 1 || strings.Contains(stderr.String(), value) || !strings.Contains(stderr.String(), "[redacted]") {
			t.Fatal("startup error did not redact GH_TOKEN")
		}
		outputs = append(outputs, stderr.String())
	}
	if outputs[0] != outputs[1] {
		t.Fatal("file and environment redaction differ")
	}
}
