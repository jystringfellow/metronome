package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/secretenv"
	"github.com/jystringfellow/metronome/internal/skill"
)

func skillEnvMap(env []string) map[string]string {
	out := map[string]string{}
	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		out[k] = v
	}
	return out
}

func isolateSkillCache(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
}

func useSkillTempAlias(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(base, alias); err != nil {
		t.Skip("symlinks unavailable")
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, alias)
	}
	return alias
}

func TestRunnerSkillCacheFreshReadOnlyAndResume(t *testing.T) {
	isolateSkillCache(t)
	blob, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("reviewed guidance")}, {Path: "scripts/check.sh", Mode: 0100755, Data: []byte("#!/bin/sh\nexit 0\n")}}, skill.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := hydrationConfig(blob)
	pin, err := cfg.ResolveSkill("review", true)
	if err != nil {
		t.Fatal(err)
	}
	var downloads atomic.Int64
	var unavailable atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		if r.Header.Get("Authorization") != "Bearer own-grant" {
			t.Error("not using run grant")
		}
		if unavailable.Load() {
			w.WriteHeader(500)
			return
		}
		_, _ = w.Write(blob.Archive)
	}))
	defer server.Close()
	a := app{cacheDir: t.TempDir(), out: io.Discard, errOut: io.Discard, client: &api.Client{BaseURL: server.URL}}
	b := serverClosureBrief("execute")
	b.Claim.SkillPin = &pin
	b.runToken = "own-grant"
	t.Setenv("METRONOME_SKILL_DIR", "inherited")
	options := runOptions{runner: "runner", remote: true, env: []string{"METRONOME_SKILL_REF=override", "METRONOME_SKILL_DIR=override", "METRONOME_SKILL_ARCHIVE=override"}}
	first, env, cleanup, err := a.prepareRun(t.Context(), b, options)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	values := skillEnvMap(env)
	if values["METRONOME_SKILL_REF"] != flow.SkillRef(pin) || values["METRONOME_SKILL_DIR"] != filepath.Join(first.dir, "skill") {
		t.Fatal(values)
	}
	for _, path := range []string{"", "SKILL.md", "scripts", "scripts/check.sh"} {
		info, err := os.Stat(filepath.Join(values["METRONOME_SKILL_DIR"], path))
		if err != nil || info.Mode().Perm()&0222 != 0 {
			t.Fatal("writable skill", path, err)
		}
	}
	info, err := os.Stat(filepath.Join(values["METRONOME_SKILL_DIR"], "scripts/check.sh"))
	if err != nil || info.Mode().Perm()&0111 == 0 {
		t.Fatal("lost executable permission")
	}
	archive := values["METRONOME_SKILL_ARCHIVE"]
	if !filepath.IsAbs(archive) {
		t.Fatal("archive is not absolute")
	}
	second, secondEnv, secondCleanup, err := a.prepareRun(t.Context(), b, options)
	if err != nil {
		t.Fatal(err)
	}
	secondCleanup()
	if second.dir == first.dir || skillEnvMap(secondEnv)["METRONOME_SKILL_DIR"] == values["METRONOME_SKILL_DIR"] || downloads.Load() != 1 {
		t.Fatal("cache hit shared extraction or downloaded")
	}
	cleanup()
	if _, err := os.Stat(first.dir); !os.IsNotExist(err) {
		t.Fatal("read-only tree leaked", err)
	}
	if _, err := os.Stat(archive); err != nil {
		t.Fatal("cleanup removed cache", err)
	}
	other := hydrationBlob(t, false)
	if err := os.WriteFile(archive, other.Archive, 0600); err != nil {
		t.Fatal(err)
	}
	_, _, thirdCleanup, err := a.prepareRun(t.Context(), b, options)
	if err != nil {
		t.Fatal(err)
	}
	thirdCleanup()
	if downloads.Load() != 2 {
		t.Fatal("corrupt content cache accepted")
	}
	if err := os.WriteFile(archive, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	unavailable.Store(true)
	if _, _, _, err := a.prepareRun(t.Context(), b, options); !errors.Is(err, errSkillDelivery) {
		t.Fatal("corrupt cache with failed recovery accepted", err)
	}
	entries, err := os.ReadDir(filepath.Dir(archive))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatal("failed download published partial cache", entries)
	}
	before := downloads.Load()
	b.resumed = true
	b.runToken = ""
	_, resumedEnv, resumedCleanup, err := a.prepareRun(t.Context(), b, options)
	if err != nil {
		t.Fatal(err)
	}
	resumedCleanup()
	resumed := skillEnvMap(resumedEnv)
	if downloads.Load() != before || resumed["METRONOME_SKILL_REF"] != flow.SkillRef(pin) || resumed["METRONOME_SKILL_DIR"] != "" || resumed["METRONOME_SKILL_ARCHIVE"] != "" {
		t.Fatal("resume attempted delivery or lost provenance", resumed)
	}
	b.Claim.SkillPin = nil
	_, unboundEnv, unboundCleanup, err := a.prepareRun(t.Context(), b, options)
	if err != nil {
		t.Fatal(err)
	}
	unboundCleanup()
	for key := range skillEnvMap(unboundEnv) {
		if strings.HasPrefix(key, "METRONOME_SKILL_") {
			t.Fatal("stale skill environment", key)
		}
	}
}

