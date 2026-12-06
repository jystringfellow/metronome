package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func writeBrowserLauncher(t *testing.T, path, script string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
}

func browserResult(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := os.ReadFile(path)
		if err == nil {
			return string(got)
		}
		if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBrowserOpenerArgumentsAndEnvironment(t *testing.T) {
	for _, test := range []struct{ goos, name string }{{"darwin", "open"}, {"linux", "xdg-open"}} {
		t.Run(test.goos, func(t *testing.T) {
			dir := t.TempDir()
			result := filepath.Join(dir, "result")
			t.Setenv("PATH", dir)
			t.Setenv("METRONOME_SLACK_BOT_TOKEN", "slack-token-sentinel")
			t.Setenv("METRONOME_SLACK_APP_TOKEN", "slack-app-sentinel")
			script := `printf '%s\n' "${0##*/}" "$#" "$@" "${METRONOME_TOKEN-unset}:${METRONOME_RUN_TOKEN-unset}:${METRONOME_SLACK_BOT_TOKEN-unset}:${METRONOME_SLACK_APP_TOKEN-unset}:${METRONOME_CREDENTIALS-}" "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" > "$RESULT.tmp"
echo LAUNCHER-OUTPUT
echo LAUNCHER-OUTPUT >&2
/bin/mv "$RESULT.tmp" "$RESULT"
exit 3
`
			for _, name := range []string{"open", "xdg-open"} {
				writeBrowserLauncher(t, filepath.Join(dir, name), script)
			}
			opener := browserOpener(test.goos, func() []string {
				return []string{"RESULT=" + result, "DISPLAY=:0", "METRONOME_TOKEN=secret-a", "METRONOME_RUN_TOKEN=secret-b", "METRONOME_GITHUB_APP_PRIVATE_KEY=secret-c", "METRONOME_CREDENTIALS=example", "METRONOME_SLACK_BOT_TOKEN=" + os.Getenv("METRONOME_SLACK_BOT_TOKEN"), "METRONOME_SLACK_APP_TOKEN=" + os.Getenv("METRONOME_SLACK_APP_TOKEN")}
			})
			target := `https://issuer.example.com/device?a=1&b=c%20d;e$f'g"h|i`
			if err := opener(target); err != nil {
				t.Fatalf("a non-zero launcher exit must not affect launch: %v", err)
			}
			want := test.name + "\n1\n" + target + "\nunset:unset:unset:unset:none\nunset\n"
			if got := browserResult(t, result); got != want {
				t.Fatal("launcher received the wrong command, URL argument, or environment")
			}
		})
	}
}

func TestBrowserOpenerUnavailable(t *testing.T) {
	for _, goos := range []string{"windows", "freebsd"} {
		if _, supported := browserCommand(goos); supported {
			t.Fatalf("%s unexpectedly has a launcher", goos)
		}
		if err := browserOpener(goos, func() []string {
			t.Fatal("unsupported OS attempted to prepare a launch")
			return nil
		})("https://issuer.example.com/device"); err == nil {
			t.Fatalf("%s launch did not return an error", goos)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if err := browserOpener("linux", func() []string { return []string{"WAYLAND_DISPLAY=wayland-0"} })("https://issuer.example.com/device"); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("missing launcher error = %v, want %v", err, exec.ErrNotFound)
	}
}

func TestBrowserOpenerDoesNotWait(t *testing.T) {
	dir := t.TempDir()
	result := filepath.Join(dir, "result")
	t.Setenv("PATH", dir)
	writeBrowserLauncher(t, filepath.Join(dir, "xdg-open"), `attempt=0
while [ ! -f "$SOURCE" ]; do
  [ "$attempt" -lt 500 ] || exit 4
  attempt=$((attempt + 1))
  /bin/sleep 0.01
done
/bin/mv "$SOURCE" "$RESULT"
`)
	source := filepath.Join(dir, "done")
	opener := browserOpener("linux", func() []string { return []string{"DISPLAY=:0", "SOURCE=" + source, "RESULT=" + result} })
	done := make(chan error, 1)
	release := sync.OnceValue(func() error { return os.WriteFile(source, nil, 0o600) })
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	})
	go func() { done <- opener("https://issuer.example.com/device") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("launcher delayed polling while the gate was held")
	}
	if _, err := os.Stat(result); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("launcher completed before gate release: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	browserResult(t, result)
}

func TestBrowserOpenerSkipsLinuxWithoutDisplay(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "launched")
	t.Setenv("PATH", dir)
	writeBrowserLauncher(t, filepath.Join(dir, "xdg-open"), "touch \""+marker+"\"\n")
	for _, env := range [][]string{nil, {"DISPLAY=", "WAYLAND_DISPLAY="}} {
		if err := browserOpener("linux", func() []string { return env })("https://issuer.example.com/device"); err == nil {
			t.Fatalf("launch without a display (%q) did not return an error", env)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("launcher ran without a graphical display")
	}
}

func TestOpensInBrowser(t *testing.T) {
	for _, test := range []struct {
		uri, issuer string
		want        bool
	}{
		{"https://issuer.example.com/device", "https://issuer.example.com", true},
		{"http://127.0.0.1:8080/device", "http://127.0.0.1:8080", true},
		{"http://127.0.0.1:8080/admin/reset", "https://issuer.example.com", false},
		{"http://localhost/device", "https://issuer.example.com", false},
		{"http://issuer.example.com/device", "http://127.0.0.1:8080", false},
		{"javascript:alert(1)", "https://issuer.example.com", false},
	} {
		if got := opensInBrowser(test.uri, test.issuer); got != test.want {
			t.Errorf("opensInBrowser(%q, %q) = %v, want %v", test.uri, test.issuer, got, test.want)
		}
	}
}
