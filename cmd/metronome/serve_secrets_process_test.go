//go:build unix

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/buildinfo"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/secretenv"
	"golang.org/x/sys/unix"
)

var secretsTestBuild = buildinfo.Info{Version: "v0.0.0-secrets-test", Commit: "secrets-fixture", Modified: new(false)}

func buildSecretsTestBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "metronome")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	const stamp = "-X github.com/jystringfellow/metronome/internal/buildinfo."
	flags := stamp + "version=" + secretsTestBuild.Version + " " + stamp + "commit=" + secretsTestBuild.Commit + " " + stamp + "modified=false"
	cmd := exec.CommandContext(ctx, filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", bin, "-ldflags", flags, "./")
	cmd.WaitDelay = 5 * time.Second
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build metronome: %v\n%s", err, output)
	}
	return bin
}

const testControl = "EXAMPLE_CONTROL=survives-secret-handoff"

const (
	fixtureHTTPBearer       = "example-http-credential"
	fixtureMatchingBearer   = "example-matching-bearer"
	fixtureStderrDiagnostic = "registered intake stderr: "
)

func serveTestEnv(dir string) []string {
	return []string{"PATH=/usr/bin:/bin", "USER=owner", "HOME=" + dir, "TMPDIR=" + dir, testControl}
}

type serveEnvironmentProbe struct {
	ParentPID int
	Parent    string
	Own       []string
}

func writeServeEnvironmentProbe(mode, path string) error {
	probe := serveEnvironmentProbe{ParentPID: os.Getppid(), Own: os.Environ()}
	if mode == "intake" || mode == "intake-stderr" {
		var data []byte
		var err error
		if runtime.GOOS == "darwin" {
			data, err = exec.Command("/bin/ps", "eww", "-p", strconv.Itoa(probe.ParentPID)).Output()
		} else {
			data, err = os.ReadFile(fmt.Sprintf("/proc/%d/environ", probe.ParentPID))
		}
		if err != nil {
			return fmt.Errorf("read parent's startup environment: %w", err)
		}
		probe.Parent = string(data)
	}
	data, err := json.Marshal(probe)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	if mode == "intake-stderr" {
		fmt.Fprintln(os.Stderr, fixtureStderrDiagnostic+fixtureHTTPBearer+" and "+fixtureMatchingBearer)
	}
	if mode == "intake" || mode == "intake-stderr" {
		_, err = fmt.Fprintln(os.Stdout, `{"items":[{"ref":"EXAMPLE-1","title":"Example","owner":"owner"},{"ref":"EXAMPLE-2","title":"Another item","owner":"owner"}]}`)
	} else if mode == "runner" {
		err = os.WriteFile(os.Getenv("METRONOME_BRANCH_FILE"), []byte("example/work\n"), 0600)
	}
	return err
}

type secretsProcess struct {
	cmd        *exec.Cmd
	out, notes syncBuffer
	done       chan struct{}
	err        error
}

func startSecretsProcess(t *testing.T, cmd *exec.Cmd) *secretsProcess {
	t.Helper()
	child := &secretsProcess{cmd: cmd, done: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = &child.out, &child.notes
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		child.err = cmd.Wait()
		close(child.done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		child.wait(t)
	})
	return child
}

func (child *secretsProcess) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-child.done:
		return child.err
	case <-time.After(10 * time.Second):
		t.Fatal("serve child did not exit")
		return nil
	}
}

func (child *secretsProcess) until(t *testing.T, label string, test func(context.Context) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if test(ctx) {
			return
		}
		select {
		case <-child.done:
			t.Fatalf("waiting for %s: child exited: %v\n%s\n%s", label, child.err, &child.out, &child.notes)
		case <-ctx.Done():
			t.Fatalf("waiting for %s: deadline\n%s\n%s", label, &child.out, &child.notes)
		case <-tick.C:
		}
	}
}

func (child *secretsProcess) ready(t *testing.T) api.Client {
	t.Helper()
	client := api.Client{Actor: "owner", HTTP: &http.Client{Timeout: time.Second}}
	child.until(t, "readiness", func(ctx context.Context) bool {
		line, _, _ := strings.Cut(child.out.String(), "\n")
		if _, ok := strings.CutPrefix(line, "metronome serving on "); !ok {
			return false
		}
		client.BaseURL = strings.Fields(line)[3]
		var response struct{ Status string }
		return client.Get(ctx, "/readyz", &response) == nil && response.Status == "ready"
	})
	return client
}

func (child *secretsProcess) stop(t *testing.T, wantApp bool) {
	t.Helper()
	if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := child.wait(t); err != nil {
		t.Fatalf("SIGTERM exit: %v\n%s", err, &child.notes)
	}
	if strings.Count(child.out.String(), "metronome serving on ") != 1 || strings.Count(child.notes.String(), "github app:") != map[bool]int{true: 1, false: 0}[wantApp] {
		t.Fatalf("unexpected startup banners:\n%s\n%s", &child.out, &child.notes)
	}
}

func (child *secretsProcess) probe(t *testing.T, path string) serveEnvironmentProbe {
	t.Helper()
	var probe serveEnvironmentProbe
	child.until(t, filepath.Base(path), func(context.Context) bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		if err := json.Unmarshal(data, &probe); err != nil {
			t.Fatal(err)
		}
		return true
	})
	return probe
}

func postServeFixture(t *testing.T, client api.Client, path string, value any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := client.Post(ctx, path, "", value, nil); err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
}