func TestRunnerSkillKindEnv(t *testing.T) {
	isolateSkillCache(t)
	for _, kind := range []string{"", "skill", "plugin"} {
		t.Run("kind "+kind, func(t *testing.T) {
			blob := pluginHydrationBlob(t, `{"name":"p"}`)
			cfg := hydrationConfig(blob)
			cfg.Skills[0].Kind = kind
			pin, err := cfg.ResolveSkill("review", true)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(blob.Archive) }))
			defer server.Close()
			a := app{cacheDir: t.TempDir(), out: io.Discard, errOut: io.Discard, client: &api.Client{BaseURL: server.URL}}
			b := serverClosureBrief("execute")
			b.Claim.SkillPin, b.runToken = &pin, "own-grant"
			want := "skill"
			if kind == "plugin" {
				want = "plugin"
			}
			t.Setenv("METRONOME_SKILL_KIND", "inherited")
			options := runOptions{runner: "runner", env: []string{"METRONOME_SKILL_KIND=override"}}
			_, env, cleanup, err := a.prepareRun(t.Context(), b, options)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			if got := skillEnvMap(env)["METRONOME_SKILL_KIND"]; got != want {
				t.Fatalf("METRONOME_SKILL_KIND = %q, want %q", got, want)
			}
			// A resumed run is not delivered again but still names its kind.
			b.resumed, b.runToken = true, ""
			_, resumedEnv, resumedCleanup, err := a.prepareRun(t.Context(), b, options)
			if err != nil {
				t.Fatal(err)
			}
			resumedCleanup()
			if got := skillEnvMap(resumedEnv)["METRONOME_SKILL_KIND"]; got != want {
				t.Fatalf("resumed METRONOME_SKILL_KIND = %q, want %q", got, want)
			}
			// An unbound run gets no skill variables, whatever is inherited.
			b.Claim.SkillPin, b.resumed = nil, false
			_, unbound, unboundCleanup, err := a.prepareRun(t.Context(), b, options)
			if err != nil {
				t.Fatal(err)
			}
			unboundCleanup()
			for key := range skillEnvMap(unbound) {
				if strings.HasPrefix(key, "METRONOME_SKILL_") {
					t.Fatal("unbound run received", key)
				}
			}
		})
	}
}

