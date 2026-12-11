package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

type refSkillAdmin struct {
	commit string
	calls  int
}

func (s *refSkillAdmin) ResolveSkillRef(_ context.Context, ref string) (api.SkillRefResolution, error) {
	s.calls++
	if !strings.HasPrefix(ref, "acme/skills//") {
		return api.SkillRefResolution{}, &flow.Error{Code: flow.CodeInvalid, Message: "skill source is not allowlisted in skill_sources"}
	}
	path, name, _ := strings.Cut(strings.TrimPrefix(ref, "acme/skills//"), "@")
	return api.SkillRefResolution{Repo: "acme/skills", Path: path, Ref: name, SourceURL: "https://github.com/acme/skills.git", Commit: s.commit}, nil
}

func (s *refSkillAdmin) PinSkill(_ context.Context, req api.SkillPinRequest) (api.SkillPinResponse, error) {
	s.calls++
	return api.SkillPinResponse{Repo: req.Repo, Path: req.Path, Ref: req.Ref, SourceURL: "https://github.com/acme/skills.git", Commit: req.Ref, Digest: "sha256:" + strings.Repeat(req.Ref[:1], 64)}, nil
}

func (s *refSkillAdmin) DiffSkill(_ context.Context, req api.SkillDiffRequest) (api.SkillDiffResponse, error) {
	s.calls++
	return api.SkillDiffResponse{OldCommit: req.OldCommit, NewCommit: req.Ref, Diff: "-old guidance\n+new guidance\n"}, nil
}

func (s *refSkillAdmin) VerifySkills(context.Context, []flow.SkillReference) (api.SkillVerifyResponse, error) {
	return api.SkillVerifyResponse{}, nil
}

type skillRefServer struct {
	t     *testing.T
	eng   *flow.Engine
	svc   *api.Service
	admin *refSkillAdmin
	token string
}

