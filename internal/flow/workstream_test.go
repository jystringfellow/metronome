package flow_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func (h *harness) workstream(name string, limits flow.PartialLimits) {
	h.t.Helper()
	h.ok(h.eng.CreateWorkstream(ctx(), "pat", "", name, limits))
}

func (h *harness) backlogIn(ws string, refs ...string) {
	h.t.Helper()
	var items []flow.BacklogItem
	for _, ref := range refs {
		items = append(items, flow.BacklogItem{Ref: ref, Title: ref, Owner: "pat", PredictedTier: intp(2)})
	}
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", ws, items))
}

func (h *harness) claimIn(ws string) flow.Claim {
	h.t.Helper()
	result := h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", ws, ""))
	claim, ok := flow.ClaimFrom(result)
	if !ok || claim.Workstream != ws {
		h.t.Fatalf("claim = %+v", claim)
	}
	return claim
}

func TestDispatcherRevisionFencesClaims(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.workstream("example", flow.PartialLimits{})
	h.backlogIn("example", "ACME-1", "ACME-2")
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Stage, spec.Runner = "alpha", "worker", "plan", "first"
	old := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "example", spec)).Events[0].Seq
	runner := "second"
	current := h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "example", "alpha", flow.DispatcherPatch{Runner: &runner})).Events[0].Seq
	refuse := func(revision int64, id string) {
		t.Helper()
		before := h.eng.LastSeq()
		res, err := h.eng.ClaimPlan(flow.WithLoopRevision(ctx(), "example", "alpha", revision), "pat", id, "first", "example", "")
		wantCode(t, err, flow.CodeConflict)
		if len(res.Events) != 0 || before != h.eng.LastSeq() {
			t.Fatal("stale dispatcher changed the log")
		}
	}
	refuse(old, "")
	h.ok(h.eng.ClaimPlan(flow.WithLoopRevision(ctx(), "example", "alpha", current), "pat", "claim", runner, "example", ""))
	h.ok(h.eng.RemoveDispatcher(ctx(), "pat", "", "example", "alpha"))
	refuse(current, "claim")
	refuse(current, "")
}

func TestWorkstreamLimitsAndReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("acme", flow.PartialLimits{Execute: intp(1), Review: intp(1)})
	h.workstream("example", flow.PartialLimits{})
	h.backlogIn("acme", "A", "B")
	h.backlogIn("example", "C")
	h.approvedItem("I1", 1)
	h.approvedItem("I2", 1)
	h.approvedItem("I3", 1)
	first := h.claimIn("acme")
	_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "acme", "")
	wantCode(t, err, flow.CodeNoCapacity)
	h.toReview(first.SliceID)
	_, err = h.eng.Claim(ctx(), "pat", "", "laptop", "acme", "")
	wantCode(t, err, flow.CodeNoCapacity)
	second := h.claimIn("example")
	h.toReview(second.SliceID)
	if h.usage().PerApprover["rev"] != 2 {
		t.Fatal("approver usage is not global")
	}
	h.ok(h.eng.SetWorkstreamLimits(ctx(), "pat", "", "acme", flow.PartialLimits{Review: intp(0)}))
	var before []flow.WorkstreamView
	h.eng.View(func(s *flow.State) {
		before = s.WorkstreamViews()
		if s.StageUsage("acme").Review != 1 || s.StageUsage("example").Review != 1 || s.Usage().Review != 2 {
			t.Fatal("incorrect review usage")
		}
		if s.Workstreams["example"].Limits() != h.cfg.Limits.Stages() {
			t.Fatal("wrong default limits")
		}
	})
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		if !reflect.DeepEqual(before, s.WorkstreamViews()) {
			t.Fatal("workstream view changed on replay")
		}
	})
}