const fixtureInstallationID = "98173425"

func testAppEnv(t *testing.T) []string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		t.Fatal(err)
	}
	return []string{"METRONOME_GITHUB_APP_ID=example-app-id", "METRONOME_GITHUB_APP_INSTALLATION_ID=" + fixtureInstallationID,
		"METRONOME_GITHUB_APP_PRIVATE_KEY=" + string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}
}

func probeCommand(mode, path string) []string {
	return []string{os.Args[0], "serve-environment-probe", mode, path}
}

func assertNoEnvironmentValues(t *testing.T, environ string, captured []string) {
	t.Helper()
	for _, entry := range captured {
		name, value, _ := strings.Cut(entry, "=")
		first, _, _ := strings.Cut(value, "\n")
		if first != "" && strings.Contains(environ, first) {
			t.Errorf("environment contains captured %s value", name)
		}
	}
}

func TestServeSecretHandoffProcess(t *testing.T) {
	bin := buildSecretsTestBinary(t)
	appEnv := testAppEnv(t)
	for _, mode := range []string{"no App", "App discovery", "App limit default permissions", "App limit write permissions"} {
		t.Run(mode, func(t *testing.T) {
			app, limit := mode != "no App", strings.HasPrefix(mode, "App limit")
			permissions := ""
			if mode == "App limit write permissions" {
				permissions = "write"
			}
			dir := t.TempDir()
			db := filepath.Join(dir, "captured-database.db")
			configPath := filepath.Join(dir, "instance.json")
			intakePath, notifyPath, runnerPath := filepath.Join(dir, "intake.json"), filepath.Join(dir, "notify.json"), filepath.Join(dir, "runner.json")
			var authLock sync.Mutex
			headers := map[string]string{}
			var appRequests atomic.Int32
			feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if app {
					appRequests.Add(1)
					installation := "/app/installations/" + fixtureInstallationID
					if limit && r.Method == http.MethodGet && r.URL.Path == installation {
						fmt.Fprint(w, `{"target_type":"Organization","permissions":{"contents":"write","organization_projects":"write"}}`)
						return
					}
					if !limit || r.Method != http.MethodPost || r.URL.Path != installation+"/access_tokens" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
						t.Error("unexpected GitHub App API request")
						w.WriteHeader(http.StatusNotFound)
						return
					}
					var request struct{ Permissions map[string]string }
					_ = json.NewDecoder(r.Body).Decode(&request)
					if (permissions == "write" && len(request.Permissions) != 0) || (permissions != "write" && request.Permissions["contents"] != "read") {
						t.Error("incorrect installation token permissions requested")
					}
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{"token": "example-installation-token", "expires_at": time.Now().Add(time.Hour), "permissions": map[string]string{"contents": "read"}})
					return
				}
				authLock.Lock()
				headers[r.URL.Path] = r.Header.Get("Authorization")
				authLock.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/short" {
					fmt.Fprint(w, `{"items":[{"ref":"SHORT-1","title":"echo ~Q~","owner":"owner"}]}`)
					return
				}
				fmt.Fprint(w, `{"items":[{"ref":"HTTP-1","title":"HTTP Example","owner":"owner"}]}`)
			}))
			defer feed.Close()
			stream := map[string]any{"name": "default", "owners": []string{"owner"}}
			probeMode := "intake"
			if !app {
				probeMode = "intake-stderr"
			}
			cfg := instance.Config{Version: 1, Actor: "owner", Commands: []instance.RegisteredCommand{{Name: "probe", Kind: "intake", GitHubPermissions: permissions, Command: probeCommand(probeMode, intakePath)}}}
			github := []string{"GH_TOKEN=example-ambient-gh", "GITHUB_TOKEN=example-ambient-github",
				"GH_ENTERPRISE_TOKEN=example-ambient-enterprise-gh", "GITHUB_ENTERPRISE_TOKEN=example-ambient-enterprise-github"}
			captured := []string{"METRONOME_TEST_DB=file:" + db}
			if app {
				for _, entry := range appEnv {
					if limit || !strings.HasPrefix(entry, "METRONOME_GITHUB_APP_INSTALLATION_ID=") {
						captured = append(captured, entry)
					}
				}
			} else {
				stream["notify"] = map[string]any{"every": "40ms", "command": probeCommand("notify", notifyPath)}
				cfg.Commands = append(cfg.Commands, instance.RegisteredCommand{Name: "worker", Kind: "dispatch", Command: probeCommand("runner", runnerPath)})
				cfg.Connectors = []instance.Connector{
					{Name: "feeds", Kind: "http", AllowedPrefixes: []string{feed.URL + "/"}, TokenEnvs: []string{"EXAMPLE_FEED", "EXAMPLE_SHORT", "EXAMPLE_MISSING", "EXAMPLE_EMPTY", "EXAMPLE_MATCHING_TOKEN"}},
					{Name: "notion", Kind: "notion", Databases: []string{"00000000-0000-0000-0000-000000000001"}, TokenEnv: "EXAMPLE_NOTION"},
				}
				captured = append(captured, "EXAMPLE_FEED="+fixtureHTTPBearer, "EXAMPLE_MATCHING_TOKEN="+fixtureMatchingBearer,
					"EXAMPLE_SHORT=~Q~", "EXAMPLE_NOTION=example-notion-credential", "EXAMPLE_EMPTY=",
					"METRONOME_SLACK_BOT_TOKEN=example-slack-bot-credential", "METRONOME_SLACK_APP_TOKEN=example-slack-app-credential")
			}
			data, err := json.Marshal(struct {
				instance.Config
				Workstreams []map[string]any `json:"workstreams"`
			}{cfg, []map[string]any{stream}})
			if err != nil {
				t.Fatal(err)
			}
			var fifoFD int
			if app {
				if err := os.WriteFile(configPath, data, 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := unix.Mkfifo(configPath, 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(bin, "serve", "--config", configPath, "--db-env", "METRONOME_TEST_DB", "--addr", "127.0.0.1:0", "--tick", "1h")
			cmd.Dir, cmd.Env = dir, append(append(serveTestEnv(dir), captured...), github...)
			if app {
				cmd.Env = append(cmd.Env, "METRONOME_GITHUB_API_URL="+feed.URL)
			}
			child := startSecretsProcess(t, cmd)
			if !app {
				child.until(t, "FIFO reader", func(context.Context) bool {
					fifoFD, err = unix.Open(configPath, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
					return err == nil
				})
				written, err := unix.Write(fifoFD, data)
				_ = unix.Close(fifoFD)
				if err != nil || written != len(data) {
					t.Fatalf("write FIFO: %d/%d, %v", written, len(data), err)
				}
			}
			client := child.ready(t)
			if info, err := os.Stat(db); err != nil || info.Size() == 0 {
				t.Fatal("captured SQLite URL was not used", err)
			}
			const sources = "/v1/workstreams/default/sources"
			postServeFixture(t, client, sources, flow.SourceSpec{Name: "registered", Command: "probe", Every: "1h"})
			probe := child.probe(t, intakePath)
			if probe.ParentPID != cmd.Process.Pid || !strings.Contains(probe.Parent, testControl) || !strings.Contains(probe.Parent, secretenv.Marker+"=") {
				t.Fatal("initial environment does not belong to the scrubbed original PID")
			}
			parentEntries := strings.FieldsFunc(probe.Parent, func(char rune) bool { return char == '\x00' || char == ' ' || char == '\n' })
			parentCaptured := append(slices.Clone(captured), github...)
			assertNoEnvironmentValues(t, probe.Parent, parentCaptured)
			for _, entry := range parentCaptured {
				name, _, _ := strings.Cut(entry, "=")
				if slices.ContainsFunc(parentEntries, func(field string) bool { return strings.HasPrefix(field, name+"=") }) {
					t.Errorf("parent still has captured name %s", name)
				}
			}
			assertNoEnvironmentValues(t, strings.Join(probe.Own, "\x00"), captured)
			for _, entry := range probe.Own {
				if strings.HasPrefix(entry, secretenv.Marker+"=") || strings.HasPrefix(entry, "METRONOME_GITHUB_APP_") {
					t.Error("registered intake inherited marker or an App setting")
				}
			}
			if app {
				assertNoEnvironmentValues(t, strings.Join(probe.Own, "\x00"), github)
				for _, name := range secretenv.GitHubNames() {
					if limit && (name == "GH_TOKEN" || name == "GH_ENTERPRISE_TOKEN") {
						if !slices.Contains(probe.Own, name+"=example-installation-token") {
							t.Error("ownerless limit-mode intake did not receive the installation token")
						}
						continue
					}
					if slices.ContainsFunc(probe.Own, func(entry string) bool { return strings.HasPrefix(entry, name+"=") }) {
						t.Errorf("ownerless %s child received unexpected %s setting", mode, name)
					}
				}
				if !limit && appRequests.Load() != 0 {
					t.Error("ownerless discovery-mode intake requested an installation token")
				}
			} else {
				for _, entry := range github {
					if !slices.Contains(probe.Own, entry) {
						t.Error("registered intake did not receive an ambient GitHub token")
					}
				}
			}
			if !app {
				checkServeSecretLoops(t, child, client, feed.URL, headers, &authLock, captured, github, notifyPath, runnerPath)
			}
			child.stop(t, app)
			if !app {
				notes := child.notes.String()
				if strings.Contains(notes, fixtureHTTPBearer) || strings.Contains(notes, fixtureMatchingBearer) {
					t.Error("registered intake stderr exposed a configured HTTP bearer")
				}
				if !strings.Contains(notes, fixtureStderrDiagnostic+"[redacted] and [redacted]") {
					t.Error("registered intake stderr did not preserve the redacted diagnostic")
				}
			}
		})
	}
	t.Run("startup validation", func(t *testing.T) { checkServeStartupValidation(t, bin, appEnv) })
	t.Run("member identity", func(t *testing.T) { checkServeMemberIdentity(t, bin) })
	t.Run("secret file integration", func(t *testing.T) { checkServeSecretFileIntegration(t, bin) })
	t.Run("board session key", func(t *testing.T) { checkServeBoardSessionKey(t, bin) })
	t.Run("representative payload", func(t *testing.T) { checkServePayloadSize(t, bin, appEnv) })
	t.Run("receiver", func(t *testing.T) { checkServeReceiver(t, bin) })
}