func newSkillRefServer(t *testing.T) *skillRefServer {
	t.Helper()
	ctx := t.Context()
	storage := store.NewMemory()
	config := flow.DefaultConfig()
	config.Operators = []string{"operator"}
	registry, err := (instance.Config{Commands: []instance.RegisteredCommand{{Name: "worker", Kind: "dispatch", Command: []string{"true"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	config.Loops = registry
	config.Skills = instance.Config{SkillSources: []instance.SkillSource{{Repo: "acme/skills"}}}
	eng, err := flow.NewEngine(ctx, config, storage, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SeedOwners(ctx, "operator", map[string][]string{"default": {"owner"}}); err != nil {
		t.Fatal(err)
	}
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "build", "worker", "runner"
	if _, err := eng.AddDispatcher(ctx, "owner", "", "default", spec); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncBacklog(ctx, "owner", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}); err != nil {
		t.Fatal(err)
	}
	claim, err := eng.ClaimPlan(ctx, "owner", "", "runner", "default", "I1")
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{"owner-login": "owner", "operator-login": "operator", "reader-login": "reader"}})
	admin := &refSkillAdmin{commit: strings.Repeat("a", 40)}
	svc.SkillAdmin(admin)
	svc.Ready(eng, storage)
	return &skillRefServer{t: t, eng: eng, svc: svc, admin: admin, token: claim.RunToken}
}

func (s *skillRefServer) post(path, token, body string, want int) string {
	s.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/workstreams/default/dispatchers/build"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	s.svc.ServeHTTP(res, req)
	if res.Code != want {
		s.t.Fatalf("POST %s as %s: got %d, want %d: %s", path, token, res.Code, want, res.Body)
	}
	return res.Body.String()
}

func (s *skillRefServer) postKey(key, body string, want int) flow.Result {
	s.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/workstreams/default/dispatchers/build", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer owner-login")
	req.Header.Set(api.HeaderRequestID, key)
	res := httptest.NewRecorder()
	s.svc.ServeHTTP(res, req)
	if res.Code != want {
		s.t.Fatalf("POST with key %s: got %d, want %d: %s", key, res.Code, want, res.Body)
	}
	var result flow.Result
	if want == http.StatusOK {
		if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil {
			s.t.Fatal(err)
		}
	}
	return result
}

func (s *skillRefServer) refusesBeforeFetch(token string) {
	s.t.Helper()
	before := s.eng.LastSeq()
	ref := `{"skill_ref":"acme/skills//review@main"}`
	s.post("/skill-preview", token, ref, http.StatusForbidden)
	s.post("", token, ref, http.StatusForbidden)
	s.post("", token, `{"skill_ref":"acme/skills//review@main","skill_commit":"`+strings.Repeat("a", 40)+`"}`, http.StatusForbidden)
	if s.admin.calls != 0 {
		s.t.Fatalf("%s reached skill resolution or fetch (%d calls)", token, s.admin.calls)
	}
	if s.eng.LastSeq() != before {
		s.t.Fatalf("%s changed state", token)
	}
}

func TestDispatcherSkillRefRefusesNonOwner(t *testing.T) {
	s := newSkillRefServer(t)
	s.refusesBeforeFetch("reader-login")
	s.post("", "owner-login", `{"skill_ref":"acme/skills//review@main"}`, http.StatusOK)
}

func TestDispatcherSkillRefRefusesRunToken(t *testing.T) {
	s := newSkillRefServer(t)
	s.refusesBeforeFetch(s.token)
	s.post("", "operator-login", `{"skill_ref":"acme/skills//review@main"}`, http.StatusOK)
}

func TestDispatcherSkillRefAPIEnforcesRules(t *testing.T) {
	s := newSkillRefServer(t)
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	ref := `{"skill_ref":"acme/skills//review@main"}`
	var preview api.DispatcherSkillPreview
	if err := json.Unmarshal([]byte(s.post("/skill-preview", "owner-login", ref, http.StatusOK)), &preview); err != nil || preview.Status != api.SkillRefNew || preview.Name != "review" || preview.Commit != first {
		t.Fatalf("new preview %+v %v", preview, err)
	}
	var result flow.Result
	if err := json.Unmarshal([]byte(s.post("", "owner-login", ref, http.StatusOK)), &result); err != nil || result.Skill == nil || result.Skill.Outcome != flow.SkillBindingRegistered || result.Skill.Pin.Commit != first {
		t.Fatalf("register result %+v %v", result.Skill, err)
	}

	s.admin.commit = second
	before := s.eng.LastSeq()
	if body := s.post("", "owner-login", ref, http.StatusConflict); !strings.Contains(body, "review the diff and confirm the new commit; nothing changed") {
		t.Fatal(body)
	}
	if body := s.post("", "owner-login", `{"skill_ref":"acme/skills//review@main","skill_commit":"`+first+`"}`, http.StatusConflict); !strings.Contains(body, "not the reviewed") {
		t.Fatal(body)
	}
	if err := json.Unmarshal([]byte(s.post("/skill-preview", "owner-login", ref, http.StatusOK)), &preview); err != nil || preview.Status != api.SkillRefMoved || preview.OldCommit != first || preview.Commit != second || !strings.Contains(preview.Diff, "+new guidance") {
		t.Fatalf("moved preview %+v %v", preview, err)
	}
	if s.eng.LastSeq() != before {
		t.Fatal("an unconfirmed moved ref changed state")
	}
	result = flow.Result{}
	if err := json.Unmarshal([]byte(s.post("", "owner-login", `{"skill_ref":"acme/skills//review@main","skill_commit":"`+second+`"}`, http.StatusOK)), &result); err != nil || result.Skill.Outcome != flow.SkillBindingUpdated || result.Skill.OldCommit != first {
		t.Fatalf("confirmed re-pin %+v %v", result.Skill, err)
	}

	before = s.eng.LastSeq()
	s.post("", "owner-login", `{"skill_ref":"other/skills//review@main"}`, http.StatusBadRequest)
	s.post("", "owner-login", `{"skill":"review","skill_ref":"acme/skills//review@main"}`, http.StatusBadRequest)
	s.post("", "owner-login", `{"skill_commit":"`+second+`"}`, http.StatusBadRequest)
	if s.eng.LastSeq() != before {
		t.Fatal("a refused request changed state")
	}
}

func TestDispatcherSkillRefMovesADispatcherLeftBehindTheRegistry(t *testing.T) {
	s := newSkillRefServer(t)
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "ship", "worker", "runner"
	if _, err := s.eng.AddDispatcher(t.Context(), "owner", "", "default", spec); err != nil {
		t.Fatal(err)
	}
	ref := `{"skill_ref":"acme/skills//review@main"}`
	s.post("", "owner-login", ref, http.StatusOK)
	s.admin.commit = second
	req := httptest.NewRequest(http.MethodPost, "/v1/workstreams/default/dispatchers/ship", strings.NewReader(`{"skill_ref":"acme/skills//review@main","skill_commit":"`+second+`"}`))
	req.Header.Set("Authorization", "Bearer owner-login")
	res := httptest.NewRecorder()
	s.svc.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("re-pin through ship: %d %s", res.Code, res.Body)
	}
	pins := func() (registry, build string) {
		s.eng.View(func(st *flow.State) {
			registry, build = st.Skills["review"].Commit, st.Workstreams["default"].Dispatchers["build"].SkillPin.Commit
		})
		return
	}
	if registry, build := pins(); registry != second || build != first {
		t.Fatalf("setup: registry %s build %s", registry, build)
	}

	var preview api.DispatcherSkillPreview
	if err := json.Unmarshal([]byte(s.post("/skill-preview", "owner-login", ref, http.StatusOK)), &preview); err != nil || preview.Status != api.SkillRefMoved || preview.Name != "review" || preview.OldCommit != first || preview.Commit != second || !strings.Contains(preview.Diff, "+new guidance") {
		t.Fatalf("preview for a dispatcher behind the registry %+v %v", preview, err)
	}
	before := s.eng.LastSeq()
	if body := s.post("", "owner-login", ref, http.StatusConflict); !strings.Contains(body, "review the diff and confirm the new commit") {
		t.Fatal(body)
	}
	if registry, build := pins(); s.eng.LastSeq() != before || registry != second || build != first {
		t.Fatal("an unconfirmed move changed state")
	}
	var result flow.Result
	if err := json.Unmarshal([]byte(s.post("", "owner-login", `{"skill_ref":"acme/skills//review@main","skill_commit":"`+second+`"}`, http.StatusOK)), &result); err != nil || result.Skill == nil || result.Skill.Outcome != flow.SkillBindingBound {
		t.Fatalf("confirmed move %+v %v", result.Skill, err)
	}
	if registry, build := pins(); registry != second || build != second {
		t.Fatalf("confirmed move: registry %s build %s", registry, build)
	}
	preview = api.DispatcherSkillPreview{}
	if err := json.Unmarshal([]byte(s.post("/skill-preview", "owner-login", ref, http.StatusOK)), &preview); err != nil || preview.Status != api.SkillRefRegistered || preview.OldCommit != "" {
		t.Fatalf("preview once bound at the resolved commit %+v %v", preview, err)
	}
}

func TestDispatcherSkillRefRetryReplaysAfterTheRefMoves(t *testing.T) {
	s := newSkillRefServer(t)
	first, second, third := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	ref := `{"skill_ref":"acme/skills//review@main"}`
	confirm := func(commit string) string {
		return `{"skill_ref":"acme/skills//review@main","skill_commit":"` + commit + `"}`
	}
	if result := s.postKey("bind-1", ref, http.StatusOK); result.Duplicate || result.Skill.Outcome != flow.SkillBindingRegistered || result.Skill.Pin.Commit != first {
		t.Fatalf("register %+v", result.Skill)
	}

	s.admin.commit = second
	before, calls := s.eng.LastSeq(), s.admin.calls
	for _, body := range []string{ref, confirm(first)} {
		result := s.postKey("bind-1", body, http.StatusOK)
		if !result.Duplicate || result.Skill == nil || result.Skill.Outcome != flow.SkillBindingRegistered || result.Skill.Pin.Commit != first {
			t.Fatalf("retry of the register after the ref moved %+v %+v", result, result.Skill)
		}
	}
	if s.eng.LastSeq() != before || s.admin.calls != calls {
		t.Fatalf("a retry changed state or reached skill resolution (%d calls)", s.admin.calls-calls)
	}
	if body := s.post("", "owner-login", ref, http.StatusConflict); !strings.Contains(body, "review the diff and confirm the new commit; nothing changed") {
		t.Fatal(body)
	}

	if result := s.postKey("bind-2", confirm(second), http.StatusOK); result.Skill.Outcome != flow.SkillBindingUpdated || result.Skill.OldCommit != first || result.Skill.Pin.Commit != second {
		t.Fatalf("confirmed re-pin %+v", result.Skill)
	}
	s.admin.commit = third
	before = s.eng.LastSeq()
	result := s.postKey("bind-2", confirm(second), http.StatusOK)
	if !result.Duplicate || result.Skill.Outcome != flow.SkillBindingUpdated || result.Skill.OldCommit != first || result.Skill.Pin.Commit != second {
		t.Fatalf("retry of the confirmed re-pin after the ref moved %+v", result.Skill)
	}
	if s.eng.LastSeq() != before {
		t.Fatal("a retry changed state")
	}
	if body := s.post("", "owner-login", confirm(second), http.StatusConflict); !strings.Contains(body, "not the reviewed") {
		t.Fatal(body)
	}
	s.eng.View(func(st *flow.State) {
		if got := st.Workstreams["default"].Dispatchers["build"].SkillPin.Commit; got != second {
			t.Fatalf("dispatcher pin %s", got)
		}
	})
}

func TestDispatcherSkillRefRebindAtOwnCommitKeepsTheSharedEntry(t *testing.T) {
	s := newSkillRefServer(t)
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "ship", "worker", "runner"
	if _, err := s.eng.AddDispatcher(t.Context(), "owner", "", "default", spec); err != nil {
		t.Fatal(err)
	}
	ref := `{"skill_ref":"acme/skills//review@main"}`
	s.post("", "owner-login", ref, http.StatusOK)
	s.admin.commit = second
	req := httptest.NewRequest(http.MethodPost, "/v1/workstreams/default/dispatchers/ship", strings.NewReader(`{"skill_ref":"acme/skills//review@main","skill_commit":"`+second+`"}`))
	req.Header.Set("Authorization", "Bearer owner-login")
	res := httptest.NewRecorder()
	s.svc.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("re-pin through ship: %d %s", res.Code, res.Body)
	}
	pins := func() (registry, build string) {
		s.eng.View(func(st *flow.State) {
			registry, build = st.Skills["review"].Commit, st.Workstreams["default"].Dispatchers["build"].SkillPin.Commit
		})
		return
	}
	if registry, build := pins(); registry != second || build != first {
		t.Fatalf("setup: registry %s build %s", registry, build)
	}

	s.admin.commit = first
	var preview api.DispatcherSkillPreview
	if err := json.Unmarshal([]byte(s.post("/skill-preview", "owner-login", ref, http.StatusOK)), &preview); err != nil || preview.Status != api.SkillRefRegistered || preview.Name != "review" || preview.OldCommit != "" || preview.Diff != "" {
		t.Fatalf("preview at the dispatcher's own commit %+v %v", preview, err)
	}
	for _, body := range []string{ref, `{"skill_ref":"acme/skills//review@main","skill_commit":"` + first + `"}`, `{"skill_ref":"acme/skills//review@main","concurrency":2}`} {
		var result flow.Result
		if err := json.Unmarshal([]byte(s.post("", "owner-login", body, http.StatusOK)), &result); err != nil || result.Skill == nil || result.Skill.Outcome != flow.SkillBindingBound || result.Skill.Pin.Commit != first {
			t.Fatalf("rebind at own commit %s: %+v %v", body, result.Skill, err)
		}
		if registry, build := pins(); registry != second || build != first {
			t.Fatalf("rebind at own commit %s: registry %s build %s", body, registry, build)
		}
	}
	s.eng.View(func(st *flow.State) {
		if got := st.Workstreams["default"].Dispatchers["build"].Concurrency; got != 2 {
			t.Fatalf("concurrency %d", got)
		}
	})
}

