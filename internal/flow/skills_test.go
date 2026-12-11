package flow_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/store"
)

func skillPolicy(scripts string) instance.Config {
	return instance.Config{SkillSources: []instance.SkillSource{{Repo: "acme/skills"}}, Skills: []instance.SkillEntry{{Name: "review", Repo: "acme/skills", Path: "review", Commit: strings.Repeat("a", 40), Digest: "sha256:" + strings.Repeat("b", 64), Scripts: scripts}}, Workstreams: []instance.Workstream{{Name: "default", Dispatch: []instance.Dispatcher{{Name: "build", Skill: "review"}}}}}
}
func TestDispatcherSkillBinding(t *testing.T) {
	policy := skillPolicy("sandboxed")
	h := newHarness(t, func(c *flow.Config) { c.Loops = loopTestPolicy{}; c.Skills = policy })
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Skill = "build", "worker", "runner", "review"
	_, err := h.eng.AddDispatcher(ctx(), "operator", "", "default", spec)
	wantCode(t, err, flow.CodeInvalid)
	spec.Sandboxed = true
	_, err = h.eng.AddDispatcher(ctx(), "stranger", "", "default", spec)
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.AddDispatcher(flow.WithRunGrant(ctx(), flow.RunGrant{}), "operator", "", "default", spec)
	wantCode(t, err, flow.CodeForbidden)
	added := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(added.Events[0].Data, &payload); err != nil {
		t.Fatal(err)
	}
	if string(payload["sandboxed"]) != "true" || !strings.Contains(string(payload["skill_pin"]), spec.Skill) {
		t.Fatal(string(added.Events[0].Data))
	}
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if !d.Sandboxed || d.SkillPin.Commit != policy.Skills[0].Commit {
			t.Fatal(d)
		}
	})
	changedPolicy := skillPolicy("sandboxed")
	changedPolicy.Skills[0].Commit = strings.Repeat("c", 40)
	h.cfg.Skills = changedPolicy
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		if s.Workstreams["default"].Dispatchers["build"].SkillPin.Commit != policy.Skills[0].Commit {
			t.Fatal("configuration rewrote historical binding")
		}
	})
	refreshed := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{}))
	if len(refreshed.Events) == 0 {
		t.Fatal("changed pin did not fence execution")
	}
	h.eng.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Revision <= added.Events[0].Seq || d.SkillPin.Commit != changedPolicy.Skills[0].Commit {
			t.Fatal(d)
		}
	})
	empty := ""
	no := false
	for _, tt := range []struct {
		identity context.Context
		actor    string
	}{{ctx(), "stranger"}, {flow.WithRunGrant(ctx(), flow.RunGrant{}), "operator"}} {
		identity, actor := tt.identity, tt.actor
		_, err := h.eng.SetDispatcher(identity, actor, "", "default", "build", flow.DispatcherPatch{Skill: &empty, Sandboxed: &no})
		wantCode(t, err, flow.CodeForbidden)
	}
	changed := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{Skill: &empty, Sandboxed: &no}))
	if len(changed.Events) == 0 {
		t.Fatal("clearing binding was not recorded")
	}
}
func TestSkillBoundClaims(t *testing.T) {
	for _, origin := range []string{"stored", "config"} {
		for _, stage := range []string{"plan", "execute", "release"} {
			t.Run(origin+"/"+stage, func(t *testing.T) {
				policy := skillPolicy("none")
				blob, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("reviewed guidance")}}, skill.Limits{})
				if err != nil {
					t.Fatal(err)
				}
				policy.Skills[0].Digest = blob.Digest
				h := newHarness(t, func(c *flow.Config) { c.Loops = dispatcherFilePolicy{exists: origin == "config"}; c.Skills = policy })
				if err := h.store.PutSkillBlob(ctx(), store.BlobRecord(blob)); err != nil {
					t.Fatal(err)
				}
				h.backlog(1)
				var claim func(context.Context) (flow.Result, error)
				switch stage {
				case "plan":
					claim = func(c context.Context) (flow.Result, error) {
						return h.eng.ClaimPlan(c, "runner", "", "runner", "default", "I1")
					}
				case "execute":
					h.approvedItem("I1", 1)
					claim = func(c context.Context) (flow.Result, error) {
						return h.eng.Claim(c, "runner", "", "runner", "default", "I1.1")
					}
				case "release":
					h.approvedItem("I1", 1)
					h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
					claim = func(c context.Context) (flow.Result, error) {
						return h.eng.ClaimRelease(c, "runner", "", flow.ReleaseClaimRequest{Runner: "runner", Workstream: "default", Item: "I1"})
					}
				}
				ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: origin}
				if origin == "stored" {
					spec := flow.DefaultDispatcherSpec()
					spec.Name, spec.Command, spec.Runner, spec.Skill = "build", "worker", "runner", "review"
					added := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
					ref.Revision = added.Events[0].Seq
				}
				res := h.ok(claim(flow.WithDispatcher(ctx(), ref)))
				grant, err := h.eng.RunGrant(res.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				h.eng.View(func(s *flow.State) {
					r := s.Runs[grant.RunID]
					if r.SkillPin == nil || r.SkillPin.Digest != blob.Digest || !skill.ValidDigest(r.BundleHash) {
						t.Fatal(r)
					}
				})
				h.ok(h.eng.ReleaseRun(flow.WithRunGrant(ctx(), grant), "runner", "", grant.RunID, "runner delivery refused"))
				h.eng = h.reload()
				h.eng.View(func(s *flow.State) {
					if !s.SkillFailures[blob.Digest] {
						t.Fatal("failure was not replayed")
					}
				})
				unbound := ref
				unbound.Name = "unbound"
				if origin == "stored" {
					spec := flow.DefaultDispatcherSpec()
					spec.Name, spec.Command, spec.Runner = "unbound", "worker", "runner"
					added := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
					unbound.Revision = added.Events[0].Seq
				} else {
					policy.Workstreams[0].Dispatch = append(policy.Workstreams[0].Dispatch, instance.Dispatcher{Name: "unbound"})
					h.cfg.Skills = policy
					h.eng = h.reload()
				}
				h.ok(claim(flow.WithDispatcher(ctx(), unbound)))
			})
		}
	}
}
func TestSkillRegistryAuditReplay(t *testing.T) {
	h := newHarness(t, nil)
	policy := skillPolicy("none")
	pin, err := policy.ResolveSkill("review", true)
	if err != nil {
		t.Fatal(err)
	}
	instanceCtx := flow.WithInstanceConfig(ctx())
	pins := map[string]flow.SkillPin{"review": pin}
	first := h.ok(h.eng.ReconcileSkills(instanceCtx, "example", pins))
	wantEventTypes(t, first, flow.EvSkillRegistered)
	if first.Events[0].Actor != "example" {
		t.Fatal("wrong actor")
	}
	h.eng = h.reload()
	same := h.ok(h.eng.ReconcileSkills(instanceCtx, "example", pins))
	if len(same.Events) != 0 {
		t.Fatal("restart wrote events")
	}
	pin.Commit = strings.Repeat("c", 40)
	pin.Digest = "sha256:" + strings.Repeat("d", 64)
	pins["review"] = pin
	updated := h.ok(h.eng.ReconcileSkills(instanceCtx, "example", pins))
	wantEventTypes(t, updated, flow.EvSkillUpdated)
	var p map[string]any
	_ = json.Unmarshal(updated.Events[0].Data, &p)
	if p["old_commit"] != policy.Skills[0].Commit || p["new_digest"] != pin.Digest {
		t.Fatal(p)
	}
	removed := h.ok(h.eng.ReconcileSkills(instanceCtx, "example", nil))
	wantEventTypes(t, removed, flow.EvSkillRemoved)
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		if len(s.Skills) != 0 {
			t.Fatal(s.Skills)
		}
	})
}
func TestSkillGCOpenRunBeyondRetention(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.SkillRetention = 24 * time.Hour })
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("runner")
	blob, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("guidance")}}, skill.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	pin := flow.SkillPin{Name: "review", Repo: "acme/skills", SourceURL: "https://example.com/acme/skills.git", Path: "review", Commit: strings.Repeat("a", 40), Digest: blob.Digest}
	events := h.eng.EventsAfter(0, 1000)
	st := store.NewMemory()
	for i := range events {
		if events[i].Type == flow.EvSliceClaimed {
			var data map[string]any
			_ = json.Unmarshal(events[i].Data, &data)
			data["skill_pin"] = pin
			events[i].Data, _ = json.Marshal(data)
		}
	}
	if _, err := st.Append(ctx(), events); err != nil {
		t.Fatal(err)
	}
	record := store.BlobRecord(blob)
	record.CreatedAt = h.clock.now.Format(time.RFC3339Nano)
	if err := st.PutSkillBlob(ctx(), record); err != nil {
		t.Fatal(err)
	}
	h.store = st
	h.eng = h.reload()
	h.clock.advance(48 * time.Hour)
	h.ok(h.eng.ReconcileSkills(flow.WithInstanceConfig(ctx()), "example", nil))
	if _, err := st.GetSkillBlob(ctx(), blob.Digest); err != nil {
		t.Fatal("old open run lost its blob:", err)
	}
	h.eng.View(func(s *flow.State) {
		if s.Runs[claim.RunID].Closed || s.Runs[claim.RunID].SkillPin == nil {
			t.Fatal("historical pin/open state lost")
		}
	})
	h.ok(h.eng.Tick(ctx()))
	h.eng.View(func(s *flow.State) {
		if !s.Runs[claim.RunID].ClosedAt.Equal(h.clock.now) {
			t.Fatal("wrong closure timestamp")
		}
	})
	if _, err := st.GetSkillBlob(ctx(), blob.Digest); err != nil {
		t.Fatal("recently closed run lost blob", err)
	}
	h.clock.advance(25 * time.Hour)
	h.ok(h.eng.Tick(ctx()))
	if _, err := st.GetSkillBlob(ctx(), blob.Digest); !errors.Is(err, store.ErrSkillNotFound) {
		t.Fatal("expired unreferenced blob survived", err)
	}
}

