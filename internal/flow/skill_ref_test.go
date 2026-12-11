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

func TestBindDispatcherSkillRepinInOneWorkstreamLeavesAnotherOnItsCommit(t *testing.T) {
	h := bindHarness(t)
	h.ok(h.eng.CreateWorkstream(ctx(), "owner2", "", "other", flow.PartialLimits{}))
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "ship", "worker", "runner"
	h.ok(h.eng.AddDispatcher(ctx(), "owner2", "", "other", spec))

	first, second := referencePin("a"), referencePin("b")
	h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{}, first, ""))
	h.ok(h.eng.BindDispatcherSkill(ctx(), "owner2", "", "other", "ship", flow.DispatcherPatch{}, first, first.Commit))
	moved := h.ok(h.eng.BindDispatcherSkill(ctx(), "owner2", "", "other", "ship", flow.DispatcherPatch{}, second, first.Commit))
	if moved.Skill.Outcome != flow.SkillBindingUpdated {
		t.Fatalf("re-pin %+v", moved.Skill)
	}
	pins := func() (registry, w1, w2 flow.SkillPin) {
		h.eng.View(func(s *flow.State) {
			registry = s.Skills["lint"]
			w1 = s.Workstreams["default"].Dispatchers["build"].SkillPin
			w2 = s.Workstreams["other"].Dispatchers["ship"].SkillPin
		})
		return
	}
	if registry, w1, w2 := pins(); registry != second || w2 != second || w1 != first {
		t.Fatalf("after re-pin registry %s, W1 %s, W2 %s", registry.Commit, w1.Commit, w2.Commit)
	}

	concurrency := 3
	tuned := h.ok(h.eng.SetDispatcher(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{Concurrency: &concurrency}))
	if tuned.Dispatcher == nil || tuned.Dispatcher.Outcome == "unchanged" {
		t.Fatalf("concurrency edit %+v", tuned.Dispatcher)
	}
	h.eng = h.reload()
	if _, w1, _ := pins(); w1 != first {
		t.Fatalf("a --concurrency edit rebound W1 from %s to %s", first.Commit, w1.Commit)
	}
	h.eng.View(func(s *flow.State) {
		if got := s.Workstreams["default"].Dispatchers["build"].Concurrency; got != 3 {
			t.Fatalf("concurrency %d", got)
		}
	})

	h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{}, second, second.Commit))
	if _, w1, _ := pins(); w1 != second {
		t.Fatalf("W1's own re-bind did not move it: %s", w1.Commit)
	}
}

func TestBindDispatcherSkillDuplicateRequestReportsRecordedOutcome(t *testing.T) {
	h := bindHarness(t)
	first, second := referencePin("a"), referencePin("b")
	registered := h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "req-register", "default", "build", flow.DispatcherPatch{}, first, ""))
	retry := h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "req-register", "default", "build", flow.DispatcherPatch{}, first, first.Commit))
	if !retry.Duplicate || retry.Skill == nil || *retry.Skill != *registered.Skill || retry.Skill.Outcome != flow.SkillBindingRegistered {
		t.Fatalf("duplicate registration reported %+v, original %+v", retry.Skill, registered.Skill)
	}

	updated := h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "req-update", "default", "build", flow.DispatcherPatch{}, second, first.Commit))
	h.eng = h.reload()
	retry = h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "req-update", "default", "build", flow.DispatcherPatch{}, second, second.Commit))
	if !retry.Duplicate || retry.Skill == nil || *retry.Skill != *updated.Skill || retry.Skill.Outcome != flow.SkillBindingUpdated || retry.Skill.OldCommit != first.Commit {
		t.Fatalf("duplicate re-pin reported %+v, original %+v", retry.Skill, updated.Skill)
	}

	bound := h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "req-bound", "default", "build", flow.DispatcherPatch{}, second, second.Commit))
	retry = h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "req-bound", "default", "build", flow.DispatcherPatch{}, second, second.Commit))
	if retry.Skill == nil || *retry.Skill != *bound.Skill || retry.Skill.Outcome != flow.SkillBindingBound {
		t.Fatalf("duplicate bind reported %+v, original %+v", retry.Skill, bound.Skill)
	}
}

func TestReferenceRegisteredSkillIsNotInheritedByName(t *testing.T) {
	h := bindHarness(t)
	h.ok(h.eng.CreateWorkstream(ctx(), "owner2", "", "other", flow.PartialLimits{}))
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "ship", "worker", "runner"
	h.ok(h.eng.AddDispatcher(ctx(), "owner2", "", "other", spec))
	first, second := referencePin("a"), referencePin("b")
	h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{}, first, ""))

	name := "lint"
	before := h.eng.LastSeq()
	_, err := h.eng.SetDispatcher(ctx(), "owner2", "", "other", "ship", flow.DispatcherPatch{Skill: &name})
	wantCode(t, err, flow.CodeConflict)
	if err == nil || !strings.Contains(err.Error(), "acme/skills//lint@REF") {
		t.Fatalf("refusal does not point at the reference form: %v", err)
	}
	spec.Name, spec.Skill = "deploy", "lint"
	_, err = h.eng.AddDispatcher(ctx(), "owner2", "", "other", spec)
	wantCode(t, err, flow.CodeConflict)
	if h.eng.LastSeq() != before {
		t.Fatal("a refused by-name bind wrote events")
	}

	h.ok(h.eng.BindDispatcherSkill(ctx(), "owner2", "", "other", "ship", flow.DispatcherPatch{}, first, first.Commit))
	h.ok(h.eng.BindDispatcherSkill(ctx(), "owner", "", "default", "build", flow.DispatcherPatch{}, second, first.Commit))
	ship := func() (pin flow.SkillPin) {
		h.eng.View(func(s *flow.State) { pin = s.Workstreams["other"].Dispatchers["ship"].SkillPin })
		return
	}
	h.ok(h.eng.SetDispatcher(ctx(), "owner2", "", "other", "ship", flow.DispatcherPatch{Skill: &name}))
	concurrency := 2
	h.ok(h.eng.SetDispatcher(ctx(), "owner2", "", "other", "ship", flow.DispatcherPatch{Concurrency: &concurrency}))
	if got := ship(); got != first {
		t.Fatalf("a by-name edit moved ship to another owner's commit %s", got.Commit)
	}
	h.ok(h.eng.BindDispatcherSkill(ctx(), "owner2", "", "other", "ship", flow.DispatcherPatch{}, second, second.Commit))
	if got := ship(); got != second {
		t.Fatalf("a reference re-bind did not move ship: %s", got.Commit)
	}
}
