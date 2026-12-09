package flow_test

import (
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func referencePin(commit string) flow.SkillPin {
	return flow.SkillPin{Name: "lint", Repo: "acme/skills", SourceURL: "https://github.com/acme/skills.git", Path: "lint", Commit: strings.Repeat(commit, 40), Digest: "sha256:" + strings.Repeat(commit, 64), Scripts: "none"}
}

func bindHarness(t *testing.T) *harness {
	t.Helper()
	policy := skillPolicy("none")
	h := newHarness(t, func(c *flow.Config) { c.Loops = loopTestPolicy{}; c.Skills = policy })
	h.ok(h.eng.SeedOwners(ctx(), "operator", map[string][]string{"default": {"owner"}}))
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "build", "worker", "runner"
	h.ok(h.eng.AddDispatcher(ctx(), "owner", "", "default", spec))
	return h
}

func TestBindDispatcherSkillRegistersAndSurvivesReconciliation(t *testing.T) {
	h := bindHarness(t)
	pin := referencePin("a")
	res := h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{}, pin, ""))
	wantEventTypes(t, res, flow.EvDispatcherSet, flow.EvSkillRegistered)
	if res.Skill == nil || res.Skill.Outcome != flow.SkillBindingRegistered || res.Skill.Pin != pin {
		t.Fatalf("binding %+v", res.Skill)
	}
	h.eng = h.reload()
	h.ok(h.eng.ReconcileSkills(flow.WithInstanceConfig(ctx()), "example", nil))
	h.eng.View(func(s *flow.State) {
		if s.Skills["lint"] != pin || !s.SkillsByReference["lint"] {
			t.Fatalf("reconciliation dropped a reference registration: %+v %v", s.Skills, s.SkillsByReference)
		}
		if d := s.Workstreams["default"].Dispatchers["build"]; d.Skill != "lint" || d.SkillPin != pin {
			t.Fatalf("dispatcher %+v", d)
		}
	})
	concurrency := 2
	tuned := h.ok(h.eng.SetDispatcher(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{Concurrency: &concurrency}))
	if len(tuned.Events) == 0 {
		t.Fatal("tuning a reference-bound dispatcher did not resolve its skill")
	}

	again := h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{}, pin, pin.Commit))
	if len(again.Events) != 0 || again.Skill.Outcome != flow.SkillBindingBound || again.Dispatcher.Outcome != "unchanged" {
		t.Fatalf("rebinding the same pin changed state: %+v %+v", again.Events, again.Skill)
	}

	_, err := h.eng.BindDispatcherSkill(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{}, referencePin("b"), "")
	wantCode(t, err, flow.CodeConflict)
	moved := h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{}, referencePin("b"), pin.Commit))
	wantEventTypes(t, moved, flow.EvDispatcherSet, flow.EvSkillUpdated)
	if moved.Skill.Outcome != flow.SkillBindingUpdated || moved.Skill.OldCommit != pin.Commit {
		t.Fatalf("moved binding %+v", moved.Skill)
	}

	declared := referencePin("b")
	h.ok(h.eng.ReconcileSkills(flow.WithInstanceConfig(ctx()), "example", map[string]flow.SkillPin{"lint": declared}))
	h.eng.View(func(s *flow.State) {
		if s.SkillsByReference["lint"] {
			t.Fatal("an instance-file declaration did not take over the entry")
		}
	})
	_, err = h.eng.BindDispatcherSkill(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{}, referencePin("c"), declared.Commit)
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.ReconcileSkills(flow.WithInstanceConfig(ctx()), "example", nil))
	h.eng.View(func(s *flow.State) {
		if _, ok := s.Skills["lint"]; ok {
			t.Fatal("a file-declared entry survived removal from the file")
		}
	})
}

func TestBindDispatcherSkillRefusals(t *testing.T) {
	h := bindHarness(t)
	before := h.eng.LastSeq()
	_, err := h.eng.BindDispatcherSkill(ctx(), "stranger", "", "default", "build", flow.DispatcherPatch{}, referencePin("a"), "")
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.BindDispatcherSkill(flow.WithRunGrant(ctx(), flow.RunGrant{}), "owner", "", "default", "build", flow.DispatcherPatch{}, referencePin("a"), "")
	wantCode(t, err, flow.CodeForbidden)
	wantCode(t, h.eng.CanManageWorkstream(ctx(), "stranger", "default"), flow.CodeForbidden)
	wantCode(t, h.eng.CanManageWorkstream(flow.WithRunGrant(ctx(), flow.RunGrant{}), "owner", "default"), flow.CodeForbidden)
	if err := h.eng.CanManageWorkstream(ctx(), "owner", "default"); err != nil {
		t.Fatal(err)
	}
	sandboxed := referencePin("a")
	sandboxed.Scripts = "sandboxed"
	_, err = h.eng.BindDispatcherSkill(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{}, sandboxed, "")
	wantCode(t, err, flow.CodeInvalid)
	_, err = h.eng.BindDispatcherSkill(ctx(), "owner", "", "default", "missing", flow.DispatcherPatch{}, referencePin("a"), "")
	wantCode(t, err, flow.CodeNotFound)
	name := "review"
	_, err = h.eng.BindDispatcherSkill(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{Skill: &name}, referencePin("a"), "")
	wantCode(t, err, flow.CodeInvalid)
	if h.eng.LastSeq() != before {
		t.Fatal("a refused binding wrote events")
	}
	h.eng.View(func(s *flow.State) {
		if len(s.Skills) != 0 || s.Workstreams["default"].Dispatchers["build"].Skill != "" {
			t.Fatal("a refused binding changed state")
		}
	})
}