func TestDispatcherSkillRefRejectsARequestIDUsedForAnotherCommand(t *testing.T) {
	s := newSkillRefServer(t)
	ref := `{"skill_ref":"acme/skills//review@main"}`
	s.postKey("bind-1", ref, http.StatusOK)
	if result := s.postKey("tune-1", `{"concurrency":2}`, http.StatusOK); result.Duplicate {
		t.Fatalf("tune %+v", result)
	}
	before := s.eng.LastSeq()
	req := httptest.NewRequest(http.MethodPost, "/v1/workstreams/default/dispatchers/build", strings.NewReader(ref))
	req.Header.Set("Authorization", "Bearer owner-login")
	req.Header.Set(api.HeaderRequestID, "tune-1")
	res := httptest.NewRecorder()
	s.svc.ServeHTTP(res, req)
	if res.Code != http.StatusConflict || !strings.Contains(res.Body.String(), "request ID tune-1 was used for a different command") {
		t.Fatalf("reused tune key with skill_ref: %d %s", res.Code, res.Body)
	}
	if s.eng.LastSeq() != before {
		t.Fatal("a rejected retry changed state")
	}
	if result := s.postKey("bind-1", ref, http.StatusOK); !result.Duplicate || result.Skill == nil || result.Skill.Outcome != flow.SkillBindingRegistered {
		t.Fatalf("retry of the original bind %+v", result.Skill)
	}
}