type commandCollectionProbe struct {
	*store.Memory
	calls  int
	cutoff time.Time
	err    error
}

func (p *commandCollectionProbe) CollectSkillBlobs(_ context.Context, cutoff time.Time, _ map[string]bool) error {
	p.calls++
	p.cutoff = cutoff
	return p.err
}
func TestSkillCollectionOnlyOnExplicitTicksAndRegistry(t *testing.T) {
	h := newHarness(t, nil)
	failure := errors.New("collection unavailable")
	probe := &commandCollectionProbe{Memory: h.store, err: failure}
	engine, err := flow.NewEngine(ctx(), h.cfg, probe, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	h.eng = engine
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("runner")
	h.ok(h.eng.Heartbeat(ctx(), "runner", "", claim.RunID, "still working"))
	if probe.calls != 0 {
		t.Fatal("ordinary commands collected blobs", probe.calls)
	}
	h.clock.advance(h.cfg.Lease + time.Second)
	result, err := h.eng.TickRequest(ctx(), "explicit-tick")
	if err != nil || !errors.Is(result.HousekeepingError, failure) || len(result.Notes) != 1 {
		t.Fatalf("tick result: %+v, %v", result, err)
	}
	if probe.calls != 1 || !probe.cutoff.Equal(h.clock.now.Add(-720*time.Hour)) {
		t.Fatal("collection did not use explicit tick time", probe.calls, probe.cutoff)
	}
	h.eng.View(func(s *flow.State) {
		if !s.Runs[claim.RunID].Closed {
			t.Fatal("GC failure discarded tick events")
		}
	})
	if len(result.Events) == 0 {
		t.Fatal("committed tick events missing")
	}
	for _, event := range result.Events {
		if event.Type == flow.EvTickRequestBound {
			t.Fatal("internal request binding exposed")
		}
	}
	encoded, err := json.Marshal(result)
	if err != nil || strings.Contains(string(encoded), failure.Error()) {
		t.Fatal("raw housekeeping error exposed", string(encoded), err)
	}
	h.ok(h.eng.TickRequest(ctx(), "explicit-tick"))
	h.ok(h.eng.Tick(ctx()))
	if probe.calls != 3 {
		t.Fatal("explicit ticks skipped collection", probe.calls)
	}
	probe.err = nil
	h.ok(h.eng.ReconcileSkills(flow.WithInstanceConfig(ctx()), "example", nil))
	if probe.calls != 4 {
		t.Fatal("startup registry reconciliation skipped collection", probe.calls)
	}
}
func TestSkillRegistryRejectsInvalidActor(t *testing.T) {
	h := newHarness(t, nil)
	policy := skillPolicy("none")
	pin, err := policy.ResolveSkill("review", true)
	if err != nil {
		t.Fatal(err)
	}
	instanceCtx := flow.WithInstanceConfig(ctx())
	h.ok(h.eng.ReconcileSkills(instanceCtx, "example", map[string]flow.SkillPin{"review": pin}))
	for _, actor := range []string{"", " ", "example\n", strings.Repeat("a", 201)} {
		before := h.eng.LastSeq()
		_, err := h.eng.ReconcileSkills(instanceCtx, actor, nil)
		wantCode(t, err, flow.CodeInvalid)
		if h.eng.LastSeq() != before {
			t.Fatal("invalid actor wrote audit events")
		}
		h.eng.View(func(s *flow.State) {
			if s.Skills["review"] != pin {
				t.Fatal("invalid actor changed registry")
			}
		})
	}
}

func TestRemoteDispatcherPendingSkillPinSurvivesRegistryChanges(t *testing.T) {
	policy := skillPolicy("none")
	h := newHarness(t, func(c *flow.Config) { c.Loops = loopTestPolicy{}; c.Skills = policy })
	h.backlog(1)
	h.approvedItem("I1", 1)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
	hosted := flow.WithDispatcher(ctx(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq})
	claim, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.1")))
	h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", claim.RunID, "T1", []string{"status"}))
	pending := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{Skill: new("review")}))
	wantEventTypes(t, pending, flow.EvDispatcherUpdatePending)
	before := h.eng.LastSeq()
	_, err := h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{Skill: new("missing")})
	wantCode(t, err, flow.CodeInvalid)
	if h.eng.LastSeq() != before {
		t.Fatal("invalid desired skill changed the drain")
	}
	reverted := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{Skill: new("")}))
	wantEventTypes(t, reverted, flow.EvDispatcherTuned)
	h.eng.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Pending != nil || d.Revision != added.Events[0].Seq || s.Runs[claim.RunID].Closed {
			t.Fatal("reversion did not preserve the active run", d)
		}
	})
	h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{Skill: new("review")}))
	pin, err := policy.ResolveSkill("review", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, patch := range []flow.DispatcherPatch{{Concurrency: new(2)}, {LinkTemplate: new("https://example.com/{task}")}} {
		result := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", patch))
		if result.Dispatcher.Outcome != "pending" {
			t.Fatal(result)
		}
	}
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.SkillPin != (flow.SkillPin{}) || d.Revision != added.Events[0].Seq || d.Pending == nil || d.Pending.SkillPin != pin || d.Pending.Spec.Concurrency != 2 || s.Runs[claim.RunID].Closed {
			t.Fatalf("drain changed active definition or lost desired pin: %+v", d)
		}
	})
	h.cfg.Skills = skillPolicy("sandboxed")
	h.ok(h.eng.ReconcileSkills(flow.WithInstanceConfig(ctx()), "operator", nil))
	h.eng = h.reload()
	closed := h.ok(h.eng.ReleaseRunWith(hosted, "runner", "", claim.RunID, true))
	wantEventTypes(t, closed, flow.EvRunClosed)
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Pending != nil || d.SkillPin != pin || d.Concurrency != 2 || d.Revision == added.Events[0].Seq {
			t.Fatalf("promotion lost pinned execution identity: %+v", d)
		}
	})
}

