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

func TestRunnerSkillCacheFreshReadOnlyAndResume(t *testing.T) {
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

func TestRunnerSkillSymlinkedTempAncestor(t *testing.T) {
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(blob.Archive) }))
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

func TestRunnerSkillConcurrentCache(t *testing.T) {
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
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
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
	blob := hydrationBlob(t, false)
	cfg := hydrationConfig(blob)
	pin, err := cfg.ResolveSkill("review", true)
	if err != nil {
		t.Fatal(err)
	}
	releases := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer own-grant" {
			t.Error("wrong credential")
		}
		if r.URL.Path == "/v1/runs/R1/skill" {
			w.WriteHeader(500)
			return
		}
		if r.URL.Path != "/v1/runs/R1/release" {
			t.Error("unexpected request", r.URL.Path)
		}
		var req map[string]string
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req["skill_fetch_error"] != "runner skill delivery failed" {
			t.Error(req)
		}
		releases++
		_, _ = io.WriteString(w, `{"events":[]}`)
	}))
	defer server.Close()
	a := app{cacheDir: t.TempDir(), out: io.Discard, errOut: io.Discard, client: &api.Client{BaseURL: server.URL}}
	b := serverClosureBrief("execute")
	b.Claim.SkillPin = &pin
	b.runToken = "own-grant"
	marker := filepath.Join(t.TempDir(), "started")
	var result runResult
	err = a.executeClaim(t.Context(), b, runOptions{runner: "runner", args: []string{"sh", "-c", `echo started > "$1"`, "sh", marker}}, &result)
	if err == nil || releases != 1 {
		t.Fatal(err, releases)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("child started")
	}
}

func TestRunnerSkillSourceCredentialAbsentFromChild(t *testing.T) {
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
