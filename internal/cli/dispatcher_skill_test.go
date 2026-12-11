package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/store"
)

type bindHarness struct {
	t      *testing.T
	repo   *skillRepo
	head   string
	eng    *flow.Engine
	st     *store.Memory
	cfg    instance.Config
	config string
	mu     sync.Mutex
	posts  []string
}

type recordingTransport struct {
	h    *bindHarness
	next http.RoundTripper
}

func (r recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		r.h.mu.Lock()
		r.h.posts = append(r.h.posts, req.URL.Path)
		r.h.mu.Unlock()
	}
	return r.next.RoundTrip(req)
}

func newBindHarness(t *testing.T, source, extra string) *bindHarness {
	t.Helper()
	repo := newSkillRepo(t)
	head := repo.commit(map[string]string{"review/SKILL.md": "old guidance\n", "tools/SKILL.md": "Tools\n", "tools/scripts/check.sh": "echo check\n", "docs/SKILL.md": "Docs\n"})
	if source == "" {
		source = fmt.Sprintf(`{"repo": "acme/skills", "url": %q}`, repo.url())
	} else {
		source = fmt.Sprintf(source, repo.url())
	}
	body := fmt.Sprintf("{\n  \"version\": 1,\n  \"actor\": \"example\",\n  \"skill_sources\": [%s]%s\n}\n", source, extra)
	config := filepath.Join(t.TempDir(), "instance.json")
	if err := os.WriteFile(config, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := instance.Load(config)
	if err != nil {
		t.Fatal(err)
	}
	loops, err := (instance.Config{Commands: []instance.RegisteredCommand{{Name: "worker", Kind: "dispatch", Command: []string{"true"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	engineCfg := flow.DefaultConfig()
	engineCfg.Operators = []string{"operator"}
	engineCfg.Loops, engineCfg.Skills = loops, cfg
	st := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), engineCfg, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SeedOwners(t.Context(), "operator", map[string][]string{"default": {"owner"}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"build", "deploy"} {
		spec := flow.DefaultDispatcherSpec()
		spec.Name, spec.Command, spec.Runner = name, "worker", "runner"
		if _, err := eng.AddDispatcher(t.Context(), "owner", "", "default", spec); err != nil {
			t.Fatal(err)
		}
	}
	return &bindHarness{t: t, repo: repo, head: head, eng: eng, st: st, cfg: cfg, config: config}
}

func (h *bindHarness) run(actor, stdin string, terminal bool, args ...string) (string, int) {
	h.t.Helper()
	var out bytes.Buffer
	code := h.runTo(&out, &out, actor, stdin, terminal, args...)
	return out.String(), code
}

func (h *bindHarness) runTo(stdout, stderr *bytes.Buffer, actor, stdin string, terminal bool, args ...string) int {
	h.t.Helper()
	svc := api.NewService()
	svc.SkillAdmin(&skillAdmin{cfg: h.cfg, storage: h.st, getenv: os.Getenv})
	svc.Ready(h.eng, h.st)
	deps := Deps{HTTP: &http.Client{Transport: recordingTransport{h, skillTransport{svc}}}, Stdin: strings.NewReader(stdin), Terminal: func() bool { return terminal }}
	return RunWithDeps(h.t.Context(), append([]string{"--server", "http://metronome.test", "--as", actor}, args...), stdout, stderr, deps)
}

func (h *bindHarness) set(actor string, args ...string) (string, int) {
	h.t.Helper()
	return h.run(actor, "", false, append([]string{"dispatcher", "set", "default"}, args...)...)
}

func (h *bindHarness) dispatcher(name string) flow.StoredDispatcher {
	h.t.Helper()
	var d flow.StoredDispatcher
	h.eng.View(func(s *flow.State) { d = *s.Workstreams["default"].Dispatchers[name] })
	return d
}

func (h *bindHarness) registry() (map[string]flow.SkillPin, map[string]bool) {
	skills, byRef := map[string]flow.SkillPin{}, map[string]bool{}
	h.eng.View(func(s *flow.State) {
		for name, pin := range s.Skills {
			skills[name] = pin
		}
		for name, set := range s.SkillsByReference {
			byRef[name] = set
		}
	})
	return skills, byRef
}

func (h *bindHarness) eventTypesAfter(seq int64) []string {
	var types []string
	for _, ev := range h.eng.EventsAfter(seq, 100) {
		types = append(types, ev.Type)
	}
	return types
}

func (h *bindHarness) unchangedSince(seq int64, label string) {
	h.t.Helper()
	if h.eng.LastSeq() != seq {
		h.t.Fatalf("%s wrote events: %v", label, h.eventTypesAfter(seq))
	}
}

func TestDispatcherSetSkillRefRegistersAndBinds(t *testing.T) {
	h := newBindHarness(t, "", "")
	file, _ := os.ReadFile(h.config)
	before := h.eng.LastSeq()
	out, code := h.set("owner", "build", "--skill", "acme/skills//review@main")
	if code != 0 {
		t.Fatalf("bind exit %d: %s", code, out)
	}
	for _, want := range []string{"registered skill review: acme/skills//review", "commit  " + h.head, "digest  sha256:", "scripts none", "dispatcher default/build: applied"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
	if types := h.eventTypesAfter(before); strings.Join(types, ",") != flow.EvDispatcherSet+","+flow.EvSkillRegistered {
		t.Fatalf("one command should record bind and registration together: %v", types)
	}
	skills, byRef := h.registry()
	pin := skills["review"]
	if !skill.ValidCommit(pin.Commit) || pin.Commit != h.head || !skill.ValidDigest(pin.Digest) || !byRef["review"] {
		t.Fatalf("registry %+v %v", skills, byRef)
	}
	if d := h.dispatcher("build"); d.Skill != "review" || d.SkillPin != pin {
		t.Fatalf("dispatcher %+v", d)
	}
	if _, err := h.st.GetSkillBlob(t.Context(), pin.Digest); err != nil {
		t.Fatal("registered pin has no verified blob:", err)
	}
	if list, code := h.run("owner", "", false, "skill", "list"); code != 0 || !strings.Contains(list, "review") || !strings.Contains(list, pin.Digest) {
		t.Fatalf("skill list exit %d: %s", code, list)
	}
	if after, _ := os.ReadFile(h.config); !bytes.Equal(after, file) {
		t.Fatal("one-step binding edited the instance file")
	}
	if out, code := h.set("owner", "build", "--concurrency", "2"); code != 0 {
		t.Fatalf("tuning a reference-bound dispatcher exit %d: %s", code, out)
	}
}

func TestDispatcherSetSkillRefAlreadyRegistered(t *testing.T) {
	h := newBindHarness(t, "", "")
	if out, code := h.set("owner", "build", "--skill", "acme/skills//review@main"); code != 0 {
		t.Fatalf("bind exit %d: %s", code, out)
	}
	skills, _ := h.registry()
	seq := h.eng.LastSeq()
	out, code := h.set("owner", "build", "--skill", "acme/skills//review@"+h.head)
	if code != 0 || !strings.Contains(out, "skill review is already registered at "+h.head+"; the registry is unchanged") || !strings.Contains(out, "nothing else changed") {
		t.Fatalf("same-commit rebind exit %d: %s", code, out)
	}
	h.unchangedSince(seq, "same-commit rebind")

	out, code = h.set("owner", "deploy", "--skill", "acme/skills//review@main")
	if code != 0 || !strings.Contains(out, "already registered") || !strings.Contains(out, "dispatcher default/deploy: applied") {
		t.Fatalf("second dispatcher exit %d: %s", code, out)
	}
	if types := h.eventTypesAfter(seq); len(types) != 1 || types[0] != flow.EvDispatcherSet {
		t.Fatalf("binding a registered pin must only bind: %v", types)
	}
	if after, _ := h.registry(); after["review"] != skills["review"] || len(after) != 1 {
		t.Fatalf("registry changed: %+v", after)
	}
	if h.dispatcher("deploy").SkillPin != skills["review"] {
		t.Fatal("second dispatcher not bound to the registered pin")
	}
}

func TestDispatcherSetSkillRefSourceAndRefErrors(t *testing.T) {
	h := newBindHarness(t, "", "")
	for _, tc := range []struct{ ref, want string }{
		{"other/skills//review@main", `skill source "other/skills" is not allowlisted in skill_sources`},
		{"acme/skills//review@missing", "skill ref missing was not found in acme/skills"},
		{"acme/skills//tools@main", "sandboxed skill requires sandboxed: true"},
		{"acme/skills//review@-bad", `invalid skill ref "-bad"`},
	} {
		seq := h.eng.LastSeq()
		out, code := h.set("owner", "build", "--skill", tc.ref)
		if code == 0 || !strings.Contains(out, tc.want) {
			t.Fatalf("%s: exit %d: %s", tc.ref, code, out)
		}
		h.unchangedSince(seq, tc.ref)
		if skills, _ := h.registry(); len(skills) != 0 {
			t.Fatalf("%s registered a pin: %+v", tc.ref, skills)
		}
		if d := h.dispatcher("build"); d.Skill != "" || d.SkillPin != (flow.SkillPin{}) {
			t.Fatalf("%s bound the dispatcher: %+v", tc.ref, d)
		}
	}

	prefixed := newBindHarness(t, `{"repo": "acme/skills", "url": %q, "path_prefix": "review"}`, "")
	seq := prefixed.eng.LastSeq()
	if out, code := prefixed.set("owner", "build", "--skill", "acme/skills//docs@main"); code == 0 || !strings.Contains(out, "outside the source's path_prefix") {
		t.Fatalf("path outside prefix exit %d: %s", code, out)
	}
	prefixed.unchangedSince(seq, "path outside prefix")
}

func TestDispatcherSetSkillRefMovedRefAsksFirst(t *testing.T) {
	h := newBindHarness(t, "", "")
	if out, code := h.set("owner", "build", "--skill", "acme/skills//review@main"); code != 0 {
		t.Fatalf("bind exit %d: %s", code, out)
	}
	first := h.head
	second := h.repo.commit(map[string]string{"review/SKILL.md": "new guidance\n", "docs/SKILL.md": "changed docs\n"})
	args := []string{"dispatcher", "set", "default", "build", "--skill", "acme/skills//review@main"}
	seq := h.eng.LastSeq()

	out, code := h.run("owner", "", false, args...)
	if code == 0 || !strings.Contains(out, "rerun with --yes") || !strings.Contains(out, "+new guidance") {
		t.Fatalf("moved ref without a terminal exit %d: %s", code, out)
	}
	h.unchangedSince(seq, "unconfirmed moved ref")

	out, code = h.run("owner", "n\n", true, args...)
	diff := strings.Index(out, "diff "+first+".."+second+" (acme/skills//review)")
	if code == 0 || diff < 0 || !strings.Contains(out, "-old guidance") || !strings.Contains(out, "+new guidance") || strings.Contains(out, "changed docs") ||
		!strings.Contains(out, "re-pin of skill review to "+second+" not confirmed; nothing changed") {
		t.Fatalf("declined moved ref exit %d: %s", code, out)
	}
	h.unchangedSince(seq, "declined moved ref")
	if skills, _ := h.registry(); skills["review"].Commit != first || h.dispatcher("build").SkillPin.Commit != first {
		t.Fatal("decline changed the pin")
	}

	out, code = h.run("owner", "y\n", true, args...)
	if code != 0 || !strings.Contains(out, "re-pinned skill review: acme/skills//review from "+first) || !strings.Contains(out, "commit  "+second) || strings.Index(out, "+new guidance") > strings.Index(out, "re-pinned") {
		t.Fatalf("confirmed moved ref exit %d: %s", code, out)
	}
	if types := h.eventTypesAfter(seq); strings.Join(types, ",") != flow.EvDispatcherSet+","+flow.EvSkillUpdated {
		t.Fatalf("confirmed re-pin events %v", types)
	}
	if skills, _ := h.registry(); skills["review"].Commit != second || h.dispatcher("build").SkillPin.Commit != second {
		t.Fatal("confirmation did not re-pin")
	}

	declared := flow.SkillPin{Name: "docs", Repo: "acme/skills", SourceURL: h.repo.url(), Path: "docs", Commit: first, Digest: "sha256:" + strings.Repeat("d", 64), Scripts: "none"}
	if _, err := h.eng.ReconcileSkills(flow.WithInstanceConfig(t.Context()), "example", map[string]flow.SkillPin{"docs": declared}); err != nil {
		t.Fatal(err)
	}
	seq = h.eng.LastSeq()
	if out, code := h.run("owner", "y\n", true, "dispatcher", "set", "default", "deploy", "--skill", "acme/skills//docs@main", "--yes"); code == 0 || !strings.Contains(out, `skill "docs" is declared in the instance file`) || !strings.Contains(out, "skill update") {
		t.Fatalf("moved file-declared skill exit %d: %s", code, out)
	}
	h.unchangedSince(seq, "moved file-declared skill")
}

func TestDispatcherSetSkillRefAuthority(t *testing.T) {
	h := newBindHarness(t, "", "")
	seq := h.eng.LastSeq()
	out, code := h.set("stranger", "build", "--skill", "acme/skills//review@main")
	if code == 0 || !strings.Contains(out, "workstream management requires an owner or operator") {
		t.Fatalf("stranger exit %d: %s", code, out)
	}
	h.unchangedSince(seq, "stranger")
	if digests, err := h.st.SkillBlobDigests(t.Context()); err != nil || len(digests) != 0 {
		t.Fatal("a refused person caused a fetch", digests, err)
	}
	if out, code := h.set("operator", "build", "--skill", "acme/skills//review@main"); code != 0 || !strings.Contains(out, "registered skill review") {
		t.Fatalf("operator exit %d: %s", code, out)
	}
}

func TestDispatcherSetSkillCatalogNameChecksSourcesBeforeFetch(t *testing.T) {
	script, marker := writeResolver(t, "acme/skills//review@main")
	h := newBindHarness(t, "", fmt.Sprintf(",\n  \"skill_resolver\": {\"command\": [%q]}", script))
	out, code := h.set("owner", "build", "--skill", "catalog-review", "--config", h.config)
	if code != 0 || !strings.Contains(out, "skill_resolver: catalog-review -> acme/skills//review@main") || !strings.Contains(out, "registered skill review") || !strings.Contains(out, "commit  "+h.head) {
		t.Fatalf("catalog bind exit %d: %s", code, out)
	}
	if query, err := os.ReadFile(marker); err != nil || string(query) != "catalog-review" {
		t.Fatal("resolver did not receive METRONOME_SKILL_QUERY", string(query), err)
	}
	if h.dispatcher("build").SkillPin.Commit != h.head {
		t.Fatal("catalog name did not bind")
	}

	script, marker = writeResolver(t, "other/skills//review@main")
	refused := newBindHarness(t, "", fmt.Sprintf(",\n  \"skill_resolver\": {\"command\": [%q]}", script))
	seq := refused.eng.LastSeq()
	out, code = refused.set("owner", "build", "--skill", "catalog-review", "--config", refused.config)
	if code == 0 || !strings.Contains(out, `skill source "other/skills" is not allowlisted`) {
		t.Fatalf("unlisted resolver output exit %d: %s", code, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("resolver was not invoked", err)
	}
	if len(refused.posts) != 0 {
		t.Fatalf("an unlisted resolver result reached the server: %v", refused.posts)
	}
	refused.unchangedSince(seq, "unlisted resolver output")

	if out, code := refused.set("owner", "build", "--skill", "catalog-review"); code == 0 || !strings.Contains(out, "pass --config FILE") {
		t.Fatalf("catalog name without --config exit %d: %s", code, out)
	}
}

func TestDispatcherSetSkillJSONKeepsStdoutPure(t *testing.T) {
	decode := func(t *testing.T, stdout *bytes.Buffer) flow.Result {
		t.Helper()
		var result flow.Result
		dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
		if err := dec.Decode(&result); err != nil {
			t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
		}
		if _, err := dec.Token(); err != io.EOF {
			t.Fatalf("stdout carries more than the JSON result:\n%s", stdout)
		}
		return result
	}

	script, _ := writeResolver(t, "acme/skills//review@main")
	h := newBindHarness(t, "", fmt.Sprintf(",\n  \"skill_resolver\": {\"command\": [%q]}", script))
	var stdout, stderr bytes.Buffer
	if code := h.runTo(&stdout, &stderr, "owner", "", false, "dispatcher", "set", "default", "build", "--skill", "catalog-review", "--config", h.config, "--json"); code != 0 {
		t.Fatalf("catalog bind exit %d: %s%s", code, stdout.String(), stderr.String())
	}
	result := decode(t, &stdout)
	if result.Skill == nil || result.Skill.Outcome != flow.SkillBindingRegistered || result.Skill.Pin.Commit != h.head {
		t.Fatalf("catalog bind result %+v", result.Skill)
	}
	if !strings.Contains(stderr.String(), "skill_resolver: catalog-review -> acme/skills//review@main") {
		t.Fatalf("resolver line missing from stderr: %s", stderr.String())
	}

	first := h.head
	second := h.repo.commit(map[string]string{"review/SKILL.md": "new guidance\n"})
	stdout.Reset()
	stderr.Reset()
	if code := h.runTo(&stdout, &stderr, "owner", "", false, "dispatcher", "set", "default", "build", "--skill", "acme/skills//review@main", "--yes", "--json"); code != 0 {
		t.Fatalf("moved ref exit %d: %s%s", code, stdout.String(), stderr.String())
	}
	result = decode(t, &stdout)
	if result.Skill == nil || result.Skill.Outcome != flow.SkillBindingUpdated || result.Skill.OldCommit != first || result.Skill.Pin.Commit != second {
		t.Fatalf("moved ref result %+v", result.Skill)
	}
	if !strings.Contains(stderr.String(), "diff "+first+".."+second) || !strings.Contains(stderr.String(), "+new guidance") {
		t.Fatalf("moved-ref diff missing from stderr: %s", stderr.String())
	}
}
