package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/secretenv"
)

func startupConfig(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "instance.json")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func cleanStartupEnv(t *testing.T) {
	t.Helper()
	for _, name := range secretenv.Names("METRONOME_TEST_DB", nil) {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}

func TestServeHandoffSeam(t *testing.T) {
	for _, test := range []struct {
		name, token string
		flags       []string
		code, calls int
		diagnostic  string
	}{
		{name: "no secret", flags: []string{"--db=:memory:", "--addr=invalid"}, code: 1},
		{name: "secret", token: "example-failure-value", flags: []string{"--db=:memory:"}, code: 1, calls: 1},
		{name: "bad flag", token: "example-failure-value", flags: []string{"--unknown"}, code: 2},
		{name: "veto", token: "example-failure-value", flags: []string{"--db-env=GH_TOKEN"}, code: 2, diagnostic: "invalid or reserved --db-env name"},
		{name: "conflicting DB flags", token: "example-failure-value", flags: []string{"--db=:memory:", "--db-env=METRONOME_TEST_DB"}, code: 2, diagnostic: "--db and --db-env are mutually exclusive"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cleanStartupEnv(t)
			t.Setenv("GH_TOKEN", test.token)
			var output, notes bytes.Buffer
			calls := 0
			deps := Deps{Handoff: func(snapshot secretenv.Snapshot) error {
				calls++
				if snapshot.Entries["GH_TOKEN"].Value != test.token || snapshot.Entries["GITHUB_TOKEN"].Set {
					t.Error("snapshot did not preserve value and unset entry")
				}
				return errors.New(test.token)
			}}
			args := append([]string{"serve"}, test.flags...)
			var sentinel string
			if test.calls != 0 {
				sentinel = filepath.Join(t.TempDir(), "intake-started")
				config := startupConfig(t, fmt.Sprintf(`{"version":1,"actor":"owner","workstreams":[{"name":"default",
					"intake":{"every":"1ms","command":["touch",%q]}}]}`, sentinel))
				args = append(args, "--addr=127.0.0.1:0", "--config="+config)
			}
			if code := RunWithDeps(t.Context(), args, &output, &notes, deps); code != test.code || calls != test.calls {
				t.Fatalf("exit %d, %d handoffs, stderr %q", code, calls, notes.String())
			}
			if !strings.Contains(notes.String(), test.diagnostic) {
				t.Fatalf("missing expected diagnostic %q in %s", test.diagnostic, &notes)
			}
			if test.calls != 0 {
				if output.Len() != 0 || notes.String() != "metronome serve: startup secret handoff failed\n" {
					t.Fatal("failed handoff continued startup or reported unsafe details")
				}
				if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
					t.Fatalf("failed handoff started intake or could not check sentinel: %v", err)
				}
			}
			if value, set := os.LookupEnv("GH_TOKEN"); !set || value != test.token {
				t.Fatal("environment changed after exit")
			}
		})
	}
}

