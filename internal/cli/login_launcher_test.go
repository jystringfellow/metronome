package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
)

func TestLoginBrowserLaunchBoundary(t *testing.T) {
	for _, mode := range []string{"unsupported OS", "headless Linux", "missing launcher", "unsafe URL", "async exit"} {
		t.Run(mode, func(t *testing.T) { testLoginLauncher(t, mode) })
	}
}

func TestLoginBrowserInterrupt(t *testing.T) {
	if os.Getenv("METRONOME_TEST_LOGIN_INTERRUPT") == "1" {
		testLoginLauncher(t, "interrupt")
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLoginBrowserInterrupt$")
	cmd.Env = append(os.Environ(), "METRONOME_TEST_LOGIN_INTERRUPT=1")
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("interrupt subprocess: %v: %s", err, data)
	}
	if strings.Contains(string(data), "launcher-secret") || strings.Contains(string(data), "/authorize?") {
		t.Fatal("subprocess leaked launcher diagnostics or URL")
	}
}

func testLoginLauncher(t *testing.T, mode string) {
	t.Helper()
	issuer := oidctest.New(t)
	cfg := api.AuthConfig{Issuer: issuer.URL, ClientID: "device-cli", CLISignIn: "code", CLICodeClientID: "code-cli", CLIToken: "access_token", Scopes: []string{"openid"}}
	if mode == "unsafe URL" {
		issuer.Discovery = func(m map[string]any) { m["authorization_endpoint"] = issuer.URL + "/authorize?bad=%zz" }
	}
	issuer.Token = func(form url.Values) map[string]any {
		if form.Get("client_id") != "device-cli" {
			t.Error("wrong fallback client")
		}
		return map[string]any{"access_token": "access-sentinel", "expires_in": 3600}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/config" {
			_ = json.NewEncoder(w).Encode(cfg)
		} else {
			fmt.Fprint(w, `{"authenticated":true,"actor":"pat"}`)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	marker := filepath.Join(dir, "exited")
	writeBrowserLauncher(t, filepath.Join(dir, "xdg-open"), `echo launcher-secret
echo launcher-secret >&2
printf done > "$RESULT"
exit 19
`)
	t.Setenv("PATH", dir)
	environ := func() []string { return []string{"DISPLAY=:0", "RESULT=" + marker} }
	opener := browserOpener("linux", environ)
	switch mode {
	case "unsupported OS":
		opener = browserOpener("unsupported", environ)
	case "headless Linux":
		opener = browserOpener("linux", func() []string { return nil })
	case "missing launcher":
		t.Setenv("PATH", t.TempDir())
	}
	launches := 0
	var address, target string
	var out, errOut bytes.Buffer
	deps := Deps{ConfigDir: t.TempDir(), Getenv: func(string) string { return "" }, LoginTimeout: 250 * time.Millisecond, Wait: func(context.Context, time.Duration) error { return nil },
		ListenLoopback: func() (net.Listener, error) {
			l, err := net.Listen("tcp4", "127.0.0.1:0")
			if err == nil {
				address = l.Addr().String()
			}
			return l, err
		},
		OpenBrowser: func(uri string) error {
			launches++
			target = uri
			err := opener(uri)
			if mode == "interrupt" && err == nil {
				browserResult(t, marker)
				process, e := os.FindProcess(os.Getpid())
				if e != nil {
					return e
				}
				return process.Signal(os.Interrupt)
			}
			return err
		},
	}
	if mode == "interrupt" {
		deps.LoginTimeout = 5 * time.Second
	}
	code := RunWithDeps(t.Context(), []string{"login", "--server", server.URL}, &out, &errOut, deps)
	async := mode == "async exit" || mode == "interrupt"
	if async {
		if code != 1 || !strings.Contains(errOut.String(), "Waiting for browser sign-in") || !strings.Contains(errOut.String(), "--no-browser") || strings.Contains(errOut.String(), "Using device sign-in") {
			t.Fatalf("async exit contract: %d %s", code, errOut.String())
		}
		if mode == "async exit" && !strings.Contains(errOut.String(), "sign-in timed out") {
			t.Fatal(errOut.String())
		}
		files, err := filepath.Glob(filepath.Join(deps.ConfigDir, "metronome", "credentials", "*.json"))
		if err != nil || len(files) != 0 {
			t.Fatal("asynchronous launch failure cached credentials")
		}
		if got := browserResult(t, marker); got != "done" {
			t.Fatal("launcher fixture did not run")
		}
	} else if code != 0 || strings.Count(errOut.String(), "Using device sign-in:") != 1 {
		t.Fatalf("synchronous fallback contract: %d %s", code, errOut.String())
	}
	wantLaunch := 1
	if mode == "unsafe URL" {
		wantLaunch = 0
	}
	if launches != wantLaunch {
		t.Fatalf("launcher invoked %d times", launches)
	}
	if strings.Contains(out.String()+errOut.String(), "launcher-secret") || target != "" && strings.Contains(out.String()+errOut.String(), target) {
		t.Fatal("launcher diagnostics/authorization URL exposed")
	}
	if address != "" {
		conn, err := net.DialTimeout("tcp4", address, time.Second)
		if err == nil {
			conn.Close()
			t.Fatal("listener still alive")
		}
	}
}

func TestLoginHelp(t *testing.T) {
	for _, flag := range []string{"--help", "-h", "-help"} {
		t.Run(flag, func(t *testing.T) {
			var out bytes.Buffer
			deps := Deps{OpenBrowser: func(string) error { t.Error("help opened browser"); return nil }, ListenLoopback: func() (net.Listener, error) { t.Error("help bound listener"); return nil, nil }}
			if code := RunWithDeps(t.Context(), []string{"login", flag}, &out, &out, deps); code != 0 || out.String() != loginHelp {
				t.Fatalf("help: %d %s", code, out.String())
			}
			for _, phrase := range []string{"--no-browser", "PKCE S256", "cli_code_client_id", "idp_hint", "five-minute", "nonzero exit", "device authorization"} {
				if !strings.Contains(out.String(), phrase) {
					t.Errorf("missing help: %s", phrase)
				}
			}
		})
	}
}