func TestSkillDispatcherTuningAndLocalPinRefresh(t *testing.T) {
	policy := skillPolicy("none")
	h := newHarness(t, func(c *flow.Config) { c.Loops = loopTestPolicy{}; c.Skills = policy })
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Skill = "build", "worker", "runner", "review"
	added := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
	tuned := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{Concurrency: new(3)}))
	wantEventTypes(t, tuned, flow.EvDispatcherTuned)
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Revision != added.Events[0].Seq || d.SkillPin.Commit != policy.Skills[0].Commit || d.Concurrency != 3 {
			t.Fatal(d)
		}
	})
	policy.Skills[0].Commit = strings.Repeat("c", 40)
	h.cfg.Skills = policy
	h.eng = h.reload()
	changed := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{}))
	wantEventTypes(t, changed, flow.EvDispatcherSet)
	if changed.Dispatcher.Outcome != "applied" {
		t.Fatal(changed)
	}
}

func TestOwnerEntriesDoNotChangeReplayedSkillBindings(t *testing.T) {
	policy := skillPolicy("sandboxed")
	h := newHarness(t, func(c *flow.Config) { c.Loops = loopTestPolicy{}; c.Skills = policy })
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Skill, spec.Sandboxed = "build", "worker", "runner", "review", true
	h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
	var before flow.SkillPin
	h.eng.View(func(s *flow.State) { before = s.Workstreams["default"].Dispatchers["build"].SkillPin })
	withOwners := skillPolicy("sandboxed")
	withOwners.SkillResolver = &instance.SkillResolver{Command: []string{"resolver"}}
	withOwners.SkillSources = append([]instance.SkillSource{{Repo: "acme", ResolverTrusted: true, GitHubApp: true}}, withOwners.SkillSources...)
	h.cfg.Skills = withOwners
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		if after := s.Workstreams["default"].Dispatchers["build"].SkillPin; after != before || after.SourceURL != "https://github.com/acme/skills.git" {
			t.Fatalf("replay changed the binding: %+v then %+v", before, after)
		}
	})
}