func TestWorkstreamZeroCapacity(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("source", flow.PartialLimits{Plan: intp(0), Execute: intp(0), Review: intp(0), Release: intp(0)})
	h.workstream("empty", flow.PartialLimits{Ready: intp(0)})
	h.backlogIn("source", "A")
	h.backlogIn("empty", "B")
	h.backlogIn("", "C")
	_, err := h.eng.StartPlan(ctx(), "pat", "", "source", "")
	wantCode(t, err, flow.CodeNoCapacity)
	_, err = h.eng.StartPlan(ctx(), "pat", "", "", "I1")
	wantCode(t, err, flow.CodeNoCapacity)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", ""))
	if h.item("I2").Status != flow.ItemPlanning || h.item("I1").Status != flow.ItemReady {
		t.Fatal("plan did not skip source")
	}
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I2", []flow.SliceSpec{{Title: "example", Repo: "acme/app"}}, ""))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I2", nil))
	h.ok(h.eng.SetWorkstreamLimits(ctx(), "pat", "", "source", flow.PartialLimits{Plan: intp(1)}))
	h.approvedItem("I1", 1)
	_, err = h.eng.Claim(ctx(), "pat", "", "laptop", "source", "")
	wantCode(t, err, flow.CodeNoCapacity)
	if claim := h.claim("laptop"); claim.Workstream != "default" {
		t.Fatalf("claim = %+v", claim)
	}
}

func TestConflictReworkClaimUsesFirstPRObservation(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.Limits.Execute, cfg.Limits.Review = 4, 4
		cfg.WorkstreamDefaults.Merge.LandOlderFirst = new(true)
	})
	h.backlog(3)
	for _, id := range []string{"I1", "I2", "I3"} {
		h.approvedItem(id, 1)
	}
	for index, id := range []string{"I2.1", "I1.1"} {
		claim, _ := flow.ClaimFrom(h.ok(h.eng.Claim(ctx(), "runner", "", "runner", "", id)))
		h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "metronome/"+id))
		h.ok(h.eng.PROpened(ctx(), "github", "", id, "acme/app", 40-index, "sha-"+id))
		h.clock.advance(time.Minute)
	}
	h.ok(h.eng.PROpened(ctx(), "github", "", "I2.1", "acme/app", 40, "newer-head"))
	h.ok(h.eng.PRRework(ctx(), "github", "", "I1.1", "sha-I1.1", flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
	h.clock.advance(time.Minute)
	h.ok(h.eng.PRRework(ctx(), "github", "", "I2.1", "newer-head", flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
	if claim := h.claim("runner"); claim.SliceID != "I2.1" {
		t.Fatal(claim)
	}
}

func TestWorkstreamClaimOrder(t *testing.T) {
	for _, addedLater := range []bool{false, true} {
		h := newHarness(t, nil)
		h.workstream("acme", flow.PartialLimits{})
		h.backlogIn("", "A", "B")
		if addedLater {
			h.clock.advance(time.Second)
		}
		h.backlogIn("acme", "A", "B", "C")
		for _, id := range []string{"I1", "I2", "I3"} {
			h.approvedItem(id, 1)
		}
		if h.item("I3").Rank != 3 {
			t.Fatal("rank should reflect source position")
		}
		_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "acme", "I1.1")
		wantCode(t, err, flow.CodeConflict)
		want := []string{"I3.1", "I1.1", "I2.1"}
		if addedLater {
			want = []string{"I1.1", "I2.1", "I3.1"}
		}
		for _, id := range want {
			if claim := h.claim("laptop"); claim.SliceID != id {
				t.Fatalf("got %s, want %s", claim.SliceID, id)
			}
		}
	}
}

func TestWorkstreamReleaseSlots(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Limits.Release = 1 })
	h.workstream("acme", flow.PartialLimits{Release: intp(1)})
	h.workstream("source", flow.PartialLimits{Release: intp(0)})
	h.backlogIn("acme", "A", "B")
	h.backlogIn("", "C", "D")
	h.backlogIn("source", "E")
	for _, id := range []string{"I1", "I2", "I3", "I4", "I5"} {
		h.approvedItem(id, 1)
	}
	for _, ws := range []string{"acme", "acme", "default", "default", "source"} {
		claim := h.claimIn(ws)
		h.toReview(claim.SliceID)
		h.ok(h.eng.PRApproved(ctx(), "github", "", claim.SliceID, "sha-"+claim.SliceID, "rev"))
	}
	if h.item("I1").Status != flow.ItemReleasing || h.item("I3").Status != flow.ItemReleasing || h.item("I5").Status != flow.ItemAwaitingRelease {
		t.Fatal("wrong release status")
	}
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", ""))
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	if h.item("I2").Status != flow.ItemReleasing || h.item("I4").Status != flow.ItemAwaitingRelease {
		t.Fatal("released slot crossed workstreams")
	}
	h.ok(h.eng.SetWorkstreamLimits(ctx(), "pat", "", "source", flow.PartialLimits{Release: intp(1)}))
	if h.item("I5").Status != flow.ItemReleasing {
		t.Fatal("raising release did not fill newly available slot")
	}
}

