package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/secretenv"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
	"github.com/jystringfellow/metronome/internal/validation"
)

func hydrationConfig(blob skill.Blob) instance.Config {
	return instance.Config{Version: 1, Actor: "example", SkillSources: []instance.SkillSource{{Repo: "acme/skills"}}, Skills: []instance.SkillEntry{{Name: "review", Repo: "acme/skills", Path: "review", Commit: strings.Repeat("a", 40), Digest: blob.Digest}}}
}
func hydrationBlob(t *testing.T, script bool) skill.Blob {
	t.Helper()
	entries := []skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("guidance")}}
	if script {
		entries = append(entries, skill.Entry{Path: "scripts/check.sh", Mode: 0100644, Data: []byte("echo example")})
	}
	b, err := skill.Build(entries, skill.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func TestHydrateSkillsFreshAndCachedScripts(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_AUTHOR_NAME=Example", "GIT_AUTHOR_EMAIL=example@example.com", "GIT_COMMITTER_NAME=Example", "GIT_COMMITTER_EMAIL=example@example.com"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git fixture: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	if err := os.MkdirAll(filepath.Join(dir, "review", "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "review", "SKILL.md"), []byte("guidance"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "review", "scripts", "check.sh"), []byte("echo example"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-qm", "fixture")
	sha := git("rev-parse", "HEAD")
	b := hydrationBlob(t, true)
	cfg := hydrationConfig(b)
	cfg.SkillSources[0].URL = (&url.URL{Scheme: "file", Path: dir}).String()
	cfg.Skills[0].Commit = sha
	st := store.NewMemory()
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err == nil || !strings.Contains(err.Error(), "skills.0.scripts") {
		t.Fatal("fresh script tree:", err)
	}
	if _, err := st.GetSkillBlob(t.Context(), b.Digest); !errors.Is(err, store.ErrSkillNotFound) {
		t.Fatal("refused tree was stored")
	}
	cfg.Skills[0].Scripts = "sandboxed"
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err != nil {
		t.Fatal(err)
	}
	old := fetchSkill
	t.Cleanup(func() { fetchSkill = old })
	fetchSkill = func(context.Context, skill.FetchOptions) (skill.Blob, error) {
		t.Error("cache hit fetched git")
		return skill.Blob{}, errors.New("git unavailable")
	}
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, filepath.Join(t.TempDir(), "removed-source")); err != nil {
		t.Fatal(err)
	}
	cfg.Workstreams = []instance.Workstream{{Name: "default", Dispatch: []instance.Dispatcher{{Name: "build", Skill: "review", Sandboxed: true}}}}
	engineCfg := flow.DefaultConfig()
	engineCfg.Skills = cfg
	engine, err := flow.NewEngine(t.Context(), engineCfg, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.SyncBacklog(t.Context(), "owner", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}); err != nil {
		t.Fatal(err)
	}
	claimCtx := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
	claimed, err := engine.ClaimPlan(claimCtx, "runner", "", "runner", "default", "I1")
	if err != nil {
		t.Fatal(err)
	}
	claim, _ := flow.PlanClaimFrom(claimed)
	client := api.Client{BaseURL: "http://127.0.0.1", HTTP: api.LocalHTTP(api.Handler(engine)), Token: func(context.Context) (string, error) { return claimed.RunToken, nil }}
	var delivered bytes.Buffer
	if err := client.Download(t.Context(), "/v1/runs/"+claim.RunID+"/skill", &delivered, skill.DefaultMaxBytes); err != nil || !bytes.Equal(delivered.Bytes(), b.Archive) {
		t.Fatal("stored delivery after source removal", err)
	}
	cfg.Skills[0].Scripts = "none"
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err == nil || !strings.Contains(err.Error(), "skills.0.scripts") {
		t.Fatal("cached script tree:", err)
	}
}
func TestHydrateExactTupleAndFailures(t *testing.T) {
	b := hydrationBlob(t, false)
	cfg := hydrationConfig(b)
	st := store.NewMemory()
	old := fetchSkill
	t.Cleanup(func() { fetchSkill = old })
	calls := 0
	fetchSkill = func(ctx context.Context, o skill.FetchOptions) (skill.Blob, error) {
		calls++
		if err := ctx.Err(); err != nil {
			return skill.Blob{}, err
		}
		return b, nil
	}
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err != nil || calls != 1 {
		t.Fatal("exact cache miss", calls, err)
	}
	for _, change := range []func(){func() { cfg.Skills[0].Commit = strings.Repeat("b", 40) }, func() { cfg.Skills[0].Path = "other" }, func() { cfg.SkillSources[0].URL = "https://example.com/acme/skills.git" }} {
		change()
		before := calls
		if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err != nil || calls != before+1 {
			t.Fatal("tuple not verified", calls, err)
		}
	}
	cfg.Skills[0].Digest = "sha256:" + strings.Repeat("c", 64)
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err == nil || !strings.Contains(err.Error(), "skills.0.digest") {
		t.Fatal(err)
	}
	fetchSkill = func(context.Context, skill.FetchOptions) (skill.Blob, error) {
		return skill.Blob{}, errors.New("fetch failed")
	}
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err == nil || !strings.Contains(err.Error(), "skills.0") {
		t.Fatal(err)
	}
	fetchSkill = func(ctx context.Context, _ skill.FetchOptions) (skill.Blob, error) { return skill.Blob{}, ctx.Err() }
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := hydrateSkills(cancelled, cfg, st, os.Getenv, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
func TestSkillConfigCheckIsOffline(t *testing.T) {
	clearCheckApp(t)
	b := hydrationBlob(t, true)
	cfg := hydrationConfig(b)
	cfg.SkillSources[0].TokenEnv = "EXAMPLE_SOURCE"
	t.Setenv("EXAMPLE_SOURCE", "example-source-sentinel")
	oldFetch, oldStore := fetchSkill, serveOpenStore
	t.Cleanup(func() { fetchSkill, serveOpenStore = oldFetch, oldStore })
	fetchSkill = func(context.Context, skill.FetchOptions) (skill.Blob, error) {
		t.Fatal("config check fetched")
		return skill.Blob{}, nil
	}
	serveOpenStore = func(context.Context, string) (eventStore, string, error) {
		t.Fatal("config check opened store")
		return nil, "", nil
	}
	data, _ := json.Marshal(cfg)
	file := writeCheckFile(t, string(data))
	var out, notes bytes.Buffer
	before := slices.Clone(os.Environ())
	if code := RunWithDeps(t.Context(), []string{"config", "check", file}, &out, &notes, Deps{}); code != 0 {
		t.Fatalf("exit %d: %s", code, &notes)
	}
	if !slices.Equal(before, os.Environ()) {
		t.Fatal("config check changed environment")
	}
	t.Setenv("EXAMPLE_SOURCE", "  ")
	if code := RunWithDeps(t.Context(), []string{"config", "check", file}, io.Discard, &notes, Deps{}); code != 3 || !strings.Contains(notes.String(), "skill_sources.0.token_env") {
		t.Fatalf("exit %d: %s", code, &notes)
	}
}
func TestSkillSourceSecretIsolation(t *testing.T) {
	const name = "EXAMPLE_SOURCE"
	const sentinel = "example-source-sentinel"
	cleanStartupEnv(t)
	t.Setenv(name, sentinel)
	b := hydrationBlob(t, false)
	cfg := hydrationConfig(b)
	cfg.SkillSources[0].TokenEnv = name
	data, _ := json.Marshal(cfg)
	if !slices.Contains(secretenv.Names("", data), name) {
		t.Fatal("credential not captured")
	}
	snapshot := secretenv.Snapshot{ConfigPresent: true, Config: data, Entries: map[string]secretenv.Entry{name: {Set: true, Value: sentinel}}}
	a := &app{startup: &serveStartup{snapshot: snapshot}}
	if a.serveGetenv(name) != sentinel {
		t.Fatal("handoff value unavailable")
	}
	if env := a.withoutCaptured([]string{name + "=" + sentinel, "EXAMPLE_OK=yes"}); len(env) != 1 || env[0] != "EXAMPLE_OK=yes" {
		t.Fatal(env)
	}
	env, err := a.childEnv(t.Context(), "", githubapp.ReadOnly, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range env {
		if strings.Contains(entry, sentinel) || strings.HasPrefix(entry, name+"=") {
			t.Fatal("source credential reached child environment")
		}
	}
	secrets, _, redact := a.connectorRedactor(cfg, a.serveGetenv)
	if !slices.Contains(secrets, sentinel) || !slices.Contains(a.envSecrets, sentinel) || redact("prefix"+sentinel) != "" {
		t.Fatal("source value not private/redacted")
	}
	config := startupConfig(t, string(data))
	called := false
	deps := Deps{Handoff: func(s secretenv.Snapshot) error {
		called = true
		if s.Entries[name].Value != sentinel {
			t.Error("missing handoff credential")
		}
		return errors.New(sentinel)
	}}
	var notes bytes.Buffer
	if code := RunWithDeps(t.Context(), []string{"serve", "--config=" + config, "--db=:memory:"}, io.Discard, &notes, deps); code != 1 || !called || strings.Contains(notes.String(), sentinel) {
		t.Fatalf("handoff exit %d, called %v: %s", code, called, &notes)
	}
	bad := strings.TrimSuffix(string(data), "}") + `,"unknown":` + string(mustJSON(t, sentinel)) + `}`
	notes.Reset()
	if code := RunWithDeps(t.Context(), []string{"config", "check", writeCheckFile(t, bad)}, io.Discard, &notes, Deps{}); code != 3 || strings.Contains(notes.String(), sentinel) {
		t.Fatalf("diagnostic exit %d: %s", code, &notes)
	}
}
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func TestSkillSourceSecretFilesPrivate(t *testing.T) {
	cleanStartupEnv(t)
	clearSecretTestEnv(t)
	const name = "EXAMPLE_SOURCE"
	unsetSecretTestEnv(t, name)
	path := filepath.Join(t.TempDir(), "source-secret")
	if err := os.WriteFile(path, []byte("example-file-sentinel"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(name+"_FILE", path)
	b := hydrationBlob(t, false)
	cfg := hydrationConfig(b)
	cfg.SkillSources[0].TokenEnv = name
	files, err := resolveSecretFiles([]string{name})
	if err != nil {
		t.Fatal(err)
	}
	a := &app{fileSecrets: files}
	issues := &validation.Issues{}
	a.configureSecretFilesWith("", cfg.SecretProfiles(), true, issues)
	if issues.First() != nil {
		t.Fatal(issues.First())
	}
	if !a.fileSecretPrivate[name] {
		t.Fatal("file credential not private")
	}
	env, err := a.childEnv(t.Context(), "", githubapp.ReadOnly, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range env {
		if strings.HasPrefix(entry, name+"=") || strings.HasPrefix(entry, name+"_FILE=") || strings.Contains(entry, "example-file-sentinel") {
			t.Fatal("child inherited source credential")
		}
	}
	data, _ := json.Marshal(cfg)
	file := writeCheckFile(t, string(data))
	var notes bytes.Buffer
	if code := RunWithDeps(t.Context(), []string{"config", "check", file, "--secret-file=" + name, "--secret-files-only"}, io.Discard, &notes, Deps{}); code != 0 {
		t.Fatalf("file exit %d: %s", code, &notes)
	}
	t.Setenv(name, "example-direct-sentinel")
	notes.Reset()
	if code := RunWithDeps(t.Context(), []string{"config", "check", file, "--secret-files-only"}, io.Discard, &notes, Deps{}); code != 3 {
		t.Fatalf("files-only exit %d: %s", code, &notes)
	}
}
func TestServeSkillHydrationBeforeAdmission(t *testing.T) {
	clearCheckApp(t)
	cleanStartupEnv(t)
	b := hydrationBlob(t, true)
	cfg := hydrationConfig(b)
	data, _ := json.Marshal(cfg)
	config := writeCheckFile(t, string(data))
	oldFetch, oldListen, oldLoops := fetchSkill, serveListen, serveInstanceLoops
	t.Cleanup(func() { fetchSkill, serveListen, serveInstanceLoops = oldFetch, oldListen, oldLoops })
	var address string
	serveListen = func(network, addr string) (net.Listener, error) {
		ln, err := oldListen(network, addr)
		if err == nil {
			address = ln.Addr().String()
		}
		return ln, err
	}
	serveInstanceLoops = func(*app, instance.Config) []supervise.Loop {
		t.Fatal("loop construction preceded hydration")
		return nil
	}
	fetchSkill = func(context.Context, skill.FetchOptions) (skill.Blob, error) {
		res, err := http.Get("http://" + address + "/readyz")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode == http.StatusOK {
			t.Fatal("ready before hydration")
		}
		return b, nil
	}
	var notes bytes.Buffer
	code := RunWithDeps(t.Context(), []string{"serve", "--config=" + config, "--db=:memory:", "--addr=127.0.0.1:0"}, io.Discard, &notes, Deps{})
	if code != 1 || !strings.Contains(notes.String(), "skills.0.scripts") {
		t.Fatalf("exit %d: %s", code, &notes)
	}
}

func TestSkillDispatcherCLIAndBoard(t *testing.T) {
	cfg := hydrationConfig(hydrationBlob(t, false))
	cfg.Skills[0].Scripts = "sandboxed"
	cfg.Commands = []instance.RegisteredCommand{{Name: "worker", Kind: "dispatch", Command: []string{"true"}}}
	file := instance.DefaultDispatcher()
	file.Name, file.Runner, file.Command, file.Skill, file.Sandboxed = "file", "runner", []string{"true"}, "review", true
	cfg.Workstreams = []instance.Workstream{{Name: "default", Dispatch: []instance.Dispatcher{file}}}
	registry, err := cfg.LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	fc := flow.DefaultConfig()
	fc.Operators = []string{"example"}
	fc.Loops, fc.Skills = registry, cfg
	st := store.NewMemory()
	engine, err := flow.NewEngine(t.Context(), fc, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	health := supervise.NewHealth(time.Now, nil)
	svc := api.NewService(api.AuthOptions{})
	svc.Health(health)
	svc.Ready(engine, st)
	var out bytes.Buffer
	local := &app{client: &api.Client{BaseURL: "http://example.com", Actor: "example", HTTP: api.LocalHTTP(svc)}, out: &out, errOut: io.Discard, now: time.Now, wait: waitDelay, random: func() float64 { return 0 }}
	if err := local.manageLoop(t.Context(), "dispatcher", []string{"add", "default", "build", "--command=worker", "--runner=runner", "--skill=review", "--sandboxed"}); err != nil {
		t.Fatal(err)
	}
	engine.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Skill != "review" || !d.Sandboxed || d.SkillPin.Digest != cfg.Skills[0].Digest {
			t.Fatal(d)
		}
	})
	health.Register(local.instanceLoops(cfg))
	svc.Health(health)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	super := supervise.New(cancelled, supervise.Options{Health: health, Out: io.Discard, Err: io.Discard})
	stored := &storedLoops{app: local, registry: registry, super: super, health: health, current: map[string]int64{}}
	stored.reconcile(engine)
	super.Stop("stored dispatch default/build")
	var board struct {
		Loops []supervise.LoopStatus `json:"loops"`
	}
	if err := local.client.Get(t.Context(), "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, loop := range board.Loops {
		if loop.Kind == "dispatch" {
			if loop.Skill != "review" || !loop.Sandboxed {
				t.Fatal(loop)
			}
			seen[loop.Origin] = true
		}
	}
	if !seen["config"] || !seen["stored"] {
		t.Fatal("missing binding origin", board.Loops)
	}
	if err := local.manageLoop(t.Context(), "dispatcher", []string{"set", "default", "build", "--skill=", "--sandboxed=false"}); err != nil {
		t.Fatal(err)
	}
	engine.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Skill != "" || d.Sandboxed || d.SkillPin.Digest != "" {
			t.Fatal("clear flags lost", d)
		}
	})
}

func TestServeHydratesBeforeReadyAndUsesCapturedSource(t *testing.T) {
	for _, delivery := range []string{"handoff", "file", "cache"} {
		t.Run(delivery, func(t *testing.T) {
			clearCheckApp(t)
			clearSecretTestEnv(t)
			cleanStartupEnv(t)
			const name = "EXAMPLE_SOURCE"
			const sentinel = "example-source-sentinel"
			unsetSecretTestEnv(t, name)
			b := hydrationBlob(t, false)
			cfg := hydrationConfig(b)
			cfg.Actor = ""
			cfg.SkillSources[0].TokenEnv = name
			cfg.Workstreams = []instance.Workstream{{Name: "default", Limits: flow.PartialLimits{Execute: new(2)}}}
			data, _ := json.Marshal(cfg)
			file := writeCheckFile(t, string(data))
			db := filepath.Join(t.TempDir(), "skills.db")
			snapshot := secretenv.Snapshot{ConfigPresent: true, Config: data, Entries: map[string]secretenv.Entry{}}
			for _, n := range secretenv.Names("", data) {
				snapshot.Entries[n] = secretenv.Entry{}
			}
			if delivery == "file" {
				snapshot.Files = map[string]string{name: sentinel}
			} else {
				snapshot.Entries[name] = secretenv.Entry{Value: sentinel, Set: true}
			}
			if delivery == "cache" {
				st, err := store.OpenSQLite(t.Context(), db)
				if err != nil {
					t.Fatal(err)
				}
				record := store.BlobRecord(b)
				record.CreatedAt = time.Now().Add(-2000 * time.Hour).UTC().Format(time.RFC3339Nano)
				if err := st.PutSkillBlob(t.Context(), record); err != nil {
					t.Fatal(err)
				}
				if err := st.PutSkillVerifiedPin(t.Context(), store.SkillVerifiedPin{SourceURL: cfg.SkillSources[0].SourceURL(), Path: cfg.Skills[0].Path, CommitSHA: cfg.Skills[0].Commit, Digest: b.Digest}); err != nil {
					t.Fatal(err)
				}
				st.Close()
			}
			oldFetch, oldRun, oldListen := fetchSkill, serveSuperviseRun, serveListen
			t.Cleanup(func() { fetchSkill, serveSuperviseRun, serveListen = oldFetch, oldRun, oldListen })
			var address string
			serveListen = func(network, addr string) (net.Listener, error) {
				ln, err := oldListen(network, addr)
				if err == nil {
					address = ln.Addr().String()
				}
				return ln, err
			}
			calls := 0
			fetchSkill = func(_ context.Context, o skill.FetchOptions) (skill.Blob, error) {
				calls++
				if o.Getenv == nil || o.Getenv(name) != sentinel || os.Getenv(name) != "" {
					t.Error("captured source not isolated")
				}
				return b, nil
			}
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			ready := false
			serveSuperviseRun = func(context.Context, []supervise.Loop, supervise.Options) {
				res, err := http.Get("http://" + address + "/readyz")
				if err != nil {
					t.Error(err)
				} else {
					ready = res.StatusCode == 200
					res.Body.Close()
				}
				cancel()
			}
			args := []string{"--as=example", "serve", "--config=" + file, "--db=" + db, "--addr=127.0.0.1:0"}
			if delivery == "file" {
				args = append(args, "--secret-file="+name, "--secret-files-only")
			}
			var notes bytes.Buffer
			if code := RunWithDeps(parent, args, io.Discard, &notes, Deps{Received: &snapshot}); code != 0 || !ready || strings.Contains(notes.String(), sentinel) {
				t.Fatalf("exit %d, ready %v: %s", code, ready, &notes)
			}
			want := 1
			if delivery == "cache" {
				want = 0
			}
			if calls != want {
				t.Fatal("fetch count", calls, want)
			}
			st, err := store.OpenSQLite(t.Context(), db)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if _, err := st.GetSkillBlob(t.Context(), b.Digest); err != nil {
				t.Fatal("hydrated blob lost during config ticks", err)
			}
			events, err := st.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, e := range events {
				if e.Type == flow.EvSkillRegistered {
					found = true
					if e.Actor != "example" {
						t.Fatal("unresolved registry actor", e.Actor)
					}
				}
			}
			if !found {
				t.Fatal("registration audit absent")
			}
		})
	}
}

func TestSkillSourceDiagnosticRedactionOnDecodeFailure(t *testing.T) {
	const name = "EXAMPLE_SOURCE"
	const value = "example-source-line-one\nexample-source-line-two\"quoted"
	t.Setenv(name, value)
	data := []byte(`{"skill_sources":[{"repo":false,"token_env":"EXAMPLE_SOURCE"}],"skills":false}`)
	if !slices.Contains(instance.TokenEnvNames(data), name) {
		t.Fatal("unrelated type error lost credential reference")
	}
	startup := parseServeFlags(nil)
	startup.snapshot.Config = data
	local := &app{startup: startup, auth: &appAuth{getenv: os.Getenv}}
	redact := local.configDiagnosticRedactor(startup)
	for _, form := range []string{value, string(mustJSON(t, value)), "example-source-line-one"} {
		if strings.Contains(redact(form), "example-source-line") {
			t.Fatal("source credential exposed")
		}
	}
}

type hydrationStoreFailure struct {
	store.SkillStorage
	blobErr, pinErr, putErr error
}

func (s hydrationStoreFailure) GetSkillBlob(ctx context.Context, d string) (store.SkillBlob, error) {
	if s.blobErr != nil {
		return store.SkillBlob{}, s.blobErr
	}
	return s.SkillStorage.GetSkillBlob(ctx, d)
}
func (s hydrationStoreFailure) GetSkillVerifiedPin(ctx context.Context, p store.SkillVerifiedPin) (store.SkillVerifiedPin, error) {
	if s.pinErr != nil {
		return store.SkillVerifiedPin{}, s.pinErr
	}
	return s.SkillStorage.GetSkillVerifiedPin(ctx, p)
}
func (s hydrationStoreFailure) PutSkillBlob(ctx context.Context, b store.SkillBlob) error {
	if s.putErr != nil {
		return s.putErr
	}
	return s.SkillStorage.PutSkillBlob(ctx, b)
}
func TestSkillHydrationStorageFailures(t *testing.T) {
	b := hydrationBlob(t, false)
	cfg := hydrationConfig(b)
	st := store.NewMemory()
	old := fetchSkill
	t.Cleanup(func() { fetchSkill = old })
	calls := 0
	fetchSkill = func(context.Context, skill.FetchOptions) (skill.Blob, error) { calls++; return b, nil }
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err != nil {
		t.Fatal(err)
	}
	for _, failure := range []error{store.ErrSkillNotFound, skill.ErrVerification} {
		before := calls
		if _, err := hydrateSkills(t.Context(), cfg, hydrationStoreFailure{SkillStorage: st, blobErr: failure}, os.Getenv, nil); err != nil || calls != before+1 {
			t.Fatal("bad blob treated as verified", err, calls)
		}
	}
	storageErr := errors.New("storage unavailable")
	for _, wrapped := range []hydrationStoreFailure{
		{SkillStorage: st, pinErr: storageErr},
		{SkillStorage: st, blobErr: storageErr},
		{SkillStorage: st, pinErr: store.ErrSkillNotFound, putErr: storageErr},
	} {
		if _, err := hydrateSkills(t.Context(), cfg, wrapped, os.Getenv, nil); !errors.Is(err, storageErr) || !strings.Contains(err.Error(), "skills.0") {
			t.Fatal("storage error lost", err)
		}
	}
}

func TestSkillHydrationReverifiesTamperedCache(t *testing.T) {
	b := hydrationBlob(t, false)
	cfg := hydrationConfig(b)
	path := filepath.Join(t.TempDir(), "tampered.db")
	st, err := store.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old := fetchSkill
	t.Cleanup(func() { fetchSkill = old })
	calls := 0
	fetchSkill = func(context.Context, skill.FetchOptions) (skill.Blob, error) { calls++; return b, nil }
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(t.Context(), `UPDATE skill_blobs SET archive=? WHERE digest=?`, []byte("tampered"), b.Digest); err != nil {
		t.Fatal(err)
	}
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err != nil || calls != 2 {
		t.Fatal("tampered cache was accepted", err, calls)
	}
	if _, err := st.GetSkillBlob(t.Context(), b.Digest); err != nil {
		t.Fatal("cache not repaired", err)
	}
}
func TestSkillHydrationFailurePublishesNoPartialRegistry(t *testing.T) {
	clearCheckApp(t)
	cleanStartupEnv(t)
	good, bad := hydrationBlob(t, false), hydrationBlob(t, true)
	cfg := hydrationConfig(good)
	second := cfg.Skills[0]
	second.Name, second.Path, second.Digest = "other", "other", bad.Digest
	cfg.Skills = append(cfg.Skills, second)
	data, _ := json.Marshal(cfg)
	file := writeCheckFile(t, string(data))
	db := filepath.Join(t.TempDir(), "partial.db")
	old := fetchSkill
	t.Cleanup(func() { fetchSkill = old })
	fetchSkill = func(_ context.Context, o skill.FetchOptions) (skill.Blob, error) {
		if o.Path == "review" {
			return good, nil
		}
		return bad, nil
	}
	var notes bytes.Buffer
	if code := RunWithDeps(t.Context(), []string{"serve", "--config=" + file, "--db=" + db, "--addr=127.0.0.1:0"}, io.Discard, &notes, Deps{}); code != 1 || !strings.Contains(notes.String(), "skills.1.scripts") {
		t.Fatalf("exit %d: %s", code, &notes)
	}
	st, err := store.OpenSQLite(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	events, err := st.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatal("partial startup registry events", events)
	}
	if _, err := st.GetSkillBlob(t.Context(), good.Digest); err != nil {
		t.Fatal("staged valid blob missing", err)
	}
}

func TestSkillSourceRedactorIgnoresBlankAndKeepsAmbientSecrets(t *testing.T) {
	const source = "EXAMPLE_SOURCE"
	const ambient = "example-ambient-sentinel"
	t.Setenv("EXAMPLE_TOKEN", ambient)
	cfg := hydrationConfig(hydrationBlob(t, false))
	cfg.SkillSources[0].TokenEnv = source
	for _, value := range []string{" ", "  ", "\t\n", "example-source-sentinel"} {
		t.Run(strings.ReplaceAll(value, "\n", "newline"), func(t *testing.T) {
			local := &app{}
			secrets, _, redact := local.connectorRedactor(cfg, func(name string) string {
				if name == source {
					return value
				}
				return ""
			})
			if local.redact(ambient) != "[redacted]" || !slices.Contains(local.envSecrets, ambient) {
				t.Fatal("ambient redaction lost")
			}
			if redact("Example Person") != "Example Person" || local.redact("two words") != "two words" {
				t.Fatal("whitespace corrupted text redaction")
			}
			if strings.TrimSpace(value) == "" {
				if len(secrets) != 0 || slices.Contains(local.envSecrets, value) {
					t.Fatal("blank credential retained as secret")
				}
			} else if !slices.Contains(secrets, value) || local.redact(value) != "[redacted]" {
				t.Fatal("source value not redacted")
			}
		})
	}
	t.Setenv(source, "  ")
	data, _ := json.Marshal(cfg)
	var notes bytes.Buffer
	if code := RunWithDeps(t.Context(), []string{"config", "check", writeCheckFile(t, string(data))}, io.Discard, &notes, Deps{}); code != 3 || !strings.Contains(notes.String(), "skill_sources.0.token_env") || strings.Contains(notes.String(), "[redacted]") {
		t.Fatalf("exit %d: %s", code, &notes)
	}
}
func TestServeWithoutConfigPreservesSkillRegistry(t *testing.T) {
	for _, withConfig := range []bool{false, true} {
		t.Run(map[bool]string{false: "no config", true: "explicit empty registry"}[withConfig], func(t *testing.T) {
			clearCheckApp(t)
			cleanStartupEnv(t)
			unsetSecretTestEnv(t, "USER")
			unsetSecretTestEnv(t, "METRONOME_ACTOR")
			blob := hydrationBlob(t, false)
			cfg := hydrationConfig(blob)
			pin, err := cfg.ResolveSkill("review", true)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "registry.db")
			st, err := store.OpenSQLite(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.PutSkillBlob(t.Context(), store.BlobRecord(blob)); err != nil {
				t.Fatal(err)
			}
			engine, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engine.ReconcileSkills(flow.WithInstanceConfig(t.Context()), "example", map[string]flow.SkillPin{"review": pin}); err != nil {
				t.Fatal(err)
			}
			before := engine.LastSeq()
			st.Close()
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			oldRun := serveSuperviseRun
			t.Cleanup(func() { serveSuperviseRun = oldRun })
			serveSuperviseRun = func(context.Context, []supervise.Loop, supervise.Options) { cancel() }
			args := []string{"serve", "--db=" + path, "--addr=127.0.0.1:0"}
			if withConfig {
				args = append(args, "--config="+writeCheckFile(t, `{"version":1,"actor":"example"}`))
			}
			var notes bytes.Buffer
			if code := RunWithDeps(parent, args, io.Discard, &notes, Deps{}); code != 0 {
				t.Fatalf("exit %d: %s", code, &notes)
			}
			st, err = store.OpenSQLite(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			engine, err = flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
			if err != nil {
				t.Fatal(err)
			}
			engine.View(func(s *flow.State) {
				_, exists := s.Skills["review"]
				if exists == withConfig {
					t.Fatal("wrong persisted registry", s.Skills)
				}
			})
			if !withConfig && engine.LastSeq() != before {
				t.Fatal("startup without config wrote events")
			}
			if withConfig {
				events := engine.EventsAfter(before, 0)
				if len(events) != 1 || events[0].Type != flow.EvSkillRemoved || events[0].Actor != "example" {
					t.Fatal("explicit empty registry not audited", events)
				}
			}
		})
	}
}

func pluginHydrationBlob(t *testing.T, manifest string, extra ...skill.Entry) skill.Blob {
	t.Helper()
	entries := append([]skill.Entry{{Path: "README.md", Mode: 0100644, Data: []byte("plugin")}}, extra...)
	if manifest != "" {
		entries = append(entries, skill.Entry{Path: skill.PluginManifestPath, Mode: 0100644, Data: []byte(manifest)})
	}
	b, err := skill.Build(entries, skill.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestHydratePlugins(t *testing.T) {
	const content = `{"name":"p","skills":"./skills"}`
	const hooks = `{"name":"p","hooks":{"PostToolUse":[{"hooks":[{"type":"command","command":"${CLAUDE_PLUGIN_ROOT}/fmt.sh"}]}]}}`
	const servers = `{"name":"p","mcpServers":{"s":{"command":"${CLAUDE_PLUGIN_ROOT}/server"}}}`
	tests := []struct {
		name     string
		manifest string
		scripts  string
		wantErr  string
	}{
		{"content only", content, "", ""},
		{"hooks refused without scripts", hooks, "none", "skills.0.scripts"},
		{"hooks refused by default", hooks, "", "skills.0.scripts"},
		{"hooks sandboxed", hooks, "sandboxed", ""},
		{"tool servers refused without scripts", servers, "none", "skills.0.scripts"},
		{"tool servers sandboxed", servers, "sandboxed", ""},
		{"missing manifest", "", "sandboxed", "skills.0"},
		{"unparseable manifest", "{", "sandboxed", "skills.0"},
		{"path escapes", `{"skills":"../elsewhere"}`, "sandboxed", "skills.0"},
		{"hook command escapes", `{"hooks":{"x":[{"command":"${CLAUDE_PLUGIN_ROOT}/../x"}]}}`, "sandboxed", "skills.0"},
	}
	for _, tt := range tests {
		for _, cached := range []bool{false, true} {
			t.Run(tt.name+map[bool]string{false: " fresh", true: " stored earlier and rechecked as plugin"}[cached], func(t *testing.T) {
				b := pluginHydrationBlob(t, tt.manifest)
				cfg := hydrationConfig(b)
				cfg.Skills[0].Kind = "plugin"
				cfg.Skills[0].Scripts = tt.scripts
				st := store.NewMemory()
				old := fetchSkill
				t.Cleanup(func() { fetchSkill = old })
				fetched := 0
				fetchSkill = func(context.Context, skill.FetchOptions) (skill.Blob, error) {
					fetched++
					return b, nil
				}
				if cached {
					if err := st.PutSkillBlob(t.Context(), store.BlobRecord(b)); err != nil {
						t.Fatal(err)
					}
					if err := st.PutSkillVerifiedPin(t.Context(), store.SkillVerifiedPin{SourceURL: "https://github.com/acme/skills.git", Path: "review", CommitSHA: cfg.Skills[0].Commit, Digest: b.Digest}); err != nil {
						t.Fatal(err)
					}
				}
				pins, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil)
				if (fetched == 0) != cached {
					t.Fatalf("fetched %d times, cached=%v", fetched, cached)
				}
				if tt.wantErr == "" {
					if err != nil {
						t.Fatal(err)
					}
					if pins["review"].Kind != "plugin" {
						t.Fatalf("pin %+v", pins["review"])
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
				}
				if !cached {
					if _, err := st.GetSkillBlob(t.Context(), b.Digest); !errors.Is(err, store.ErrSkillNotFound) {
						t.Fatal("refused plugin was stored")
					}
				}
			})
		}
	}
}

func TestHydrateSkillKindDoesNotInspectManifest(t *testing.T) {
	b := pluginHydrationBlob(t, "{")
	cfg := hydrationConfig(b)
	old := fetchSkill
	t.Cleanup(func() { fetchSkill = old })
	fetchSkill = func(context.Context, skill.FetchOptions) (skill.Blob, error) { return b, nil }
	if _, err := hydrateSkills(t.Context(), cfg, store.NewMemory(), os.Getenv, nil); err != nil {
		t.Fatal("skill kind validated a plugin manifest:", err)
	}
}

func TestPluginConfigCheckIsOffline(t *testing.T) {
	clearCheckApp(t)
	b := pluginHydrationBlob(t, "")
	cfg := hydrationConfig(b)
	cfg.Skills[0].Kind = "plugin"
	oldFetch := fetchSkill
	t.Cleanup(func() { fetchSkill = oldFetch })
	fetchSkill = func(context.Context, skill.FetchOptions) (skill.Blob, error) {
		t.Fatal("config check fetched")
		return skill.Blob{}, nil
	}
	data, _ := json.Marshal(cfg)
	var notes bytes.Buffer
	if code := RunWithDeps(t.Context(), []string{"config", "check", writeCheckFile(t, string(data))}, io.Discard, &notes, Deps{}); code != 0 {
		t.Fatalf("exit %d: %s", code, &notes)
	}
	cfg.Skills[0].Kind = "bundle"
	data, _ = json.Marshal(cfg)
	notes.Reset()
	if code := RunWithDeps(t.Context(), []string{"config", "check", writeCheckFile(t, string(data))}, io.Discard, &notes, Deps{}); code != 3 || !strings.Contains(notes.String(), "skills.0.kind") {
		t.Fatalf("exit %d: %s", code, &notes)
	}
}
