package cli_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpSkillAdmin struct{ commit string }

func (s *mcpSkillAdmin) ResolveSkillRef(_ context.Context, ref string) (api.SkillRefResolution, error) {
	if !strings.HasPrefix(ref, "acme/skills//") {
		return api.SkillRefResolution{}, &flow.Error{Code: flow.CodeInvalid, Message: "skill source is not allowlisted in skill_sources"}
	}
	path, name, _ := strings.Cut(strings.TrimPrefix(ref, "acme/skills//"), "@")
	return api.SkillRefResolution{Repo: "acme/skills", Path: path, Ref: name, SourceURL: "https://github.com/acme/skills.git", Commit: s.commit}, nil
}

func (s *mcpSkillAdmin) PinSkill(_ context.Context, req api.SkillPinRequest) (api.SkillPinResponse, error) {
	return api.SkillPinResponse{Repo: req.Repo, Path: req.Path, Ref: req.Ref, SourceURL: "https://github.com/acme/skills.git", Commit: req.Ref, Digest: "sha256:" + strings.Repeat(req.Ref[:1], 64)}, nil
}

func (s *mcpSkillAdmin) DiffSkill(_ context.Context, req api.SkillDiffRequest) (api.SkillDiffResponse, error) {
	return api.SkillDiffResponse{OldCommit: req.OldCommit, NewCommit: req.Ref, Diff: "-old guidance\n+new guidance\n"}, nil
}

func (s *mcpSkillAdmin) VerifySkills(context.Context, []flow.SkillReference) (api.SkillVerifyResponse, error) {
	return api.SkillVerifyResponse{}, nil
}

func TestMCPSetDispatcherBindsSkillByReference(t *testing.T) {
	config := flow.DefaultConfig()
	config.Operators = []string{"operator"}
	registry, err := (instance.Config{Commands: []instance.RegisteredCommand{{Name: "worker", Kind: "dispatch", Command: []string{"true"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	config.Loops = registry
	config.Skills = instance.Config{SkillSources: []instance.SkillSource{{Repo: "acme/skills"}}}
	storage := store.NewMemory()
	engine, err := flow.NewEngine(t.Context(), config, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	mustDispatch(t)(engine.SeedOwners(t.Context(), "operator", map[string][]string{"default": {"pat"}}))
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "build", "worker", "builder"
	mustDispatch(t)(engine.AddDispatcher(t.Context(), "pat", "", "default", spec))
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	admin := &mcpSkillAdmin{commit: first}
	service := api.NewService()
	service.SkillAdmin(admin)
	service.Ready(engine, storage)
	env := &env{t: t, http: &http.Client{Transport: handlerTransport{service}}, dir: t.TempDir()}
	pin := func() (flow.SkillPin, string) {
		var registered flow.SkillPin
		var bound string
		engine.View(func(st *flow.State) {
			registered = st.Skills["review"]
			bound = st.Workstreams["default"].Dispatchers["build"].SkillPin.Commit
		})
		return registered, bound
	}
	args := map[string]any{"workstream": "default", "name": "build", "skill_ref": "acme/skills//review@main"}

	var message string
	accept := func() *mcp.ElicitResult {
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}
	}
	peer := startMCPWith(t, env.deps(), confirmingClient(t, func(req *mcp.ElicitRequest) { message = req.Params.Message }, accept), mcpArgs("pat", "--write")...)
	out := peer.ok("set_dispatcher", args, nil)
	if !strings.Contains(message, "Skill: registers review from acme/skills//review@main at commit "+first) || !strings.Contains(message, "Changed: skill") {
		t.Fatalf("confirmation lacks the pin:\n%s", message)
	}
	if !strings.Contains(out, `"outcome":"registered"`) || !strings.Contains(out, first) {
		t.Fatalf("result lacks the pin: %s", out)
	}
	if registered, bound := pin(); registered.Commit != first || bound != first {
		t.Fatalf("registered %s bound %s", registered.Commit, bound)
	}

	admin.commit = second
	declined := startMCPWith(t, env.deps(), confirmingClient(t, func(req *mcp.ElicitRequest) { message = req.Params.Message }, func() *mcp.ElicitResult { return &mcp.ElicitResult{Action: "decline"} }), mcpArgs("pat", "--write")...)
	before := engine.LastSeq()
	text, _ := declined.call("set_dispatcher", args)
	if !strings.Contains(message, "Skill: re-pins review from "+first+" to "+second) || !strings.Contains(message, "+new guidance") || !strings.Contains(text, "declined") {
		t.Fatalf("moved ref confirmation:\n%s\nresult: %s", message, text)
	}
	if strings.Contains(message, "Changed: nothing") || !strings.Contains(message, "Changed: skill") {
		t.Fatalf("re-pinning the bound name did not list skill as changed:\n%s", message)
	}
	if engine.LastSeq() != before {
		t.Fatal("a declined re-pin changed state")
	}
	if registered, bound := pin(); registered.Commit != first || bound != first {
		t.Fatal("a declined re-pin moved the pin")
	}

	out = peer.ok("set_dispatcher", args, nil)
	if !strings.Contains(out, `"outcome":"updated"`) {
		t.Fatalf("confirmed re-pin: %s", out)
	}
	if registered, bound := pin(); registered.Commit != second || bound != second {
		t.Fatal("a confirmed re-pin did not move the pin")
	}
	peer.ok("set_dispatcher", args, nil)
	if !strings.Contains(message, "Changed: nothing") {
		t.Fatalf("binding the already bound pin listed a change:\n%s", message)
	}

	before = engine.LastSeq()
	peer.fails("set_dispatcher", map[string]any{"workstream": "default", "name": "build", "skill_ref": "other/skills//review@main"}, "not allowlisted")
	stranger := startMCPWith(t, env.deps(), confirmingClient(t, nil, accept), mcpArgs("sam", "--write")...)
	stranger.fails("set_dispatcher", args, "workstream management requires an owner or operator")
	if engine.LastSeq() != before {
		t.Fatal("a refused reference changed state")
	}
}