func TestWorkstreamLegacyReplay(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Limits.Execute = 1 })
	h.appendLegacyLowTierItem(1, flow.EvReleaseSlotTaken)
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		if s.Runs["R1"].RunAs != "" {
			t.Fatal("legacy claim acquired a run identity")
		}
		if len(s.Workstreams) != 1 || s.Workstreams["default"].Limits() != h.cfg.Limits.Stages() || s.Items["I1"].Workstream != "default" || s.Slices["I1.1"].Workstream != "default" {
			t.Fatal("legacy workstream replay failed")
		}
	})
	h.backlogIn("", "B", "C")
	h.approvedItem("I2", 1)
	h.approvedItem("I3", 1)
	h.claimIn("default")
	_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "")
	wantCode(t, err, flow.CodeNoCapacity)
}

func TestWorkstreamCommandValidation(t *testing.T) {
	h := newHarness(t, nil)
	for _, name := range []string{"default", "bad/name"} {
		_, err := h.eng.CreateWorkstream(ctx(), "pat", "", name, flow.PartialLimits{})
		code := flow.CodeInvalid
		if name == "default" {
			code = flow.CodeConflict
		}
		wantCode(t, err, code)
	}
	_, err := h.eng.CreateWorkstream(ctx(), "pat", "", "acme", flow.PartialLimits{Execute: intp(-1)})
	wantCode(t, err, flow.CodeInvalid)
	_, err = h.eng.SetWorkstreamLimits(ctx(), "pat", "", "acme", flow.PartialLimits{Execute: intp(1)})
	wantCode(t, err, flow.CodeNotFound)
	_, err = h.eng.SyncBacklog(ctx(), "pat", "", "acme", nil)
	wantCode(t, err, flow.CodeNotFound)
	h.workstream("acme", flow.PartialLimits{Execute: intp(1)})
	result := h.ok(h.eng.SetWorkstreamLimits(ctx(), "pat", "", "acme", flow.PartialLimits{Execute: intp(1)}))
	if len(result.Events) != 0 {
		t.Fatal("no-op limit set produced events")
	}
}

func TestWorkstreamRunAs(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("example", flow.PartialLimits{})
	set := func(ws, value string) flow.Result {
		return h.ok(h.eng.SetRunAs(ctx(), "operator", "", ws, value))
	}
	_, err := h.eng.SetRunAs(ctx(), "operator", "", "missing", "")
	wantCode(t, err, flow.CodeNotFound)
	for _, invalid := range []string{"a\x00b", "a\nb", " space", "space\u00a0", "\xff", strings.Repeat("é", 129)} {
		_, err := h.eng.SetRunAs(ctx(), "operator", "", "example", invalid)
		wantCode(t, err, flow.CodeInvalid)
	}
	const identity = "Acme:team one"
	set("example", identity)
	set("default", identity)
	if len(set("example", identity).Events) != 0 {
		t.Fatal("unchanged identity produced an event")
	}
	h.backlogIn("example", "A")
	h.approvedItem("I1", 2)
	claim := func(request string) flow.Claim {
		result := h.ok(h.eng.Claim(ctx(), "pat", request, "laptop", "example", ""))
		claim, ok := flow.ClaimFrom(result)
		if !ok {
			t.Fatal("missing claim")
		}
		return claim
	}
	first := claim("first")
	set("example", "team")
	second := claim("second")
	set("example", "")
	h.eng = h.reload()
	if first.RunAs != identity || second.RunAs != "team" || claim("first") != first {
		t.Fatalf("claims changed: %+v, %+v", first, second)
	}
	h.eng.View(func(s *flow.State) {
		if s.Workstreams["example"].RunAs != "" || s.Workstreams["default"].RunAs != identity || s.Runs[first.RunID].RunAs != identity || s.Runs[second.RunID].RunAs != "team" {
			t.Fatal("run identities changed on replay")
		}
	})
}

