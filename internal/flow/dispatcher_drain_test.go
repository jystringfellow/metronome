package flow_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestPendingDispatcherWaitsForEveryRunAndRetainsPatchHistory(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
	h.backlog(1)
	h.approvedItem("I1", 3)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
	hosted := flow.WithDispatcher(ctx(), ref)
	var runs []string
	for i := 1; i <= 2; i++ {
		claim, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", fmt.Sprintf("I1.%d", i))))
		runs = append(runs, claim.RunID)
		h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", claim.RunID, fmt.Sprintf("T%d", i), []string{"status"}))
	}
	first := h.ok(h.eng.SetDispatcher(ctx(), "pat", "first-update", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
	h.ok(h.eng.ReleaseRun(hosted, "runner", "first-close", runs[0]))
	h.eng = h.reload()
	assertPending := func() {
		t.Helper()
		h.eng.View(func(s *flow.State) {
			d := s.Workstreams["default"].Dispatchers["build"]
			if d.Revision != ref.Revision || d.Pending == nil || !slices.Equal(d.Pending.AffectedRuns, runs) || s.Runs[runs[1]].Closed {
				t.Fatalf("promoted before final closure: %+v", d)
			}
		})
	}
	assertPending()
	for _, patch := range []flow.DispatcherPatch{{Concurrency: new(4)}, {Idle: new("1s")}, {Runner: new("latest")}} {
		result := h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", patch))
		if result.Dispatcher.Outcome != "pending" || !slices.Equal(result.Dispatcher.AffectedRuns, runs) || !slices.Equal(result.Dispatcher.PendingRuns, runs[1:]) {
			t.Fatalf("patch lost closed affected run or live pending run: %+v", result.Dispatcher)
		}
		assertPending()
	}
	status, err := h.eng.DispatcherStatus("default", "build")
	if err != nil || status.PendingUpdate == nil || status.OpenRuns != 1 {
		t.Fatalf("status = %+v, %v", status, err)
	}
	status.PendingUpdate.AffectedRuns[0] = "other"
	assertPending()
	h.eng.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Concurrency != spec.Concurrency || d.Pending.Spec.Concurrency != 4 || d.Pending.Spec.Idle != "1s" {
			t.Fatalf("desired scheduling changed active definition: %+v", d)
		}
	})
	_, err = h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.3")
	wantCode(t, err, flow.CodeConflict)
	closed := h.ok(h.eng.ReleaseRunWith(hosted, "runner", "final-close", runs[1], true))
	if len(closed.Events) != 1 || closed.Events[0].Type != flow.EvRunClosed {
		t.Fatalf("confirmed close = %+v", closed)
	}
	h.eng = h.reload()
	h.ok(h.eng.Tick(ctx()))
	h.ok(h.eng.Tick(ctx()))
	promotions := 0
	for _, ev := range h.eng.EventsAfter(first.Events[0].Seq, 1000) {
		if ev.Type == flow.EvDispatcherSet {
			promotions++
			if ev.Actor != "metronome" || ev.Auth != nil {
				t.Fatalf("promotion inherited caller: %+v", ev)
			}
		}
	}
	if promotions != 1 {
		t.Fatalf("promotions = %d, want 1", promotions)
	}
	h.eng.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Pending != nil || d.Runner != "latest" || d.Concurrency != 4 || d.Idle != "1s" {
			t.Fatalf("latest patch not promoted: %+v", d)
		}
	})
	retry := h.ok(h.eng.SetDispatcher(ctx(), "pat", "first-update", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
	if !retry.Duplicate || !reflect.DeepEqual(retry.Dispatcher, first.Dispatcher) {
		t.Fatalf("original outcome changed: %+v", retry)
	}
	_, err = h.eng.Claim(ctx(), "other", "", "other", "default", "I1.1")
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.Claim(ctx(), "other", "", "other", "default", "I1.2"))
}