func TestServeEnvironmentVetoes(t *testing.T) {
	cleanStartupEnv(t)
	config := startupConfig(t, `{"version":1,"connectors":[`+
		`{"name":"feed","kind":"http","allowed_prefixes":["https://example.com/"],"token_envs":["EXAMPLE_BEARER"]},`+
		`{"name":"notion","kind":"notion","token_env":"EXAMPLE_NOTION","databases":["00000000-0000-0000-0000-000000000001"]}]}`)
	for _, name := range []string{"PATH", "LD_PRELOAD", "GOOGLE_SQL_URL", "DB_PROXY", "SSH_DB", "XDG_DB", "LC_DB", "GIT_DB", "GH_TOKEN", "METRONOME_GITHUB_APP_ID", "METRONOME_PARAM_X",
		"METRONOME_URL", "METRONOME_ACTOR", "METRONOME_TOKEN", "METRONOME_RUN_AS", "METRONOME_NOTIFY_PHASE",
		"METRONOME_SLACK_BOT_TOKEN", "METRONOME_SLACK_APP_TOKEN", secretenv.Marker, "EXAMPLE_BEARER", "EXAMPLE_NOTION", "METRONOME_DB", "METRONOME_TEST_DB"} {
		t.Run(name, func(t *testing.T) {
			var notes bytes.Buffer
			want := "invalid or reserved --db-env"
			switch name {
			case "EXAMPLE_BEARER", "EXAMPLE_NOTION":
				want = "cannot also be used by --db-env"
			case "METRONOME_DB", "METRONOME_TEST_DB":
				t.Setenv(name, "")
				want = "unset or empty"
			}
			code := Run(t.Context(), []string{"serve", "--db-env=" + name, "--config=" + config}, io.Discard, &notes)
			if code != 2 || !strings.Contains(notes.String(), want) {
				t.Fatalf("exit %d, stderr %q", code, &notes)
			}
		})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer example-value" {
			t.Error("standalone HTTP lost its bearer")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"items":[]}`)
	}))
	defer server.Close()
	for _, name := range []string{"PATH", "LD_PRELOAD"} {
		config := startupConfig(t, fmt.Sprintf(`{"version":1,"connectors":[{"name":"feed","kind":"http","allowed_prefixes":["%s/"],"token_envs":[%q]}]}`, server.URL, name))
		var notes bytes.Buffer
		if code := Run(t.Context(), []string{"serve", "--config=" + config}, io.Discard, &notes); code != 2 || !strings.Contains(notes.String(), "invalid HTTP token environment name") {
			t.Fatalf("configured %s: exit %d, stderr %q", name, code, &notes)
		}
		deps := Deps{Getenv: func(string) string { return "example-value" }}
		if code := RunWithDeps(t.Context(), []string{"http", "items", "--url=" + server.URL, "--allow-prefix=" + server.URL + "/", "--token-env=" + name}, io.Discard, &notes, deps); code != 0 {
			t.Fatalf("standalone %s: exit %d, stderr %q", name, code, &notes)
		}
	}
}

func TestServeCapturedRedactionAndEnvironment(t *testing.T) {
	cleanStartupEnv(t)
	t.Setenv("GH_TOKEN", "example-global-value")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("EXAMPLE_FEED", "xyz")
	t.Setenv("EXAMPLE_HTTP_TOKEN", "example-matching-http-value")
	t.Setenv("METRONOME_TEST_DB", ":memory:")
	config := startupConfig(t, `{"version":1,"connectors":[{"name":"feed","kind":"http","allowed_prefixes":["https://example.com/xyz/"],"token_envs":["EXAMPLE_FEED"]}]}`)
	if code := Run(t.Context(), []string{"serve", "--config=" + config, "--db-env=METRONOME_TEST_DB"}, io.Discard, io.Discard); code != 2 {
		t.Fatal("the connector redactor did not flag a non-pattern HTTP value in a prefix")
	}
	for name, want := range map[string]string{"GH_TOKEN": "example-global-value", "GITHUB_TOKEN": "", "METRONOME_TEST_DB": ":memory:", "EXAMPLE_FEED": "xyz"} {
		if value, ok := os.LookupEnv(name); !ok || value != want {
			t.Errorf("%s was changed", name)
		}
	}
	snapshot := secretenv.Snapshot{ConfigPresent: true, Config: []byte(`{"connectors":[{"kind":"http","token_envs":["EXAMPLE_HTTP_TOKEN"]}]}`), Entries: map[string]secretenv.Entry{}}
	want := environmentSecrets(os.Environ())
	slices.Sort(want)
	for _, name := range secretenv.Names("", snapshot.Config) {
		value, set := os.LookupEnv(name)
		snapshot.Entries[name] = secretenv.Entry{Value: value, Set: set}
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{received: &snapshot, auth: &appAuth{getenv: os.Getenv}}
	if err := a.prepareServe(nil); err != nil {
		t.Fatal(err)
	}
	if got := a.loopRedactor(nil, nil, "xyz")("xyz and example-global-value"); got != "[redacted] and [redacted]" {
		t.Fatal("loop did not redact exact short bearer and reconstructed global secret")
	}
	if a.redact("example-matching-http-value") != "[redacted]" {
		t.Fatal("received HTTP token was not included in the global secret set")
	}
	if !slices.Equal(slices.Sorted(slices.Values(a.envSecrets)), want) {
		t.Fatal("received global secret set differs from original")
	}
}