func checkServeMemberIdentity(t *testing.T, bin string) {
	t.Helper()
	const name = "EXAMPLE_VALUE"
	for _, test := range []struct{ kind, value, profile string }{
		{"HTTP", "opaque-connector-fixture-8719", `"kind":"http","token_envs":["EXAMPLE_VALUE"],"allowed_prefixes":["https://example.com/"]`},
		{"Notion", "zQ9v", `"kind":"notion","token_env":"EXAMPLE_VALUE","databases":["00000000000000000000000000000001"]`},
	} {
		t.Run(test.kind, func(t *testing.T) {
			dir := t.TempDir()
			config, db := filepath.Join(dir, "instance.json"), filepath.Join(dir, "test.db")
			data := fmt.Sprintf(`{"version":1,"workstreams":[{"name":"default","members":[%q]}],"connectors":[{"name":"example",%s}]}`, test.value, test.profile)
			if err := os.WriteFile(config, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(bin, "serve", "--config="+config, "--db="+db, "--addr=127.0.0.1:0")
			cmd.Env = append(serveTestEnv(dir), name+"="+test.value)
			child := startSecretsProcess(t, cmd)
			err, ok := child.wait(t).(*exec.ExitError)
			notes := child.notes.String()
			if !ok || err.ExitCode() != 2 || child.out.String() != "" ||
				!strings.Contains(notes, "members: invalid member identity") || strings.Contains(notes, test.value) {
				t.Fatal("serve did not reject the captured credential with a safe diagnostic")
			}
			if _, err := os.Stat(db); !os.IsNotExist(err) {
				t.Fatal("serve opened the store before validating members", err)
			}
		})
	}
}

func checkServeSecretFileIntegration(t *testing.T, bin string) {
	t.Helper()
	const direct = "example-direct-value"
	const bearer = "example-file-bearer"
	for _, test := range []struct {
		name       string
		env, flags []string
		want       string
	}{
		{"files-only GitHub", []string{"GH_TOKEN=" + direct}, []string{"--secret-files-only"}, "--secret-files-only refuses environment variable GH_TOKEN"},
		{"files-only connector", []string{"EXAMPLE_FEED=" + direct}, []string{"--secret-files-only"}, "--secret-files-only refuses environment variable EXAMPLE_FEED"},
		{"files-only Slack", []string{"METRONOME_SLACK_BOT_TOKEN=" + direct}, []string{"--secret-files-only"}, "--secret-files-only refuses environment variable METRONOME_SLACK_BOT_TOKEN"},
		{"files-only Slack app", []string{"METRONOME_SLACK_APP_TOKEN=" + direct}, []string{"--secret-files-only"}, "--secret-files-only refuses environment variable METRONOME_SLACK_APP_TOKEN"},
		{"double delivery", []string{"EXAMPLE_FEED=" + direct, "GH_TOKEN=" + direct}, []string{"--secret-file=EXAMPLE_FEED"}, "EXAMPLE_FEED is also set directly"},
		{"empty double delivery", []string{"EXAMPLE_FEED=", "GH_TOKEN=" + direct}, []string{"--secret-file=EXAMPLE_FEED"}, "EXAMPLE_FEED is also set directly"},
		{"config error before files-only refusal", []string{"GH_TOKEN=" + direct}, []string{"--secret-files-only"}, "unknown field"},
		{"declaration error before config error", []string{"GH_TOKEN=" + direct}, []string{"--secret-file=GH_TOKEN"}, "GH_TOKEN is also set directly"},
		{"App error before config error", []string{"GH_TOKEN=" + direct, "METRONOME_GITHUB_APP_ID=invalid id"}, nil, "METRONOME_GITHUB_APP_ID must be nonempty and contain no whitespace"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			config, probe := filepath.Join(dir, "instance.json"), filepath.Join(dir, "unexpected-child")
			body := fmt.Sprintf(`{"version":1,"actor":"owner","connectors":[{"name":"feed","kind":"http","allowed_prefixes":["https://example.com/"],"token_envs":["EXAMPLE_FEED"]}],"workstreams":[{"name":"default","intake":{"every":"1h","command":["/usr/bin/touch",%q]}}]}`, probe)
			if strings.Contains(test.name, "config error") {
				body = `{"version":1,"invalid_field":true}`
			}
			if err := os.WriteFile(config, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(bin, append([]string{"serve", "--config=" + config, "--db=:memory:", "--addr=127.0.0.1:0"}, test.flags...)...)
			cmd.Env = append(serveTestEnv(dir), test.env...)
			child := startSecretsProcess(t, cmd)
			if err, ok := child.wait(t).(*exec.ExitError); !ok || err.ExitCode() != 2 || child.out.String() != "" ||
				!strings.Contains(child.notes.String(), test.want) || strings.Contains(child.notes.String(), direct) {
				t.Fatalf("unexpected secret-file refusal: %v, %q", err, &child.notes)
			}
			if _, err := os.Stat(probe); !os.IsNotExist(err) {
				t.Fatal("secret-file refusal started a child")
			}
		})
	}
	t.Run("mixed SQLite and HTTP files", func(t *testing.T) {
		dir := t.TempDir()
		var requests atomic.Int32
		feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+bearer {
				t.Error("stored HTTP child did not receive file bearer")
			}
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"items":[]}`)
		}))
		defer feed.Close()
		config, probe := filepath.Join(dir, "instance.json"), filepath.Join(dir, "probe")
		db, dbFile, bearerFile := filepath.Join(dir, "example.db"), filepath.Join(dir, "db-file"), filepath.Join(dir, "bearer-fifo")
		probeArgs, err := json.Marshal(probeCommand("intake", probe))
		if err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"version":1,"actor":"owner","commands":[{"name":"probe","kind":"intake","command":%s}],"connectors":[{"name":"feed","kind":"http","allowed_prefixes":[%q],"token_envs":["EXAMPLE_FEED"]}],"workstreams":[{"name":"default","owners":["owner"]}]}`, probeArgs, feed.URL+"/")
		for path, data := range map[string]string{config: body, dbFile: "file:" + db} {
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := unix.Mkfifo(bearerFile, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "serve", "--config="+config, "--addr=127.0.0.1:0", "--db-env=METRONOME_DB", "--secret-file=METRONOME_DB", "--secret-file=EXAMPLE_FEED")
		cmd.Env = append(serveTestEnv(dir), "GH_TOKEN="+direct, "METRONOME_DB_FILE="+dbFile, "EXAMPLE_FEED_FILE="+bearerFile)
		child := startSecretsProcess(t, cmd)
		var fd int
		child.until(t, "secret file FIFO", func(context.Context) bool {
			fd, err = unix.Open(bearerFile, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			return err == nil
		})
		written, err := unix.Write(fd, []byte(bearer))
		_ = unix.Close(fd)
		if err != nil || written != len(bearer) {
			t.Fatal("could not write bearer fixture", err)
		}
		client := child.ready(t)
		if info, err := os.Stat(db); err != nil || info.Size() == 0 {
			t.Fatal("file-delivered database URL was not used", err)
		}
		const sources = "/v1/workstreams/default/sources"
		postServeFixture(t, client, sources, flow.SourceSpec{Name: "registered", Command: "probe", Every: "1h"})
		postServeFixture(t, client, sources, flow.SourceSpec{Name: "http", Command: "feed", Every: "1h", Params: map[string]string{"url": feed.URL + "/items", "token_env": "EXAMPLE_FEED"}})
		child.until(t, "file bearer request", func(context.Context) bool { return requests.Load() > 0 })
		got := child.probe(t, probe)
		if got.ParentPID != cmd.Process.Pid || !strings.Contains(got.Parent, secretenv.Marker+"=") || !slices.Contains(got.Own, "GH_TOKEN="+direct) {
			t.Fatal("mixed start did not retain PID and deliver ambient GitHub token")
		}
		assertNoEnvironmentValues(t, got.Parent, []string{"GH_TOKEN=" + direct, "EXAMPLE_FEED=" + bearer, "METRONOME_DB=file:" + db})
		for _, entry := range got.Own {
			name, _, _ := strings.Cut(entry, "=")
			if slices.Contains([]string{"METRONOME_DB", "METRONOME_DB_FILE", "EXAMPLE_FEED", "EXAMPLE_FEED_FILE", secretenv.Marker}, name) {
				t.Errorf("unrelated child inherited %s", name)
			}
		}
		child.stop(t, false)
	})
	t.Run("file limit applies only to mixed starts", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "large-file")
		if err := os.WriteFile(path, []byte(strings.Repeat("x", secretenv.Limit+1)), 0600); err != nil {
			t.Fatal(err)
		}
		args := []string{"serve", "--addr=127.0.0.1:0", "--db=:memory:", "--secret-file=EXAMPLE_DATA"}
		cmd := exec.Command(bin, append(slices.Clone(args), "--secret-files-only")...)
		cmd.Env = append(serveTestEnv(dir), "EXAMPLE_DATA_FILE="+path)
		child := startSecretsProcess(t, cmd)
		child.ready(t)
		child.stop(t, false)
		cmd = exec.Command(bin, args...)
		cmd.Env = append(serveTestEnv(dir), "EXAMPLE_DATA_FILE="+path, "GH_TOKEN="+direct)
		child = startSecretsProcess(t, cmd)
		if err, ok := child.wait(t).(*exec.ExitError); !ok || err.ExitCode() != 1 || child.out.String() != "" ||
			!strings.Contains(child.notes.String(), "(limit 65536 bytes)") || strings.Contains(child.notes.String(), direct) {
			t.Fatalf("unexpected mixed size failure: %v, %q", err, &child.notes)
		}
	})
}