func TestPendingDispatcherEscapeHatchesPreserveCommittedVerification(t *testing.T) {
	for _, action := range []string{"revert", "remove", "pause-resume"} {
		t.Run(action, func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
			h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
			h.backlog(1)
			h.approvedItem("I1", 2)
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
			added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
			ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
			hosted := flow.WithDispatcher(ctx(), ref)
			for _, slice := range []string{"I1.1", "I1.2"} {
				h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", slice))
			}
			h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
			h.ok(h.eng.ReleaseRun(hosted, "runner", "", "R1"))
			switch action {
			case "revert":
				h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("runner")}))
			case "remove":
				h.ok(h.eng.RemoveDispatcher(ctx(), "pat", "", "default", "build"))
			case "pause-resume":
				h.ok(h.eng.PauseDispatcher(ctx(), "pat", "", "default", "build"))
				h.ok(h.eng.ResumeDispatcher(ctx(), "pat", "", "default", "build"))
			}
			h.eng = h.reload()
			h.ok(h.eng.Tick(ctx()))
			var hold string
			h.eng.View(func(s *flow.State) {
				for _, f := range s.Flags {
					if f.UnconfirmedRemote != nil && f.UnconfirmedRemote.RunID == "R1" && !f.Closed {
						hold = f.ID
					}
				}
			})
			if hold == "" {
				t.Fatal("escape hatch cleared committed verification")
			}
			_, err := h.eng.Claim(ctx(), "other", "", "other", "default", "I1.1")
			wantCode(t, err, flow.CodeConflict)
			_, err = h.eng.Claim(ctx(), "other", "", "other", "default", "")
			wantCode(t, err, flow.CodeNoWork)
			h.ok(h.eng.ResolveFlag(ctx(), "pat", "", hold, "verified platform stopped"))
			h.ok(h.eng.Claim(ctx(), "other", "", "other", "default", "I1.1"))
		})
	}
}

func TestDispatcherTuningPreservesHeldRuns(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
	h.backlog(1)
	h.approvedItem("I1", 2)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
	hosted := flow.WithDispatcher(ctx(), ref)
	claimed := h.ok(h.eng.Claim(hosted, "runner", "claim", "runner", "default", "I1.1"))
	claim, _ := flow.ClaimFrom(claimed)
	var original flow.Run
	h.eng.View(func(s *flow.State) { original = *s.Runs[claim.RunID] })
	for _, patch := range []flow.DispatcherPatch{
		{Concurrency: new(3)}, {Concurrency: new(1)}, {Idle: new("1s")}, {MaxIdle: new("1m")},
		{MaxFailures: new(5)}, {Poll: new("2s")}, {SourcePatch: flow.SourcePatch{Every: new("1m")}},
	} {
		result := h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", patch))
		if len(result.Events) != 1 || result.Events[0].Type != flow.EvDispatcherTuned || result.Dispatcher.Outcome != "applied_in_place" || !slices.Equal(result.Dispatcher.AffectedRuns, []string{claim.RunID}) || len(result.Dispatcher.PendingRuns) != 0 {
			t.Fatalf("tune = %+v", result)
		}
		h.eng.View(func(s *flow.State) {
			if !reflect.DeepEqual(original, *s.Runs[claim.RunID]) {
				t.Fatal("tuning changed a held run")
			}
			if d := s.Workstreams["default"].Dispatchers["build"]; d.Revision != ref.Revision || d.ConfigRevision != result.Events[0].Seq {
				t.Fatalf("revision = %+v", d)
			}
		})
	}
	unchanged := h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{}))
	if unchanged.Dispatcher.Outcome != "unchanged" || len(unchanged.Dispatcher.AffectedRuns) != 0 {
		t.Fatalf("unchanged = %+v", unchanged.Dispatcher)
	}
	h.eng = h.reload()
	replay := h.ok(h.eng.Claim(hosted, "runner", "claim", "runner", "default", "I1.1"))
	if !replay.Duplicate {
		t.Fatal("held claim did not replay")
	}
}