func TestWorkstreamSettingsRequireManagement(t *testing.T) {
	ignore, quiet := "ignore", 120
	for _, test := range []struct {
		name, event string
		set         func(context.Context, *flow.Engine, string, string, string) (flow.Result, error)
	}{
		{"limits", flow.EvWorkstreamLimitsSet, func(c context.Context, e *flow.Engine, actor, id, ws string) (flow.Result, error) {
			return e.SetWorkstreamLimits(c, actor, id, ws, flow.PartialLimits{Execute: intp(9)})
		}},
		{"adopt label", flow.EvWorkstreamAdoptLabelSet, func(c context.Context, e *flow.Engine, actor, id, ws string) (flow.Result, error) {
			return e.SetAdoptLabel(c, actor, id, ws, ws+"-adopt")
		}},
		{"run as", flow.EvWorkstreamRunAsSet, func(c context.Context, e *flow.Engine, actor, id, ws string) (flow.Result, error) {
			return e.SetRunAs(c, actor, id, ws, "svc-example")
		}},
		{"merge", flow.EvWorkstreamMergeSet, func(c context.Context, e *flow.Engine, actor, id, ws string) (flow.Result, error) {
			return e.SetMergeSettings(c, actor, id, ws, flow.PartialMergeSettings{OnBehind: &ignore})
		}},
		{"repos", flow.EvWorkstreamReposSet, func(c context.Context, e *flow.Engine, actor, id, ws string) (flow.Result, error) {
			return e.SetWorkstreamRepos(c, actor, id, ws, []string{"acme/app"})
		}},
		{"groups", flow.EvWorkstreamGroupsSet, func(c context.Context, e *flow.Engine, actor, id, ws string) (flow.Result, error) {
			return e.SetWorkstreamGroups(c, actor, id, ws, []string{"platform"})
		}},
		{"release", flow.EvWorkstreamReleaseSet, func(c context.Context, e *flow.Engine, actor, id, ws string) (flow.Result, error) {
			return e.SetReleaseSettings(c, actor, id, ws, flow.PartialReleaseSettings{ClaimTiers: new("all")})
		}},
		{"review", flow.EvWorkstreamReviewSet, func(c context.Context, e *flow.Engine, actor, id, ws string) (flow.Result, error) {
			return e.SetReviewSettings(c, actor, id, ws, flow.PartialReviewSettings{QuietSeconds: &quiet})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.workstream("example", flow.PartialLimits{})
			h.ok(h.eng.CreateWorkstream(ctx(), "lee", "", "team", flow.PartialLimits{}))
			events := func() int {
				t.Helper()
				log, err := h.store.Load(ctx())
				if err != nil {
					t.Fatal(err)
				}
				return len(log)
			}
			refuse := func(c context.Context, actor, id string) {
				t.Helper()
				before := events()
				_, err := test.set(c, h.eng, actor, id, "example")
				wantCode(t, err, flow.CodeForbidden)
				if events() != before {
					t.Fatal("refusal changed the event log")
				}
			}
			runGrant := flow.WithRunGrant(ctx(), flow.RunGrant{RunID: "R1"})
			refuse(ctx(), "other", "")
			refuse(ctx(), "lee", "")
			refuse(runGrant, "pat", "")
			refuse(runGrant, "operator", "")
			refuse(flow.WithInstanceConfig(runGrant), "other", "")

			wantEventTypes(t, h.ok(test.set(ctx(), h.eng, "pat", "settings", "example")), test.event)
			if !h.ok(test.set(ctx(), h.eng, "pat", "settings", "example")).Duplicate {
				t.Fatal("owner retry is not a duplicate")
			}
			refuse(ctx(), "other", "settings")
			_, err := h.eng.StartPlan(ctx(), "pat", "settings", "", "")
			wantCode(t, err, flow.CodeForbidden)
			_, err = h.eng.TickRequest(ctx(), "settings")
			wantCode(t, err, flow.CodeForbidden)
			_, err = test.set(ctx(), h.eng, "lee", "settings", "team")
			wantCode(t, err, flow.CodeForbidden)

			synced := h.ok(h.eng.SyncBacklog(ctx(), "lee", "sync", "team", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "lee"}}))
			before := events()
			replayed := h.ok(test.set(ctx(), h.eng, "lee", "sync", "team"))
			if !replayed.Duplicate || !reflect.DeepEqual(replayed.Events, synced.Events) || events() != before {
				t.Fatalf("a non-management request ID applied settings: %+v", replayed)
			}

			wantEventTypes(t, h.ok(test.set(ctx(), h.eng, "operator", "", "team")), test.event)
			wantEventTypes(t, h.ok(test.set(flow.WithInstanceConfig(ctx()), h.eng, "other", "", "default")), test.event)
		})
	}
}