func TestRunnerSkillSymlinkedTempAncestor(t *testing.T) {
	isolateSkillCache(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(target, "untouched")
	if err := os.WriteFile(marker, []byte("outside run"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(target, alias); err != nil {
		t.Skip("symlinks unavailable")
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, alias)
	}
	blob := hydrationBlob(t, false)
	cfg := hydrationConfig(blob)
	pin, err := cfg.ResolveSkill("review", true)
	if err != nil {
		t.Fatal(err)
	}
	var downloads atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		_, _ = w.Write(blob.Archive)
	}))
	defer server.Close()
	a := app{cacheDir: filepath.Join(base, "cache"), out: io.Discard, errOut: io.Discard, client: &api.Client{BaseURL: server.URL}}
	b := serverClosureBrief("execute")
	b.Claim.SkillPin = &pin
	b.runToken = "own-grant"
	files, env, cleanup, err := a.prepareRun(t.Context(), b, runOptions{})
	if err != nil {
		t.Fatal("skill delivery through a platform temporary-directory alias failed", err)
	}
	defer cleanup()
	if filepath.Dir(files.dir) != target {
		t.Fatalf("run root %q is not under canonical temp directory %q", files.dir, target)
	}
	values := skillEnvMap(env)
	data, err := os.ReadFile(filepath.Join(values["METRONOME_SKILL_DIR"], "SKILL.md"))
	if err != nil || string(data) != "guidance" {
		t.Fatal("skill was not delivered", err)
	}
	a.cacheDir = filepath.Join(base, "direct-cache")
	var previous string
	for range 2 {
		direct, err := os.MkdirTemp(alias, "direct-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(direct) })
		directEnv, err := a.prepareSkill(t.Context(), b, runOptions{}, direct)
		if err != nil {
			t.Fatal("direct preparation through a temporary-directory alias failed", err)
		}
		destination := skillEnvMap(directEnv)["METRONOME_SKILL_DIR"]
		resolved, err := filepath.EvalSymlinks(direct)
		if err != nil || destination != filepath.Join(resolved, "skill") || destination == previous {
			t.Fatal("direct preparation did not use a fresh canonical destination", err)
		}
		previous = destination
		data, err := os.ReadFile(filepath.Join(destination, "SKILL.md"))
		if err != nil || string(data) != "guidance" {
			t.Fatal("direct preparation lost skill content", err)
		}
		info, err := os.Stat(destination)
		if err != nil || info.Mode().Perm()&0222 != 0 {
			t.Fatal("direct preparation left a writable skill", err)
		}
		if err := skillTreeMode(destination, false); err != nil {
			t.Fatal(err)
		}
	}
	if downloads.Load() != 2 {
		t.Fatal("expected one download per cache, with a verified direct cache hit", downloads.Load())
	}
	cleanup()
	if _, err := os.Stat(files.dir); !os.IsNotExist(err) {
		t.Fatal("read-only run tree leaked", err)
	}
	data, err = os.ReadFile(marker)
	if err != nil || string(data) != "outside run" {
		t.Fatal("cleanup changed a file outside the run", err)
	}
	info, err := os.Lstat(alias)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("cleanup removed the temporary-directory alias", err)
	}
}

func TestRunnerSkillPlatformCache(t *testing.T) {
	isolateSkillCache(t)
	blob := hydrationBlob(t, false)
	cfg := hydrationConfig(blob)
	pin, err := cfg.ResolveSkill("review", true)
	if err != nil {
		t.Fatal(err)
	}
	var downloads atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		_, _ = w.Write(blob.Archive)
	}))
	defer server.Close()
	a := app{out: io.Discard, errOut: io.Discard, client: &api.Client{BaseURL: server.URL}}
	b := serverClosureBrief("execute")
	b.Claim.SkillPin, b.runToken = &pin, "own-grant"
	root, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		_, env, cleanup, err := a.prepareRun(t.Context(), b, runOptions{remote: true})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		archive := skillEnvMap(env)["METRONOME_SKILL_ARCHIVE"]
		want := filepath.Join(root, "metronome", "skills", strings.TrimPrefix(pin.Digest, "sha256:")+".tar.gz")
		if archive != want {
			t.Fatalf("cache archive %q, want isolated platform path %q", archive, want)
		}
	}
	if downloads.Load() != 1 {
		t.Fatal("platform cache did not reuse verified archive", downloads.Load())
	}
}

func TestRunnerSkillConcurrentCache(t *testing.T) {
	isolateSkillCache(t)
	alias := useSkillTempAlias(t)
	blob := hydrationBlob(t, false)
	cfg := hydrationConfig(blob)
	pin, err := cfg.ResolveSkill("review", true)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(blob.Archive) }))
	defer server.Close()
	a := app{cacheDir: t.TempDir(), client: &api.Client{BaseURL: server.URL}}
	b := serverClosureBrief("execute")
	b.Claim.SkillPin = &pin
	b.runToken = "own-grant"
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		dir, err := os.MkdirTemp(alias, "concurrent-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		wg.Add(1)
		go func() {
			defer wg.Done()
			env, err := a.prepareSkill(t.Context(), b, runOptions{remote: true}, dir)
			if err != nil {
				t.Error(err)
				return
			}
			values := skillEnvMap(env)
			data, err := os.ReadFile(filepath.Join(values["METRONOME_SKILL_DIR"], "SKILL.md"))
			if err != nil || string(data) != "guidance" {
				t.Error("partial cache or extraction", err)
			}
			_ = skillTreeMode(values["METRONOME_SKILL_DIR"], false)
		}()
	}
	wg.Wait()
}