func TestPendingDispatcherDrainAndVerification(t *testing.T) {
	for _, closure := range []string{"confirmed", "unconfirmed", "wrong-dispatcher", "unaffiliated", "token", "expiry", "expiry-unrecorded", "drop"} {
		t.Run(closure, func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
			h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
			h.backlog(1)
			h.approvedItem("I1", 2)
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
			added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
			ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
			hosted := flow.WithDispatcher(ctx(), ref)
			first := h.ok(h.eng.Claim(hosted, "runner", "claim", "runner", "default", "I1.1"))
			run, _ := flow.ClaimFrom(first)
			grant, err := h.eng.RunGrant(first.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			if closure != "expiry-unrecorded" {
				h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", run.RunID, "T1", []string{"status"}))
			}
			change := h.ok(h.eng.SetDispatcher(ctx(), "pat", "pending", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
			if len(change.Events) != 1 || change.Events[0].Type != flow.EvDispatcherUpdatePending || !slices.Equal(change.Dispatcher.PendingRuns, []string{run.RunID}) {
				t.Fatalf("pending = %+v", change)
			}
			replayedClaim := h.ok(h.eng.Claim(hosted, "runner", "claim", "runner", "default", "I1.1"))
			grant, err = h.eng.RunGrant(replayedClaim.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			_, err = h.eng.Claim(hosted, "runner", "new-claim", "runner", "default", "I1.2")
			wantCode(t, err, flow.CodeConflict)
			h.eng = h.reload()
			status, err := h.eng.DispatcherStatus("default", "build")
			if err != nil || status.PendingUpdate == nil {
				t.Fatalf("pending status = %+v, %v", status, err)
			}
			var closed flow.Result
			switch closure {
			case "confirmed":
				closed = h.ok(h.eng.ReleaseRunWith(hosted, "runner", "close", run.RunID, true))
			case "wrong-dispatcher":
				wrong := ref
				wrong.Revision++
				closed = h.ok(h.eng.ReleaseRunWith(flow.WithDispatcher(ctx(), wrong), "runner", "close", run.RunID, true))
			case "unaffiliated":
				closed = h.ok(h.eng.ReleaseRunWith(ctx(), "runner", "close", run.RunID, true))
			case "token":
				closed = h.ok(h.eng.ReleaseRunWith(flow.WithRunGrant(hosted, grant), "runner", "close", run.RunID, true))
			case "expiry", "expiry-unrecorded":
				h.clock.now = run.LeaseUntil.Add(time.Hour * 3)
				closed = h.ok(h.eng.Tick(ctx()))
			case "drop":
				closed = h.ok(h.eng.DropSlice(ctx(), "pat", "close", "I1.1", "finished elsewhere"))
			default:
				closed = h.ok(h.eng.ReleaseRun(hosted, "runner", "close", run.RunID))
			}
			expectHold := closure != "confirmed" && closure != "drop"
			holds := 0
			var hold flow.Flag
			for _, event := range closed.Events {
				if event.Type == flow.EvFlagRaised {
					holds++
				}
			}
			if (holds != 0) != expectHold {
				t.Fatalf("close events = %+v", closed.Events)
			}
			h.eng = h.reload()
			h.eng.View(func(s *flow.State) {
				d := s.Workstreams["default"].Dispatchers["build"]
				if d.Pending != nil || d.Runner != "next" || d.Revision == ref.Revision {
					t.Fatalf("not promoted: %+v", d)
				}
				for _, f := range s.Flags {
					if f.UnconfirmedRemote != nil {
						hold = *f
					}
				}
				if !s.Runs[run.RunID].Closed {
					t.Fatal("run not closed")
				}
			})
			events := h.eng.EventsAfter(0, 1000)
			promoted := events[len(events)-1]
			if promoted.Type != flow.EvDispatcherSet || promoted.Actor != "metronome" || promoted.Auth != nil {
				t.Fatalf("promotion = %+v", promoted)
			}
			retry := h.ok(h.eng.SetDispatcher(ctx(), "pat", "pending", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
			if !retry.Duplicate || !reflect.DeepEqual(retry.Dispatcher, change.Dispatcher) {
				t.Fatalf("replay changed outcome: %+v", retry)
			}
			if expectHold {
				if hold.Ask != flow.AskVerify || hold.Owner != "pat" || hold.UnconfirmedRemote.RunID != run.RunID {
					t.Fatalf("hold = %+v", hold)
				}
				_, err = h.eng.Claim(ctx(), "other", "", "other", "default", "I1.1")
				wantCode(t, err, flow.CodeConflict)
				_, err = h.eng.ResolveFlag(flow.WithRunGrant(ctx(), grant), "runner", "", hold.ID, "done")
				wantCode(t, err, flow.CodeForbidden)
				h.ok(h.eng.Tick(ctx()))
				h.eng.View(func(s *flow.State) {
					if s.Flags[hold.ID].Closed {
						t.Fatal("tick closed the hold")
					}
				})
				h.ok(h.eng.ResolveFlag(ctx(), "pat", "", hold.ID, "verified platform stopped"))
				h.ok(h.eng.Claim(ctx(), "other", "", "other", "default", "I1.1"))
			} else if closure == "drop" {
				_, err = h.eng.Claim(ctx(), "other", "", "other", "default", "I1.1")
				wantCode(t, err, flow.CodeConflict)
			}
		})
	}
}

func TestPendingDispatcherPatchAndRevert(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
	h.backlog(1)
	h.approvedItem("I1", 1)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
	h.ok(h.eng.Claim(flow.WithDispatcher(ctx(), ref), "runner", "", "runner", "default", "I1.1"))
	h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
	h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Concurrency: new(4)}))
	h.eng.View(func(s *flow.State) {
		if d := s.Workstreams["default"].Dispatchers["build"]; d.Pending.Spec.Runner != "next" || d.Pending.Spec.Concurrency != 4 {
			t.Fatalf("pending patch lost fields: %+v", d)
		}
	})
	reverted := h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("runner")}))
	if reverted.Dispatcher.Outcome != "applied_in_place" {
		t.Fatalf("revert = %+v", reverted)
	}
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Pending != nil || d.Concurrency != 4 || d.Revision != ref.Revision || s.Runs["R1"].Closed {
			t.Fatalf("revert = %+v", d)
		}
	})
}

