package cli

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/store"
)

type skillTransport struct{ h http.Handler }

func (st skillTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	st.h.ServeHTTP(rec, r)
	return rec.Result(), nil
}

type skillRepo struct {
	t   *testing.T
	dir string
}

func newSkillRepo(t *testing.T) *skillRepo {
	t.Helper()
	r := &skillRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	return r
}

func (r *skillRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	home := r.t.TempDir()
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_AUTHOR_NAME=Example", "GIT_AUTHOR_EMAIL=example@example.com", "GIT_COMMITTER_NAME=Example", "GIT_COMMITTER_EMAIL=example@example.com"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *skillRepo) commit(files map[string]string) string {
	r.t.Helper()
	for name, body := range files {
		path := filepath.Join(r.dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
	r.git("add", ".")
	r.git("commit", "-qm", "change")
	return r.git("rev-parse", "HEAD")
}

func (r *skillRepo) url() string { return (&url.URL{Scheme: "file", Path: r.dir}).String() }

type skillHarness struct {
	t      *testing.T
	eng    *flow.Engine
	st     store.SkillStorage
	config string
	svcCfg instance.Config
	mint   skillTokenMinter
}

func newSkillHarness(t *testing.T, st interface {
	flow.Store
	store.SkillStorage
	api.Pinger
}, body string) *skillHarness {
	t.Helper()
	config := filepath.Join(t.TempDir(), "instance.json")
	if err := os.WriteFile(config, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := instance.Load(config)
	if err != nil {
		t.Fatal(err)
	}
	engineCfg := flow.DefaultConfig()
	engineCfg.Operators = []string{"operator"}
	eng, err := flow.NewEngine(t.Context(), engineCfg, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &skillHarness{t: t, eng: eng, st: st, config: config, svcCfg: cfg}
}

func (h *skillHarness) run(args ...string) (string, int) {
	h.t.Helper()
	svc := api.NewService()
	svc.SkillAdmin(&skillAdmin{cfg: h.svcCfg, storage: h.st, getenv: os.Getenv, mint: h.mint})
	svc.Ready(h.eng, h.st.(api.Pinger))
	var out bytes.Buffer
	code := RunWithDeps(h.t.Context(), append([]string{"--server", "http://metronome.test", "--as", "operator"}, args...), &out, &out, Deps{HTTP: &http.Client{Transport: skillTransport{svc}}})
	return out.String(), code
}

func (h *skillHarness) file() string {
	h.t.Helper()
	data, err := os.ReadFile(h.config)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(data)
}

func (h *skillHarness) entries() []instance.SkillEntry {
	h.t.Helper()
	cfg, err := instance.Load(h.config)
	if err != nil {
		h.t.Fatal(err)
	}
	return cfg.Skills
}

func skillInstance(sourceURL, extra string) string {
	return fmt.Sprintf(`{
  "version": 1,
  "actor": "example",
  "skill_sources": [{"repo": "acme/skills", "url": %q}]%s
}
`, sourceURL, extra)
}

func TestSkillAddPinsBranchAndWritesInstanceFile(t *testing.T) {
	repo := newSkillRepo(t)
	longName := strings.Repeat("n", 70)
	repo.commit(map[string]string{"review/SKILL.md": "---\nname: " + longName + "\n---\nFollow the review checklist.\n", "review/notes.md": "notes\n", "tools/SKILL.md": "Tools\n", "tools/scripts/check.sh": "echo check\n"})
	head := repo.git("rev-parse", "main")
	st := store.NewMemory()
	h := newSkillHarness(t, st, skillInstance(repo.url(), ""))
	before := h.file()

	out, code := h.run("skill", "add", "review", "acme/skills//review@main", "--config", h.config, "--print")
	if code != 0 || !strings.Contains(out, "patch for "+h.config) || !strings.Contains(out, head) {
		t.Fatalf("print exit %d: %s", code, out)
	}
	if h.file() != before {
		t.Fatal("--print changed the instance file")
	}

	out, code = h.run("skill", "add", "review", "acme/skills//review@main", "--config", h.config)
	if code != 0 {
		t.Fatalf("add exit %d: %s", code, out)
	}
	for _, want := range []string{"commit  " + head, "digest  sha256:", "archive ", " bytes", "  SKILL.md\n", "  notes.md\n", "warning name: skill name exceeds 64 characters", "wrote skill review"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
	entries := h.entries()
	if len(entries) != 1 || entries[0].Name != "review" || entries[0].Commit != head || entries[0].Path != "review" || entries[0].Scripts != "none" || !skill.ValidDigest(entries[0].Digest) {
		t.Fatalf("entries %+v", entries)
	}
	if !strings.HasPrefix(h.file(), "{\n  \"version\": 1,\n  \"actor\": \"example\",\n  \"skill_sources\": [{\"repo\": \"acme/skills\", \"url\": ") {
		t.Fatalf("unrelated bytes changed:\n%s", h.file())
	}
	if info, err := os.Stat(h.config); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatal("mode not preserved", err)
	}
	fetched, err := skill.Fetch(t.Context(), skill.FetchOptions{URL: repo.url(), Commit: head, Path: "review"})
	if err != nil || fetched.Digest != entries[0].Digest {
		t.Fatal("digest differs from a fresh fetch", err)
	}

	cfg, err := instance.Load(h.config)
	if err != nil {
		t.Fatal(err)
	}
	old := fetchSkill
	t.Cleanup(func() { fetchSkill = old })
	fetchSkill = func(context.Context, skill.FetchOptions) (skill.Blob, error) {
		t.Error("pre-staged pin fetched Git during hydration")
		return skill.Blob{}, errors.New("git unavailable")
	}
	if pins, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err != nil || pins["review"].Commit != head {
		t.Fatal("pre-staged hydration", pins, err)
	}
	fetchSkill = old

	before = h.file()
	out, code = h.run("skill", "add", "tools", "acme/skills//tools@main", "--config", h.config)
	if code == 0 || !strings.Contains(out, "script-bearing tree cannot be registered scripts: none") || !strings.Contains(out, "scripts/check.sh") {
		t.Fatalf("script tree as none: exit %d: %s", code, out)
	}
	if h.file() != before {
		t.Fatal("refused add changed the instance file")
	}
	out, code = h.run("skill", "add", "tools", "acme/skills//tools@main", "--config", h.config, "--scripts", "sandboxed")
	if code != 0 || !strings.Contains(out, "  scripts/check.sh  [script]") || !strings.Contains(out, "script-bearing") {
		t.Fatalf("sandboxed add exit %d: %s", code, out)
	}
	if entries = h.entries(); len(entries) != 2 || entries[1].Scripts != "sandboxed" {
		t.Fatalf("entries %+v", entries)
	}

	out, code = h.run("skill", "add", "review", "acme/skills//review@main", "--config", h.config)
	if code == 0 || !strings.Contains(out, "already registered") {
		t.Fatalf("duplicate add exit %d: %s", code, out)
	}
	out, code = h.run("skill", "add", "other", "other/skills//review@main", "--config", h.config)
	if code == 0 || !strings.Contains(out, "not allowlisted") {
		t.Fatalf("unlisted source exit %d: %s", code, out)
	}
}

func TestSkillUpdatePrintsDiffBeforeRepinning(t *testing.T) {
	repo := newSkillRepo(t)
	first := repo.commit(map[string]string{"review/SKILL.md": "old guidance\n", "other/README.md": "outside\n"})
	st := store.NewMemory()
	h := newSkillHarness(t, st, skillInstance(repo.url(), ""))
	if out, code := h.run("skill", "add", "review", "acme/skills//review@"+first, "--config", h.config); code != 0 {
		t.Fatalf("add exit %d: %s", code, out)
	}
	second := repo.commit(map[string]string{"review/SKILL.md": "new guidance\n", "other/README.md": "changed outside\n"})
	if out, code := h.run("skill", "update", "review", "@"+first, "--config", h.config); code != 0 || !strings.Contains(out, "already pinned") {
		t.Fatalf("same commit exit %d: %s", code, out)
	}
	out, code := h.run("skill", "update", "review", "@main", "--config", h.config)
	if code != 0 {
		t.Fatalf("update exit %d: %s", code, out)
	}
	diff := strings.Index(out, "diff "+first+".."+second)
	removed, added := strings.Index(out, "-old guidance"), strings.Index(out, "+new guidance")
	pinned := strings.Index(out, "commit  "+second)
	if diff < 0 || removed < diff || added < diff || pinned < added || strings.Contains(out, "changed outside") {
		t.Fatalf("diff must print before re-pinning and stay inside the path:\n%s", out)
	}
	if entries := h.entries(); len(entries) != 1 || entries[0].Commit != second {
		t.Fatalf("entries %+v", entries)
	}
	if out, code := h.run("skill", "update", "missing", "--config", h.config); code == 0 || !strings.Contains(out, "not registered") {
		t.Fatalf("missing update exit %d: %s", code, out)
	}
}

func skillVerifyHarness(t *testing.T) (*skillHarness, *sql.DB, string) {
	t.Helper()
	repo := newSkillRepo(t)
	repo.commit(map[string]string{"review/SKILL.md": "guidance\n"})
	path := filepath.Join(t.TempDir(), "verify.db")
	st, err := store.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := newSkillHarness(t, st, skillInstance(repo.url(), ""))
	if out, code := h.run("skill", "add", "review", "acme/skills//review@main", "--config", h.config); code != 0 {
		t.Fatalf("add exit %d: %s", code, out)
	}
	cfg, err := instance.Load(h.config)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := cfg.ResolveSkill("review", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.eng.ReconcileSkills(flow.WithInstanceConfig(t.Context()), "example", map[string]flow.SkillPin{"review": pin}); err != nil {
		t.Fatal(err)
	}
	if out, code := h.run("skill", "verify"); code != 0 || !strings.Contains(out, "checked 1 stored skill blob(s); 1 referenced digest(s)") || !strings.Contains(out, "all skill blobs verify") {
		t.Fatalf("clean verify exit %d: %s", code, out)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	return h, raw, pin.Digest
}

func TestSkillVerifyReportsTamperedRow(t *testing.T) {
	h, raw, digest := skillVerifyHarness(t)
	if _, err := raw.ExecContext(t.Context(), `UPDATE skill_blobs SET archive=? WHERE digest=?`, []byte("tampered"), digest); err != nil {
		t.Fatal(err)
	}
	out, code := h.run("skill", "verify")
	if code != 1 || !strings.Contains(out, "tampered "+digest+" (registry review)") || !strings.Contains(out, "1 tampered and 0 missing") {
		t.Fatalf("tampered verify exit %d: %s", code, out)
	}
}

func TestSkillVerifyReportsMissingRow(t *testing.T) {
	h, raw, digest := skillVerifyHarness(t)
	if _, err := raw.ExecContext(t.Context(), `DELETE FROM skill_verified_pins`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(t.Context(), `DELETE FROM skill_blobs`); err != nil {
		t.Fatal(err)
	}
	out, code := h.run("skill", "verify")
	if code != 1 || !strings.Contains(out, "missing "+digest+" (registry review)") || !strings.Contains(out, "0 tampered and 1 missing") {
		t.Fatalf("missing verify exit %d: %s", code, out)
	}
}

func TestSkillVerifyChecksRunAndDispatcherReferences(t *testing.T) {
	b := hydrationBlob(t, false)
	cfg := hydrationConfig(b)
	refs := []flow.SkillReference{{Digest: b.Digest, Kind: "run", Name: "R1"}, {Digest: "sha256:" + strings.Repeat("c", 64), Kind: "dispatcher", Name: "default/build"}}
	st := store.NewMemory()
	if err := st.PutSkillBlob(t.Context(), store.BlobRecord(b)); err != nil {
		t.Fatal(err)
	}
	res, err := (&skillAdmin{cfg: cfg, storage: st}).VerifySkills(t.Context(), refs)
	if err != nil || res.Checked != 1 || res.Referenced != 2 || len(res.Tampered) != 0 || len(res.Missing) != 1 || res.Missing[0].References[0].Name != "default/build" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestSkillListPrintsRegistry(t *testing.T) {
	h := newSkillHarness(t, store.NewMemory(), skillInstance("file:///unused", ""))
	if out, code := h.run("skill", "list"); code != 0 || !strings.Contains(out, "no skills registered") {
		t.Fatalf("empty list exit %d: %s", code, out)
	}
	commit := strings.Repeat("a", 40)
	pins := map[string]flow.SkillPin{
		"review": {Name: "review", Repo: "acme/skills", SourceURL: "https://github.com/acme/skills.git", Path: "review", Commit: commit, Digest: "sha256:" + strings.Repeat("b", 64), Scripts: "none"},
		"tools":  {Name: "tools", Repo: "acme/tools", SourceURL: "https://git.example.com/acme/tools.git", Path: "tools", Commit: commit, Digest: "sha256:" + strings.Repeat("c", 64), Scripts: "sandboxed"},
	}
	if _, err := h.eng.ReconcileSkills(flow.WithInstanceConfig(t.Context()), "example", pins); err != nil {
		t.Fatal(err)
	}
	out, code := h.run("skill", "list")
	if code != 0 {
		t.Fatalf("list exit %d: %s", code, out)
	}
	for _, want := range []string{"NAME", "review", "acme/skills@aaaaaaaaaaaa", "sha256:" + strings.Repeat("b", 64), "none", "tools", "git.example.com/acme/tools@aaaaaaaaaaaa", "sandboxed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "review") > strings.Index(out, "tools") {
		t.Fatalf("list not sorted:\n%s", out)
	}
}

func writeResolver(t *testing.T, output string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "query")
	script := filepath.Join(dir, "resolve.sh")
	body := fmt.Sprintf("#!/bin/sh\nprintf '%%s' \"$METRONOME_SKILL_QUERY\" > %q\necho %q\n", marker, output)
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return script, marker
}

func TestSkillAddUsesResolverForCatalogNames(t *testing.T) {
	repo := newSkillRepo(t)
	head := repo.commit(map[string]string{"review/SKILL.md": "guidance\n"})
	script, marker := writeResolver(t, "acme/skills//review@main")
	h := newSkillHarness(t, store.NewMemory(), skillInstance(repo.url(), fmt.Sprintf(",\n  \"skill_resolver\": {\"command\": [%q]}", script)))
	out, code := h.run("skill", "add", "review", "catalog-review", "--config", h.config)
	if code != 0 || !strings.Contains(out, "skill_resolver: catalog-review -> acme/skills//review@main") || !strings.Contains(out, "commit  "+head) {
		t.Fatalf("resolver add exit %d: %s", code, out)
	}
	if query, err := os.ReadFile(marker); err != nil || string(query) != "catalog-review" {
		t.Fatal("resolver did not receive METRONOME_SKILL_QUERY", string(query), err)
	}
	if entries := h.entries(); len(entries) != 1 || entries[0].Commit != head {
		t.Fatalf("entries %+v", entries)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if out, code := h.run("skill", "add", "direct", "acme/skills//review@main", "--config", h.config); code != 0 {
		t.Fatalf("direct add exit %d: %s", code, out)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("repository references must not invoke the resolver", err)
	}
}

func TestSkillResolverOutputMustBeAllowlisted(t *testing.T) {
	script, marker := writeResolver(t, "other/skills//review@main")
	h := newSkillHarness(t, store.NewMemory(), skillInstance("file:///unused", fmt.Sprintf(",\n  \"skill_resolver\": {\"command\": [%q]}", script)))
	before := h.file()
	out, code := h.run("skill", "add", "review", "catalog-review", "--config", h.config)
	if code == 0 || !strings.Contains(out, `skill source "other/skills" is not allowlisted`) {
		t.Fatalf("unlisted resolver output exit %d: %s", code, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("resolver was not invoked", err)
	}
	if h.file() != before {
		t.Fatal("refused resolver output changed the instance file")
	}
	noResolver := newSkillHarness(t, store.NewMemory(), skillInstance("file:///unused", ""))
	if out, code := noResolver.run("skill", "add", "review", "catalog-review", "--config", noResolver.config); code == 0 || !strings.Contains(out, "no skill_resolver is configured") {
		t.Fatalf("catalog name without resolver exit %d: %s", code, out)
	}
	admin := &skillAdmin{cfg: noResolver.svcCfg, storage: store.NewMemory()}
	if _, err := admin.PinSkill(t.Context(), api.SkillPinRequest{Repo: "other/skills", Path: "review", Ref: "main"}); err == nil || !strings.Contains(err.Error(), "not allowlisted") {
		t.Fatal("server accepted an unlisted source", err)
	}
}

func TestSkillClaimsNeverInvokeResolver(t *testing.T) {
	script, marker := writeResolver(t, "acme/skills//review@main")
	b := hydrationBlob(t, false)
	cfg := hydrationConfig(b)
	cfg.SkillResolver = &instance.SkillResolver{Command: []string{script}}
	cfg.Workstreams = []instance.Workstream{{Name: "default", Dispatch: []instance.Dispatcher{{Name: "build", Skill: "review"}}}}
	st := store.NewMemory()
	old := fetchSkill
	t.Cleanup(func() { fetchSkill = old })
	fetchSkill = func(context.Context, skill.FetchOptions) (skill.Blob, error) { return b, nil }
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err != nil {
		t.Fatal(err)
	}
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
	if claim.SkillPin == nil || claim.SkillPin.Digest != b.Digest {
		t.Fatalf("claim pin %+v", claim.SkillPin)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a claim invoked the skill resolver", err)
	}
}

func TestReplaceTopLevelPreservesOtherBytes(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"{\n  \"a\": 1,\n  \"skills\": [ ],\n  \"b\": {\"skills\": 2}\n}\n", "{\n  \"a\": 1,\n  \"skills\": [9],\n  \"b\": {\"skills\": 2}\n}\n"},
		{"{\n  \"a\": 1\n}\n", "{\n  \"a\": 1,\n  \"skills\": [9]\n}\n"},
		{"{}", "{\n  \"skills\": [9]\n}"},
	} {
		got, err := replaceTopLevel([]byte(tc.in), "skills", []byte("[9]"))
		if err != nil || string(got) != tc.want {
			t.Fatalf("%q: got %q, %v", tc.in, got, err)
		}
	}
}