func TestRunnerSkillFailureReleasesBeforeChild(t *testing.T) {
	for _, aliased := range []bool{false, true} {
		t.Run(map[bool]string{false: "platform-temp", true: "symlinked-temp"}[aliased], func(t *testing.T) {
			if aliased {
				useSkillTempAlias(t)
			}
			isolateSkillCache(t)
			blob := hydrationBlob(t, false)
			cfg := hydrationConfig(blob)
			pin, err := cfg.ResolveSkill("review", true)
			if err != nil {
				t.Fatal(err)
			}
			var downloads, releases atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Logf("request method=%s path=%s authenticated=%v", r.Method, r.URL.Path, r.Header.Get("Authorization") != "")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/R1/skill":
					downloads.Add(1)
					if r.Header.Get("Authorization") != "Bearer own-grant" {
						t.Error("download did not use the run grant")
					}
					w.WriteHeader(http.StatusInternalServerError)
				case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/R1/release":
					releases.Add(1)
					if r.Header.Get("Authorization") != "Bearer own-grant" {
						t.Error("release did not use the run grant")
					}
					var req map[string]string
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error("invalid failure release body", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if len(req) != 1 || req["skill_fetch_error"] != "runner skill delivery failed" {
						t.Error("release must contain exactly the sanitized failure reason")
					}
					_, _ = io.WriteString(w, `{"events":[]}`)
				default:
					t.Error("unexpected request", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			a := app{cacheDir: t.TempDir(), out: io.Discard, errOut: io.Discard, client: &api.Client{BaseURL: server.URL}}
			b := serverClosureBrief("execute")
			b.Claim.SkillPin = &pin
			b.runToken = "own-grant"
			marker := filepath.Join(t.TempDir(), "started")
			var result runResult
			err = a.executeClaim(t.Context(), b, runOptions{runner: "runner", args: []string{"sh", "-c", `echo started > "$1"`, "sh", marker}}, &result)
			if !errors.Is(err, errSkillDelivery) || downloads.Load() != 1 || releases.Load() != 1 {
				t.Fatal("expected a failed download and exactly one failure release", err, downloads.Load(), releases.Load())
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("child started")
			}
		})
	}
}

func TestRunnerSkillSourceCredentialAbsentFromChild(t *testing.T) {
	isolateSkillCache(t)
	const name = "EXAMPLE_SOURCE"
	const sentinel = "source-sentinel-value"
	t.Setenv(name, sentinel)
	t.Setenv(name+"_FILE", "/private/source-marker")
	blob := hydrationBlob(t, false)
	cfg := hydrationConfig(blob)
	cfg.SkillSources[0].TokenEnv = name
	data, _ := json.Marshal(cfg)
	pin, err := cfg.ResolveSkill("review", true)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(blob.Archive) }))
	defer server.Close()
	a := app{cacheDir: t.TempDir(), out: io.Discard, errOut: io.Discard, client: &api.Client{BaseURL: server.URL}, startup: &serveStartup{snapshot: secretenv.Snapshot{Config: data, Entries: map[string]secretenv.Entry{name: {Set: true, Value: sentinel}, name + "_FILE": {Set: true, Value: "/private/source-marker"}}}}}
	b := serverClosureBrief("execute")
	b.Claim.SkillPin = &pin
	b.runToken = "own-grant"
	_, env, cleanup, err := a.prepareRun(t.Context(), b, runOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	child := exec.Command("sh", "-ec", `test -z "${EXAMPLE_SOURCE+x}"; test -z "${EXAMPLE_SOURCE_FILE+x}"; test -f "$METRONOME_SKILL_DIR/SKILL.md"; printf '%s' "$METRONOME_SKILL_REF"`)
	child.Env = env
	output, err := child.CombinedOutput()
	if err != nil || strings.Contains(string(output), sentinel) || string(output) != flow.SkillRef(pin) {
		t.Fatal("credential isolation or skill delivery failed", err)
	}
	briefBytes, _ := json.Marshal(b)
	if bytes.Contains(briefBytes, []byte(sentinel)) {
		t.Fatal("credential in brief")
	}
}

func TestRunnerSkillPermissionsSkipSymlinks(t *testing.T) {
	outside := t.TempDir()
	file := filepath.Join(outside, "untouched")
	if err := os.WriteFile(file, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Symlink(file, filepath.Join(root, "link")); err != nil {
		t.Skip("symlinks unavailable")
	}
	if err := skillTreeMode(root, true); err != nil {
		t.Fatal(err)
	}
	if err := skillTreeMode(root, false); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("followed symlink", err)
	}
}