func TestPendingHandoffHoldReplaysAndSurvivesCleanup(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
	h.backlog(1)
	h.approvedItem("I1", 1)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "laptop", true
	add := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: add.Events[0].Seq}
	result := h.ok(h.eng.Claim(flow.WithDispatcher(ctx(), ref), "pat", "", "laptop", "default", "I1.1"))
	claim, _ := flow.ClaimFrom(result)
	h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
	expected := &flow.HandoffExpected{Items: []string{"I1"}, Runs: []string{claim.RunID}}
	moved := h.ok(h.eng.HandOffExpected(ctx(), "pat", "move", "laptop", "cloud", "", "", true, expected))
	if len(moved.Events) != 3 || moved.Events[2].Type != flow.EvFlagRaised {
		t.Fatalf("handoff = %+v", moved)
	}
	h.eng = h.reload()
	retry := h.ok(h.eng.HandOffExpected(ctx(), "pat", "move", "laptop", "cloud", "", "", true, expected))
	if !retry.Duplicate || !reflect.DeepEqual(retry.Events, moved.Events) {
		t.Fatalf("replay = %+v", retry)
	}
	_, err := h.eng.Claim(ctx(), "cloud", "", "cloud", "default", "I1.1")
	wantCode(t, err, flow.CodeConflict)
	h.clock.now = h.clock.now.Add(24 * time.Hour)
	h.ok(h.eng.Tick(ctx()))
	h.eng.View(func(s *flow.State) {
		if s.Flags["F2"].UnconfirmedRemote == nil || s.Flags["F2"].Closed {
			t.Fatal("verification hold lost")
		}
	})
}

func TestPendingRemoteHandProposalAndDecline(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
	h.backlog(1)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Stage, spec.Remote = "plan", "worker", "planner", "plan", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "plan", Origin: "stored", Revision: added.Events[0].Seq}
	claim, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(flow.WithDispatcher(ctx(), ref), "planner", "", "planner", "default", "I1")))
	h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "plan", flow.DispatcherPatch{Runner: new("next")}))
	proposed := h.ok(h.eng.ProposePlan(ctx(), "hand-planner", "hand", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}, "pat"))
	found := false
	for _, event := range proposed.Events {
		if event.Type == flow.EvFlagRaised && strings.Contains(string(event.Data), "unconfirmed_remote") {
			found = true
		}
	}
	if !found {
		t.Fatal("hand proposal lost the remote termination obligation")
	}
	h.ok(h.eng.SendBackPlan(ctx(), "pat", "decline", "I1", "revise"))
	h.eng = h.reload()
	_, err := h.eng.ClaimPlan(ctx(), "other", "", "other", "default", "I1")
	wantCode(t, err, flow.CodeConflict)
	h.eng.View(func(s *flow.State) {
		for _, flag := range s.Flags {
			if flag.UnconfirmedRemote != nil && (flag.Closed || flag.UnconfirmedRemote.RunID != claim.RunID) {
				t.Fatalf("lost hold: %+v", flag)
			}
		}
	})
}

