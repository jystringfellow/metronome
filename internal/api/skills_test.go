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

func TestDispatcherSkillAuthorization(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	policy := instance.Config{Commands: []instance.RegisteredCommand{{Name: "worker", Kind: "dispatch", Command: []string{"true"}}}, SkillSources: []instance.SkillSource{{Repo: "acme/skills"}}, Skills: []instance.SkillEntry{{Name: "review", Repo: "acme/skills", Path: "review", Commit: strings.Repeat("a", 40), Digest: "sha256:" + strings.Repeat("b", 64), Scripts: "sandboxed"}}}
	registry, err := policy.LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Loops, cfg.Skills = registry, policy
	eng, err := flow.NewEngine(ctx, cfg, storage, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = eng.SeedOwners(ctx, "operator", map[string][]string{"default": {"owner"}}); err != nil {
		t.Fatal(err)
	}
	if _, err = eng.SyncBacklog(ctx, "owner", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}); err != nil {
		t.Fatal(err)
	}
	claim, err := eng.ClaimPlan(ctx, "owner", "", "runner", "default", "I1")
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{"owner-login": "owner", "operator-login": "operator", "reader-login": "reader"}})
	svc.Ready(eng, storage)
	post := func(token, path string, body any, want int) {
		t.Helper()
		encoded, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(encoded)))
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		before := eng.LastSeq()
		svc.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("status %d want %d: %s", res.Code, want, res.Body)
		}
		if want == 403 && eng.LastSeq() != before {
			t.Fatal("denied write emitted events")
		}
	}
	for _, token := range []string{"reader-login", claim.RunToken, "owner-login", "operator-login"} {
		want := 200
		if token == "reader-login" || token == claim.RunToken {
			want = 403
		}
		spec := flow.DefaultDispatcherSpec()
		spec.Name, spec.Runner, spec.Command, spec.Skill = "build", "runner", "worker", "review"
		spec.Sandboxed = true
		if token == "operator-login" {
			spec.Name = "other"
		}
		post(token, "/v1/workstreams/default/dispatchers", spec, want)
		post(token, "/v1/workstreams/default/dispatchers/"+spec.Name, map[string]any{"skill": "", "sandboxed": false}, want)
	}
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Runner, spec.Command, spec.Skill = "unsafe", "runner", "worker", "review"
	post("owner-login", "/v1/workstreams/default/dispatchers", spec, 400)
	spec.Skill = "unknown"
	spec.Sandboxed = true
	post("owner-login", "/v1/workstreams/default/dispatchers", spec, 400)
}

type stubSkillAdmin struct{ calls int }

func (s *stubSkillAdmin) ResolveSkillRef(context.Context, string) (api.SkillRefResolution, error) {
	s.calls++
	return api.SkillRefResolution{}, nil
}
func (s *stubSkillAdmin) PinSkill(context.Context, api.SkillPinRequest) (api.SkillPinResponse, error) {
	s.calls++
	return api.SkillPinResponse{}, nil
}
func (s *stubSkillAdmin) DiffSkill(context.Context, api.SkillDiffRequest) (api.SkillDiffResponse, error) {
	s.calls++
	return api.SkillDiffResponse{}, nil
}
func (s *stubSkillAdmin) VerifySkills(_ context.Context, refs []flow.SkillReference) (api.SkillVerifyResponse, error) {
	s.calls++
	return api.SkillVerifyResponse{Referenced: len(refs)}, nil
}

func TestSkillAdminRequiresOperator(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	eng, err := flow.NewEngine(ctx, cfg, storage, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = eng.SyncBacklog(ctx, "owner", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}); err != nil {
		t.Fatal(err)
	}
	claim, err := eng.ClaimPlan(ctx, "owner", "", "runner", "default", "I1")
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{"operator-login": "operator", "reader-login": "reader"}})
	admin := &stubSkillAdmin{}
	svc.SkillAdmin(admin)
	svc.Ready(eng, storage)
	do := func(token, method, path, body string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		svc.ServeHTTP(res, req)
		return res.Code
	}
	for _, path := range []string{"/v1/skills/pin", "/v1/skills/diff", "/v1/skills/verify"} {
		for _, token := range []string{"reader-login", claim.RunToken} {
			if code := do(token, http.MethodPost, path, "{}"); code != http.StatusForbidden {
				t.Fatalf("%s with %s: %d", path, token, code)
			}
		}
		if code := do("operator-login", http.MethodPost, path, "{}"); code != http.StatusOK {
			t.Fatalf("%s as operator: %d", path, code)
		}
	}
	if admin.calls != 3 {
		t.Fatal("admin calls", admin.calls)
	}
	if code := do("reader-login", http.MethodGet, "/v1/skills", ""); code != http.StatusOK {
		t.Fatal("registry list", code)
	}
}