func TestRunnerSkillCacheDiscardPreservesConcurrentPublication(t *testing.T) {
	blob := hydrationBlob(t, false)
	for _, scenario := range []string{"cold miss", "repaired hit", "unchanged corrupt hit"} {
		t.Run(scenario, func(t *testing.T) {
			cache := filepath.Join(t.TempDir(), "archive.tar.gz")
			if scenario != "cold miss" {
				if err := os.WriteFile(cache, []byte("corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var opened os.FileInfo
			f, err := os.Open(cache)
			if scenario == "cold miss" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("expected cold cache miss", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				opened, err = f.Stat()
				if err != nil {
					t.Fatal(err)
				}
			}
			if scenario != "unchanged corrupt hit" {
				staged := filepath.Join(filepath.Dir(cache), "download")
				if err := os.WriteFile(staged, blob.Archive, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(staged, cache); err != nil {
					t.Fatal(err)
				}
			}
			discardSkillCache(cache, opened)
			data, err := os.ReadFile(cache)
			if scenario == "unchanged corrupt hit" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("unchanged corrupt archive was retained", err)
				}
			} else if err != nil || !bytes.Equal(data, blob.Archive) {
				t.Fatal("failed cache check removed another preparation's published archive", err)
			}
		})
	}
}

func TestRunnerSkillSignalDuringDownload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM delivery requires Unix process signals")
	}
	if os.Getenv("METRONOME_TEST_SKILL_SIGNAL") == "1" {
		blob := hydrationBlob(t, false)
		cfg := hydrationConfig(blob)
		pin, err := cfg.ResolveSkill("review", true)
		if err != nil {
			t.Fatal(err)
		}
		b := serverClosureBrief("execute")
		b.Claim.SkillPin = &pin
		b.runToken = "own-grant"
		a := app{cacheDir: os.Getenv("METRONOME_TEST_SKILL_CACHE"), out: os.Stdout, errOut: os.Stderr, client: &api.Client{BaseURL: os.Getenv("METRONOME_TEST_SKILL_URL")}}
		var result runResult
		err = a.executeClaim(context.Background(), b, runOptions{runner: "runner", args: []string{"sh", "-c", `echo started > "$1"`, "sh", os.Getenv("METRONOME_TEST_SKILL_MARKER")}}, &result)
		if err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	isolateSkillCache(t)
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			temp, cache := t.TempDir(), t.TempDir()
			marker := filepath.Join(t.TempDir(), "child-started")
			started := make(chan struct{})
			released := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer own-grant" {
					t.Error("request did not use the run grant")
				}
				switch r.URL.Path {
				case "/v1/runs/R1/skill":
					w.Header().Set("Content-Type", "application/gzip")
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					close(started)
					<-r.Context().Done()
				case "/v1/runs/R1/release":
					var body map[string]string
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					released <- body["skill_fetch_error"]
					_, _ = io.WriteString(w, `{"events":[]}`)
				default:
					t.Error("unexpected request", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunnerSkillSignalDuringDownload$")
			cmd.Env = append(os.Environ(), "METRONOME_TEST_SKILL_SIGNAL=1", "METRONOME_TEST_SKILL_URL="+server.URL, "METRONOME_TEST_SKILL_CACHE="+cache, "METRONOME_TEST_SKILL_MARKER="+marker, "TMPDIR="+temp, "TMP="+temp, "TEMP="+temp)
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			select {
			case <-started:
			case <-time.After(10 * time.Second):
				t.Fatal("skill download did not start")
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			err := cmd.Wait()
			if err == nil || cmd.ProcessState.ExitCode() != 1 {
				t.Fatalf("expected handled cancellation exit 1, got %v: %s", err, &output)
			}
			select {
			case reason := <-released:
				if reason != "runner skill delivery failed" {
					t.Fatal("missing sanitized skill failure release")
				}
			default:
				t.Fatal("SIGTERM left the claim open")
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("child started during canceled skill preparation", err)
			}
			for _, root := range []string{temp, filepath.Join(cache, "metronome", "skills")} {
				entries, err := os.ReadDir(root)
				if err != nil || len(entries) != 0 {
					t.Fatal("cancellation leaked run or download artifacts", root, entries, err)
				}
			}
		})
	}

}