// checkServeBoardSessionKey starts the compiled binary with the board session key delivered each
// supported way and checks the key and its file path never survive in the serve process or reach a child.
func checkServeBoardSessionKey(t *testing.T, bin string) {
	t.Helper()
	for _, test := range []struct {
		name string
		env  func(keyFile string) []string
		flag []string
	}{
		{"direct variable", func(string) []string { return []string{"METRONOME_BOARD_SESSION_KEY=" + boardProcessKey} }, nil},
		{"native file", func(keyFile string) []string { return []string{"METRONOME_BOARD_SESSION_KEY_FILE=" + keyFile} }, nil},
		{"secret file", func(keyFile string) []string { return []string{"METRONOME_BOARD_SESSION_KEY_FILE=" + keyFile} },
			[]string{"--secret-files-only", "--secret-file=METRONOME_BOARD_SESSION_KEY"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			config, probePath := filepath.Join(dir, "instance.json"), filepath.Join(dir, "intake.json")
			probeArgs, err := json.Marshal(probeCommand("intake", probePath))
			if err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"version":1,"actor":"owner","commands":[{"name":"probe","kind":"intake","command":%s}],"workstreams":[{"name":"default","owners":["owner"]}]}`, probeArgs)
			if err := os.WriteFile(config, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			keyFile := boardKeyFile(t, boardProcessKey)
			cmd := exec.Command(bin, append([]string{"serve", "--config=" + config, "--db=:memory:", "--addr=127.0.0.1:0", "--tick=1h"}, test.flag...)...)
			cmd.Dir, cmd.Env = dir, append(serveTestEnv(dir), test.env(keyFile)...)
			child := startSecretsProcess(t, cmd)
			client := child.ready(t)
			postServeFixture(t, client, "/v1/workstreams/default/sources", flow.SourceSpec{Name: "registered", Command: "probe", Every: "1h"})
			probe := child.probe(t, probePath)
			if probe.ParentPID != cmd.Process.Pid || !strings.Contains(probe.Parent, testControl) || !strings.Contains(probe.Parent, secretenv.Marker+"=") {
				t.Fatal("initial environment does not belong to the scrubbed original PID")
			}
			for label, environ := range map[string]string{"serve process": probe.Parent, "intake child": strings.Join(probe.Own, "\x00")} {
				// Match NAME= assignments: on macOS the serve environment is read with ps, which also prints arguments.
				for _, name := range []string{"METRONOME_BOARD_SESSION_KEY=", "METRONOME_BOARD_SESSION_KEY_FILE="} {
					if strings.Contains(environ, name) {
						t.Errorf("%s environment still sets %s", label, strings.TrimSuffix(name, "="))
					}
				}
				for _, secret := range []string{boardProcessKey, keyFile} {
					if strings.Contains(environ, secret) {
						t.Errorf("%s environment holds the board session key or its path", label)
					}
				}
			}
			if !slices.ContainsFunc(probe.Own, func(entry string) bool { return entry == testControl }) {
				t.Error("unrelated variable did not reach the intake child")
			}
			child.stop(t, false)
			if strings.Contains(child.out.String()+child.notes.String(), boardProcessKey) {
				t.Error("serve output contains the board session key")
			}
		})
	}
}

func checkServeSecretLoops(t *testing.T, child *secretsProcess, client api.Client, feed string, headers map[string]string, lock *sync.Mutex, captured, github []string, notifyPath, runnerPath string) {
	t.Helper()
	for name, token := range map[string]string{"valid": "EXAMPLE_FEED", "short": "EXAMPLE_SHORT", "missing": "EXAMPLE_MISSING"} {
		postServeFixture(t, client, "/v1/workstreams/default/sources", flow.SourceSpec{
			Name: name, Command: "feeds", Every: "1h", Params: map[string]string{"url": feed + "/" + name, "token_env": token},
		})
	}
	items := map[string]string{}
	child.until(t, "HTTP loop results and registered intake", func(ctx context.Context) bool {
		var board api.Board
		if client.Get(ctx, "/v1/board", &board) != nil {
			return false
		}
		for _, item := range board.Items {
			items[item.Ref] = item.ID
		}
		var short, missing bool
		for _, loop := range board.Loops {
			if strings.Contains(loop.LastError, "~Q~") {
				t.Fatal("loop health exposed short HTTP bearer")
			}
			short = short || (strings.HasSuffix(loop.Name, "/short") && strings.Contains(loop.LastError, "source output contains the configured bearer token"))
			missing = missing || (strings.HasSuffix(loop.Name, "/missing") && strings.Contains(loop.LastError, "HTTP bearer environment variable is empty or unset"))
		}
		return items["EXAMPLE-1"] != "" && items["EXAMPLE-2"] != "" && items["HTTP-1"] != "" && short && missing
	})
	lock.Lock()
	valid, short := headers["/valid"], headers["/short"]
	_, requestedMissing := headers["/missing"]
	lock.Unlock()
	if valid != "Bearer "+fixtureHTTPBearer || short != "Bearer ~Q~" || requestedMissing {
		t.Fatal("HTTP children did not use exactly their configured bearer")
	}
	postServeFixture(t, client, "/v1/flags", api.FlagRequest{Ask: "answer", Question: "Example?", Subject: flow.Subject{Kind: flow.SubjectItem, ID: items["EXAMPLE-2"]}})
	notify := child.probe(t, notifyPath)
	assertNoEnvironmentValues(t, strings.Join(notify.Own, "\x00"), append(slices.Clone(captured), github...))
	for _, entry := range notify.Own {
		for _, name := range secretenv.GitHubNames() {
			if strings.HasPrefix(entry, name+"=") {
				t.Error("notify inherited a GitHub token")
			}
		}
	}
	item := items["EXAMPLE-1"]
	postServeFixture(t, client, "/v1/plan/start", api.PlanStartRequest{Workstream: "default", ItemID: item})
	planner := client
	planner.Actor = "planner"
	postServeFixture(t, planner, "/v1/items/"+item+"/plan/propose", api.ProposeRequest{Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}})
	postServeFixture(t, client, "/v1/items/"+item+"/plan/approve", api.ApproveRequest{})
	dispatcher := flow.DefaultDispatcherSpec()
	dispatcher.Name, dispatcher.Command, dispatcher.Runner = "probe", "worker", "worker"
	postServeFixture(t, client, "/v1/workstreams/default/dispatchers", dispatcher)
	runner := child.probe(t, runnerPath)
	assertNoEnvironmentValues(t, strings.Join(runner.Own, "\x00"), captured)
	for _, entry := range github {
		if !slices.Contains(runner.Own, entry) {
			t.Error("runner did not receive ambient GitHub token")
		}
	}
}

func checkServeStartupValidation(t *testing.T, bin string, appEnv []string) {
	t.Helper()
	dir := t.TempDir()
	ado := fmt.Sprintf(`{"version":1,"connectors":[{"name":"ado","kind":"ado","instance":"example","org":"https://example.com/acme","projects":["project"],"assignee":"owner","wiql":{"example":%q}}]}`, filepath.Join(dir, "missing.wiql"))
	github := `{"version":1,"connectors":[{"name":"github","kind":"github","instance":"example","repos":["acme/app"],"projects":["acme/1"]}]}`
	for _, test := range []struct {
		name, config, want string
		app, veto          bool
	}{
		{"missing WIQL", ado, "WIQL entry must reference a readable nonempty file", false, false},
		{"WIQL before DB veto", ado, "WIQL entry must reference a readable nonempty file", false, true},
		{"App profile before DB veto", github, "GitHub App publishing requires assignee", true, true},
		{"App requires assignee", github, "GitHub App publishing requires assignee", true, false},
		{"no App permits projects", github, "", false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "instance.json")
			if err := os.WriteFile(configPath, []byte(test.config), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"serve", "--config=" + configPath, "--addr=127.0.0.1:0"}
			if test.veto {
				args = append(args, "--db-env=PATH")
			} else {
				args = append(args, "--db=:memory:")
			}
			cmd := exec.Command(bin, args...)
			cmd.Env = append(serveTestEnv(dir), "GH_TOKEN=example-validation-credential")
			if test.app {
				cmd.Env = append(cmd.Env, appEnv...)
			}
			child := startSecretsProcess(t, cmd)
			if test.want == "" {
				child.ready(t)
				child.stop(t, test.app)
			} else if err, ok := child.wait(t).(*exec.ExitError); !ok || err.ExitCode() != 2 ||
				!strings.Contains(child.notes.String(), test.want) || child.out.String() != "" {
				t.Fatalf("unexpected validation result: %v\n%s\n%s", err, &child.out, &child.notes)
			}
		})
	}
}

func fixtureSnapshot(config []byte, dbEnv string, env []string) secretenv.Snapshot {
	snapshot := secretenv.Snapshot{ConfigPresent: config != nil, Config: config, Entries: map[string]secretenv.Entry{}}
	for _, name := range secretenv.Names(dbEnv, config) {
		snapshot.Entries[name] = secretenv.Entry{}
	}
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		if _, ok := snapshot.Entries[name]; ok {
			snapshot.Entries[name] = secretenv.Entry{Value: value, Set: true}
		}
	}
	return snapshot
}

func checkServePayloadSize(t *testing.T, bin string, appEnv []string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "instance.json")
	env := append(serveTestEnv(dir), appEnv...)
	env = append(env, "METRONOME_TEST_DB=file:"+filepath.Join(dir, "large.db"))
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "EXAMPLE_HTTP_ONE", "EXAMPLE_HTTP_TWO"} {
		env = append(env, name+"=example-credential-"+name+strings.Repeat("+", 512))
	}
	cfg := instance.Config{Version: 1, Actor: "owner"}
	for index := range 110 {
		cfg.Connectors = append(cfg.Connectors, instance.Connector{Name: fmt.Sprintf("example-%d", index), Kind: "http",
			AllowedPrefixes: []string{fmt.Sprintf("https://example.com/%s/%d/", strings.Repeat("path", 32), index)}, TokenEnvs: []string{"EXAMPLE_HTTP_ONE", "EXAMPLE_HTTP_TWO"}})
	}
	config, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{bin, "serve", "--config=" + path, "--db-env=METRONOME_TEST_DB", "--addr=127.0.0.1:0"}
	payload := secretenv.Payload{Build: secretsTestBuild, Argv: secretenv.ArgvDigest(args), Snapshot: fixtureSnapshot(config, "METRONOME_TEST_DB", env)}
	wire, err := secretenv.Encode(payload)
	if err != nil {
		t.Fatal(err)
	}
	const representative = 48 * 1024
	if len(wire) > representative {
		t.Fatalf("representative fixture exceeds target size: %d", len(wire))
	}
	config = append(config, strings.Repeat(" ", representative-len(wire))...)
	if err := os.WriteFile(path, config, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = env
	child := startSecretsProcess(t, cmd)
	child.ready(t)
	child.stop(t, true)
	t.Logf("%s accepted %d bytes, %d bytes below the aggregate limit", runtime.GOOS, representative, secretenv.Limit-representative)

	const over = secretenv.Limit + 1
	config = append(config, strings.Repeat(" ", over-representative)...)
	if err := os.WriteFile(path, config, 0600); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command(args[0], args[1:]...)
	cmd.Env = env
	child = startSecretsProcess(t, cmd)
	if err, ok := child.wait(t).(*exec.ExitError); !ok || err.ExitCode() != 1 || child.out.String() != "" ||
		child.notes.String() != fmt.Sprintf("metronome serve: startup secret handoff is %d bytes (limit %d bytes)\n", over, secretenv.Limit) {
		t.Fatalf("unexpected oversized handoff result: %v, %q", err, &child.notes)
	}
	config = append(config, strings.Repeat(" ", over-len(config))...)
	if err := os.WriteFile(path, config, 0600); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command(bin, "serve", "--config="+path, "--db=:memory:", "--addr=127.0.0.1:0")
	cmd.Env = serveTestEnv(dir)
	child = startSecretsProcess(t, cmd)
	child.ready(t)
	child.stop(t, false)
}

func checkServeReceiver(t *testing.T, bin string) {
	t.Helper()
	for _, fault := range []string{"valid", "malformed marker", "empty marker", "noncanonical marker", "stderr fd", "not a FIFO", "writer open", "over limit", "bad magic", "bad version", "trailing data", "nonce", "build", "argv", "extra unset name", "missing unset name", "residual", "empty residual", "extra file", "missing file", "captured direct and file", "ambient direct and file", "non-serve"} {
		t.Run(fault, func(t *testing.T) {
			dir := t.TempDir()
			const secret = "example-receiver-sentinel"
			configPath, probePath := filepath.Join(dir, "never-read.json"), filepath.Join(dir, "probe.json")
			cfg := instance.Config{Version: 1, Actor: "owner",
				Workstreams: []instance.Workstream{{Name: "default", Owners: []string{"owner"}}},
				Commands:    []instance.RegisteredCommand{{Name: "probe", Kind: "intake", Command: probeCommand("intake", probePath)}},
			}
			config, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{bin, "--as=owner", "serve", "--addr=127.0.0.1:0", "--config=" + configPath, "--db-env=METRONOME_TEST_DB"}
			if fault == "non-serve" {
				args = []string{bin, "version", "--json"}
			} else if fault == "missing file" || fault == "ambient direct and file" {
				args = append(args, "--secret-file=EXAMPLE_COPY")
			} else if fault == "captured direct and file" {
				args = append(args, "--secret-file=GH_TOKEN")
			}
			payload := secretenv.Payload{Build: secretsTestBuild, Nonce: [16]byte{0xab}, Argv: secretenv.ArgvDigest(args),
				Snapshot: fixtureSnapshot(config, "METRONOME_TEST_DB", []string{"METRONOME_TEST_DB=:memory:", "GH_TOKEN=" + secret})}
			marker := "3:" + hex.EncodeToString(payload.Nonce[:])
			switch fault {
			case "malformed marker":
				marker = secret
			case "empty marker":
				marker = ""
			case "noncanonical marker":
				marker = strings.ToUpper(marker)
			case "stderr fd":
				marker = "2:" + hex.EncodeToString(payload.Nonce[:])
			case "nonce":
				payload.Nonce[0]++
			case "build":
				payload.Build.Modified = new(true)
			case "argv":
				payload.Argv = secretenv.ArgvDigest(append(slices.Clone(args), "--tick=1h"))
			case "extra unset name":
				payload.Entries["EXAMPLE_EXTRA"] = secretenv.Entry{}
			case "missing unset name":
				delete(payload.Entries, "GITHUB_TOKEN")
			case "extra file", "ambient direct and file":
				payload.Files = map[string]string{"EXAMPLE_COPY": secret}
			case "captured direct and file":
				payload.Entries["GH_TOKEN"] = secretenv.Entry{Set: true}
				payload.Files = map[string]string{"GH_TOKEN": secret}
			}
			wire, err := secretenv.Encode(payload)
			if err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "over limit":
				wire = append(wire, make([]byte, secretenv.Limit+1-len(wire))...)
			case "bad magic":
				wire[0]++
			case "bad version":
				wire[4]++
			case "trailing data":
				wire = append(wire, 0)
			}
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Env = append(serveTestEnv(dir), secretenv.Marker+"="+marker)
			if fault == "residual" {
				cmd.Env = append(cmd.Env, "GH_TOKEN="+secret)
			} else if fault == "empty residual" {
				cmd.Env = append(cmd.Env, "GH_TOKEN=")
			} else if fault == "ambient direct and file" {
				cmd.Env = append(cmd.Env, "EXAMPLE_COPY=")
			}
			if fault == "not a FIFO" {
				file, err := os.CreateTemp(dir, "not-fifo")
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				cmd.ExtraFiles = []*os.File{file}
			} else {
				reader, writer, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				defer writer.Close()
				cmd.ExtraFiles = []*os.File{reader}
				prefill := len(wire)
				if fault == "over limit" {
					prefill = oversizedReceiverPrefill(t, writer, len(wire))
				}
				if _, err := writer.Write(wire[:prefill]); err != nil {
					t.Fatal(err)
				}
				if prefill == len(wire) && fault != "writer open" {
					_ = writer.Close()
				} else if fault == "over limit" {
					t.Log("pipe cannot hold 65,537 bytes; checking rejection of an incomplete transfer and covering the size boundary in TestReadBounded")
				}
			}
			child := startSecretsProcess(t, cmd)
			_ = cmd.ExtraFiles[0].Close()
			if fault == "valid" {
				client := child.ready(t)
				postServeFixture(t, client, "/v1/workstreams/default/sources", flow.SourceSpec{Name: "registered", Command: "probe", Every: "1h"})
				probe := child.probe(t, probePath)
				if probe.ParentPID != cmd.Process.Pid || !slices.Contains(probe.Own, "GH_TOKEN="+secret) || strings.Contains(probe.Parent, secret) {
					t.Fatal("valid transfer did not deliver the credential to the probe only")
				}
				child.stop(t, false)
				return
			}
			if err, ok := child.wait(t).(*exec.ExitError); !ok || err.ExitCode() != 1 || child.out.String() != "" ||
				child.notes.String() != "metronome: invalid startup secret handoff\n" {
				t.Fatalf("unexpected receiver failure: %v\n%s\n%s", err, &child.out, &child.notes)
			}
			if _, err := os.Stat(probePath); !os.IsNotExist(err) {
				t.Fatal("receiving image started a child")
			}
		})
	}
}