func TestPendingRemoteCompletionCannotBypassVerification(t *testing.T) {
	for _, stage := range []string{"execute", "flag", "plan", "release"} {
		t.Run(stage, func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
			h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
			if stage == "release" {
				h.readyRelease(2)
			} else {
				h.backlog(1)
				if stage != "plan" {
					h.approvedItem("I1", 1)
				}
			}
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
			if stage == "plan" || stage == "release" {
				spec.Stage = stage
			}
			added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
			ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
			hosted := flow.WithDispatcher(ctx(), ref)
			var result flow.Result
			var runID string
			switch stage {
			case "plan":
				result = h.ok(h.eng.ClaimPlan(hosted, "runner", "", "runner", "default", "I1"))
				c, _ := flow.PlanClaimFrom(result)
				runID = c.RunID
			case "release":
				result = h.ok(h.eng.ClaimRelease(hosted, "runner", "", flow.ReleaseClaimRequest{Runner: "runner", Item: "I1"}))
				c, _ := flow.ReleaseClaimFrom(result)
				runID = c.RunID
			default:
				result = h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.1"))
				c, _ := flow.ClaimFrom(result)
				runID = c.RunID
			}
			h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", runID, "T1", []string{"status"}))
			h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
			switch stage {
			case "execute":
				h.toReview("I1.1")
				h.ok(h.eng.PRChangesRequested(ctx(), "github", "", "I1.1", "rev"))
			case "flag":
				h.ok(h.eng.FlagRun(ctx(), "runner", "", runID, flow.AskAnswer, "Continue?", "pat"))
				for _, flag := range h.engFlags() {
					if !flag.Closed && flag.UnconfirmedRemote == nil && flag.Ask == flow.AskAnswer {
						h.ok(h.eng.ResolveFlag(ctx(), "pat", "", flag.ID, "continue"))
					}
				}
			case "plan":
				h.ok(h.eng.ProposePlanForRun(ctx(), "runner", "", runID, "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}))
				h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "revise"))
			case "release":
				h.ok(h.eng.ReportRelease(ctx(), "runner", "", runID, flow.ReleaseReport{Outcome: "failed", Reason: "retry"}))
			}
			h.eng = h.reload()
			var err error
			switch stage {
			case "plan":
				_, err = h.eng.ClaimPlan(ctx(), "other", "", "other", "default", "I1")
			case "release":
				_, err = h.eng.ClaimRelease(ctx(), "other", "", flow.ReleaseClaimRequest{Runner: "other", Item: "I1"})
			default:
				_, err = h.eng.Claim(ctx(), "other", "", "other", "default", "I1.1")
			}
			wantCode(t, err, flow.CodeConflict)
			found := false
			for _, flag := range h.engFlags() {
				if flag.UnconfirmedRemote != nil && !flag.Closed {
					found = true
				}
			}
			if !found {
				t.Fatal("completion lost the platform verification hold")
			}
		})
	}
}

func (h *harness) engFlags() []flow.Flag {
	var out []flow.Flag
	h.eng.View(func(s *flow.State) {
		for _, flag := range s.Flags {
			out = append(out, *flag)
		}
	})
	return out
}

func TestPendingRemoteReworkMergeIsPermanentlyTerminal(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
	h.backlog(1)
	h.approvedItem("I1", 1)
	h.claim("runner")
	h.queueRework("I1.1")
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
	hosted := flow.WithDispatcher(ctx(), ref)
	claim, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.1")))
	h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", claim.RunID, "T1", []string{"status"}))
	h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
	result := h.mergeRework("I1.1", flow.MergedPR{Repo: "acme/app", Number: 10, HeadSHA: "sha-I1.1", PushedBy: "sam", ChecksGreen: true})
	for _, ev := range result.Events {
		if ev.Type == flow.EvFlagRaised && strings.Contains(string(ev.Data), "unconfirmed_remote") {
			t.Fatalf("terminal merge acquired hold: %+v", ev)
		}
	}
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		if d := s.Workstreams["default"].Dispatchers["build"]; d.Pending != nil || d.Runner != "next" {
			t.Fatalf("not promoted: %+v", d)
		}
		if !strings.Contains(s.Runs[claim.RunID].LastNote, "may still be running") {
			t.Fatal("lost platform warning")
		}
	})
	_, err := h.eng.Claim(ctx(), "other", "", "other", "default", "I1.1")
	wantCode(t, err, flow.CodeConflict)
}

func TestRemoteExpiryWithoutPendingRemainsClaimable(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
	h.backlog(1)
	h.approvedItem("I1", 1)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
	claim, _ := flow.ClaimFrom(h.ok(h.eng.Claim(flow.WithDispatcher(ctx(), ref), "runner", "", "runner", "default", "I1.1")))
	h.clock.now = claim.LeaseUntil.Add(time.Second)
	h.ok(h.eng.Tick(ctx()))
	for _, flag := range h.engFlags() {
		if flag.UnconfirmedRemote != nil {
			t.Fatal("ordinary expiry raised remote hold")
		}
	}
	h.ok(h.eng.Claim(ctx(), "other", "", "other", "default", "I1.1"))
}