func TestWorkstreamGroups(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("example", flow.PartialLimits{})

	res := h.ok(h.eng.SetWorkstreamGroups(ctx(), "pat", "", "example", []string{"Platform", "pat", "platform", "core.team-1"}))
	wantEventTypes(t, res, flow.EvWorkstreamGroupsSet)

	want := []string{"core.team-1", "pat", "platform"}
	var got []string
	h.eng.View(func(s *flow.State) {
		for _, view := range s.WorkstreamViews() {
			if view.Name == "example" {
				got = view.Groups
			}
		}
	})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("groups: got %v, want %v", got, want)
	}

	if res := h.ok(h.eng.SetWorkstreamGroups(ctx(), "pat", "", "example", []string{"platform", "pat", "core.team-1"})); len(res.Events) != 0 {
		t.Fatalf("expected no event when groups unchanged, got %+v", res.Events)
	}

	for _, invalid := range [][]string{
		{""},
		{" bad"},
		{"has space"},
		{"-leading"},
		{"a/b"},
		{strings.Repeat("a", 65)},
	} {
		_, err := h.eng.SetWorkstreamGroups(ctx(), "pat", "", "example", invalid)
		wantCode(t, err, flow.CodeInvalid)
	}
	tooMany := make([]string, 51)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("g%d", i)
	}
	_, err := h.eng.SetWorkstreamGroups(ctx(), "pat", "", "example", tooMany)
	wantCode(t, err, flow.CodeInvalid)

	replayed, err := flow.NewEngine(ctx(), flow.DefaultConfig(), h.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	replayed.View(func(s *flow.State) {
		if !reflect.DeepEqual(s.Workstreams["example"].Groups, want) {
			t.Fatalf("replayed groups: got %v, want %v", s.Workstreams["example"].Groups, want)
		}
	})

	wantEventTypes(t, h.ok(h.eng.SetWorkstreamGroups(ctx(), "pat", "", "example", nil)), flow.EvWorkstreamGroupsSet)
	h.eng.View(func(s *flow.State) {
		if len(s.Workstreams["example"].Groups) != 0 {
			t.Fatalf("expected cleared groups, got %v", s.Workstreams["example"].Groups)
		}
	})

	badStore := store.NewMemory()
	if _, err := badStore.Append(ctx(), []flow.Event{
		{ID: "bad-groups", Type: flow.EvWorkstreamGroupsSet, Data: []byte(`{"workstream":"default","groups":["bad/group"]}`)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := flow.NewEngine(ctx(), flow.DefaultConfig(), badStore, nil); flow.CodeOf(err) != flow.CodeInvalid {
		t.Fatalf("expected invalid error replaying malformed groups, got %v", err)
	}
}