func TestPendingRemoteDirectReleaseDone(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
	h.backlog(1)
	h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", "default", flow.PartialReleaseSettings{ClaimTiers: new("all")}))
	h.approvedItemAt("I1", 1, 1)
	h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Stage, spec.Remote = "build", "worker", "runner", "release", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
	claim, _ := flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(flow.WithDispatcher(ctx(), ref), "runner", "", flow.ReleaseClaimRequest{Runner: "runner", Item: "I1"})))
	h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", claim.RunID, released))
	h.wantDone("I1")
	for _, flag := range h.engFlags() {
		if flag.UnconfirmedRemote != nil {
			t.Fatal("terminal release raised remote hold")
		}
	}
	h.eng.View(func(s *flow.State) {
		if s.Workstreams["default"].Dispatchers["build"].Pending != nil {
			t.Fatal("not promoted")
		}
	})
}

func TestPendingRemotePlanDropIsPermanentlyTerminal(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
	h.backlog(1)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Stage, spec.Remote = "build", "worker", "runner", "plan", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
	hosted := flow.WithDispatcher(ctx(), ref)
	claim, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(hosted, "runner", "", "runner", "default", "I1")))
	h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", claim.RunID, "T1", []string{"status"}))
	h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
	h.ok(h.eng.DropPlan(ctx(), "pat", "", "I1"))
	h.eng = h.reload()
	for _, flag := range h.engFlags() {
		if flag.UnconfirmedRemote != nil {
			t.Fatal("permanent plan drop raised hold")
		}
	}
	h.eng.View(func(s *flow.State) {
		if d := s.Workstreams["default"].Dispatchers["build"]; d.Pending != nil || d.Revision == ref.Revision {
			t.Fatalf("not promoted: %+v", d)
		}
		run := s.Runs[claim.RunID]
		if !run.Closed || !strings.Contains(run.LastNote, "remote task T1") {
			t.Fatalf("missing platform warning: %+v", run)
		}
	})
	_, err := h.eng.ClaimPlan(ctx(), "other", "", "other", "default", "I1")
	wantCode(t, err, flow.CodeConflict)
}

func TestDispatcherTuningOutcomeNamesOpenAttributedRunsAndReplays(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.Loops = loopTestPolicy{}
		cfg.Limits.Execute = 5
	})
	h.backlog(1)
	h.approvedItem("I1", 5)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
	hosted := flow.WithDispatcher(ctx(), ref)
	closed, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.1")))
	h.ok(h.eng.ReleaseRun(hosted, "runner", "", closed.RunID))
	held, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.2")))
	h.ok(h.eng.Claim(ctx(), "runner", "", "runner", "default", "I1.3"))
	spec.Name = "other"
	other := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
	otherCtx := flow.WithDispatcher(ctx(), flow.DispatcherRef{Workstream: "default", Name: "other", Origin: "stored", Revision: other.Events[0].Seq})
	h.ok(h.eng.Claim(otherCtx, "runner", "", "runner", "default", "I1.4"))
	patch := flow.DispatcherPatch{Concurrency: new(3)}
	result := h.ok(h.eng.SetDispatcher(ctx(), "operator", "tune", "default", "build", patch))
	if result.Dispatcher == nil || result.Dispatcher.Outcome != "applied_in_place" || !slices.Equal(result.Dispatcher.AffectedRuns, []string{held.RunID}) || len(result.Dispatcher.PendingRuns) != 0 {
		t.Fatalf("tuning must name only open runs belonging to build: %+v", result.Dispatcher)
	}
	if len(result.Events) != 1 || result.Events[0].Type != flow.EvDispatcherTuned {
		t.Fatalf("tuning closed or reclaimed held work: %+v", result.Events)
	}
	var payload struct {
		Change *flow.DispatcherChange `json:"change"`
	}
	if err := json.Unmarshal(result.Events[0].Data, &payload); err != nil || !reflect.DeepEqual(payload.Change, result.Dispatcher) {
		t.Fatalf("event lost affected runs: %+v, %v", payload.Change, err)
	}
	h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.5"))
	h.eng = h.reload()
	replay := h.ok(h.eng.SetDispatcher(ctx(), "operator", "tune", "default", "build", patch))
	if !replay.Duplicate || !reflect.DeepEqual(replay.Dispatcher, result.Dispatcher) {
		t.Fatalf("replay changed the original affected runs: %+v", replay)
	}
}
