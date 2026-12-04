package flow_test

import (
	"context"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

type dispatcherFilePolicy struct {
	loopTestPolicy
	exists bool
}

func (p dispatcherFilePolicy) FileDispatcher(ws, name string) bool {
	return p.exists && ws == "default" && name == "build"
}

func addPauseTestDispatcher(h *harness) flow.DispatcherRef {
	h.t.Helper()
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "build", "worker", "runner"
	added := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
	return flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
}

func TestDispatcherPauseClaimFence(t *testing.T) {
	for _, origin := range []string{"stored", "config"} {
		for _, stage := range []string{"plan", "execute", "release"} {
			t.Run(origin+"/"+stage, func(t *testing.T) {
				h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = dispatcherFilePolicy{exists: origin == "config"} })
				h.backlog(3)
				ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: origin}
				if origin == "stored" {
					ref = addPauseTestDispatcher(h)
				}
				var claim func(context.Context, string, string) (flow.Result, error)
				prefix, kind := flow.EvFlagResolved, flow.EvSliceClaimed
				switch stage {
				case "plan":
					prefix, kind = flow.EvPlanStarted, flow.EvPlanClaimed
					claim = func(ctx context.Context, actor, id string) (flow.Result, error) {
						return h.eng.ClaimPlan(ctx, actor, id, "runner", "default", "")
					}
				case "execute":
					h.ok(h.eng.SetPlanGate(ctx(), "operator", "", "default", flow.PlanGate{Approval: "never"}))
					proposeWithToken(h, claimGatePlan(h))
					claim = func(ctx context.Context, actor, id string) (flow.Result, error) {
						return h.eng.Claim(ctx, actor, id, "runner", "default", "I1.1")
					}
				case "release":
					kind = flow.EvReleaseClaimed
					h.approvedItem("I1", 1)
					h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
					prior := h.claimRelease("runner", "I1")
					h.ok(h.eng.ReportRelease(ctx(), "runner", "", prior.RunID, releaseFailed))
					claim = func(ctx context.Context, actor, id string) (flow.Result, error) {
						return h.eng.ClaimRelease(ctx, actor, id, flow.ReleaseClaimRequest{Runner: "runner", Workstream: "default", Item: "I1"})
					}
				}
				identity := flow.WithAuth(ctx(), "https://example.com", "runner")
				hosted := flow.WithDispatcher(identity, ref)
				original := h.ok(claim(hosted, "runner", "claim"))
				wantEventTypes(t, original, prefix, kind)
				grant, err := h.eng.RunGrant(original.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				if stage != "plan" {
					h.ok(h.eng.ClaimPlan(hosted, "runner", "same-dispatcher-plan", "runner", "default", "I2"))
					other := ref
					other.Name = "another"
					h.ok(h.eng.ClaimPlan(flow.WithDispatcher(identity, other), "runner", "other-claim", "runner", "default", "I3"))
				}
				pause := h.ok(h.eng.PauseDispatcher(ctx(), "operator", "pause", "default", "build"))
				replay := h.ok(claim(hosted, "runner", "claim"))
				newGrant, err := h.eng.RunGrant(replay.RunToken)
				if err != nil || !replay.Duplicate || newGrant.RunID != grant.RunID || replay.RunToken == original.RunToken {
					t.Fatalf("replayed claim = %+v, grant error = %v", replay.Events, err)
				}
				refuse := func(ctx context.Context, actor, id string, claim func(context.Context, string, string) (flow.Result, error)) {
					t.Helper()
					before := len(h.eng.EventsAfter(0, 1000))
					result, err := claim(ctx, actor, id)
					wantCode(t, err, flow.CodeConflict)
					if result.RunToken != "" || len(result.Events) != 0 || len(h.eng.EventsAfter(0, 1000)) != before {
						t.Fatalf("refused claim %q changed the log or returned a token", id)
					}
				}
				refuse(hosted, "runner", "new", claim)
				refuse(hosted, "runner", "", claim)
				refuse(hosted, "someone-else", "claim", claim)
				refuse(flow.WithDispatcher(ctx(), ref), "runner", "claim", claim)
				other := ref
				other.Name = "another"
				refuse(flow.WithDispatcher(identity, other), "runner", "claim", claim)
				other = ref
				other.Revision++
				refuse(flow.WithDispatcher(identity, other), "runner", "claim", claim)
				if stage == "plan" {
					refuse(hosted, "runner", "claim", func(ctx context.Context, actor, id string) (flow.Result, error) {
						return h.eng.ClaimRelease(ctx, actor, id, flow.ReleaseClaimRequest{Runner: "runner", Workstream: "default"})
					})
				} else {
					refuse(hosted, "runner", "same-dispatcher-plan", claim)
					refuse(hosted, "runner", "other-claim", claim)
				}
				if stage == "plan" {
					h.clock.advance(h.cfg.Lease)
				} else {
					h.ok(h.eng.ReleaseRun(ctx(), "runner", "", grant.RunID))
				}
				refuse(hosted, "runner", "claim", claim)
				h.ok(h.eng.ResumeDispatcher(ctx(), "operator", "resume", "default", "build"))
				refuse(hosted, "runner", "claim", claim)
				for _, ev := range h.eng.EventsAfter(pause.Events[0].Seq, 1000) {
					if ev.Type == flow.EvSliceClaimed || ev.Type == flow.EvPlanClaimed || ev.Type == flow.EvReleaseClaimed {
						t.Fatalf("claim followed pause: %+v", ev)
					}
				}
				if result := h.ok(claim(identity, "runner", "claim")); !result.Duplicate || result.RunToken != "" {
					t.Fatal("identity-less claim replay changed")
				}
			})
		}
	}
}

func TestDispatcherPauseLifecycleAndStatus(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = dispatcherFilePolicy{exists: true} })
	h.ok(h.eng.CreateWorkstream(ctx(), "operator", "", "other", flow.PartialLimits{}))
	const ws, name = "default", "build"
	status := func(paused bool, open int) {
		t.Helper()
		got, err := h.eng.DispatcherStatus(ws, name)
		want := flow.DispatcherStatus{Workstream: ws, Name: name, Paused: paused, OpenRuns: open, Drained: paused && open == 0}
		if err != nil || got != want {
			t.Fatalf("status = %+v, %v; want %+v", got, err, want)
		}
	}
	wantEventTypes(t, h.ok(h.eng.PauseDispatcher(ctx(), "operator", "file-pause", ws, name)), flow.EvDispatcherPaused)
	wantEventTypes(t, h.ok(h.eng.PauseDispatcher(ctx(), "operator", "", ws, name)))
	_, err := h.eng.PauseDispatcher(ctx(), "operator", "file-pause", "other", name)
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.TickRequest(ctx(), "file-pause")
	wantCode(t, err, flow.CodeForbidden)
	h.cfg.Loops = dispatcherFilePolicy{}
	h.eng = h.reload()
	status(true, 0)
	wantEventTypes(t, h.ok(h.eng.ResumeDispatcher(ctx(), "operator", "file-resume", ws, name)), flow.EvDispatcherResumed)
	_, err = h.eng.ResumeDispatcher(ctx(), "operator", "file-resume", "other", name)
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.TickRequest(ctx(), "file-resume")
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.DispatcherStatus(ws, name)
	wantCode(t, err, flow.CodeNotFound)
	h.cfg.Loops = dispatcherFilePolicy{exists: true}
	h.eng = h.reload()
	h.ok(h.eng.PauseDispatcher(ctx(), "operator", "", ws, name))
	h.cfg.Loops = dispatcherFilePolicy{}
	h.eng = h.reload()
	ref := addPauseTestDispatcher(h)
	status(false, 0)
	h.backlog(1)
	h.approvedItem("I1", 3)
	claim := func(ref flow.DispatcherRef, slice string) string {
		t.Helper()
		claimed, ok := flow.ClaimFrom(h.ok(h.eng.Claim(flow.WithDispatcher(ctx(), ref), "runner", "", "runner", ws, slice)))
		if !ok {
			t.Fatal("no claim")
		}
		return claimed.RunID
	}
	claim(ref, "I1.1")
	h.clock.advance(time.Second)
	runner := "other"
	policyChange := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", ws, name, flow.DispatcherPatch{Runner: &runner}))
	ref.Revision = policyChange.Events[0].Seq
	adopted := claim(ref, "I1.2")
	h.ok(h.eng.RecordRemoteTask(flow.WithDispatcher(ctx(), ref), "runner", "", adopted, "T1", []string{"status"}))
	h.ok(h.eng.PauseDispatcher(ctx(), "operator", "", ws, name))
	h.eng = h.reload()
	if runs := h.eng.RecoverableRuns(ref, "runner", "execute", h.clock.now); len(runs) != 1 || runs[0].RunID != adopted {
		t.Fatalf("paused dispatcher cannot adopt: %+v", runs)
	}
	h.ok(h.eng.Claim(ctx(), "runner", "", "runner", ws, "I1.3"))
	status(true, 2)
	h.ok(h.eng.ReleaseRun(ctx(), "runner", "", adopted))
	status(true, 1)
	h.clock.advance(h.cfg.Lease - time.Second)
	status(true, 0)
	runner = "updated"
	h.ok(h.eng.SetDispatcher(ctx(), "operator", "", ws, name, flow.DispatcherPatch{Runner: &runner}))
	status(true, 0)
	h.ok(h.eng.ResumeDispatcher(ctx(), "operator", "", ws, name))
	wantEventTypes(t, h.ok(h.eng.ResumeDispatcher(ctx(), "operator", "", ws, name)))
	status(false, 0)
	h.ok(h.eng.PauseDispatcher(ctx(), "operator", "", ws, name))
	h.ok(h.eng.RemoveDispatcher(ctx(), "operator", "", ws, name))
	_, err = h.eng.DispatcherStatus(ws, name)
	wantCode(t, err, flow.CodeNotFound)
}

func TestDispatcherPauseBetweenClaimAndRetry(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.backlog(2)
	ref := addPauseTestDispatcher(h)
	hosted := flow.WithLoopRevision(flow.WithDispatcher(ctx(), ref), ref.Workstream, ref.Name, ref.Revision)
	type outcome struct {
		result flow.Result
		err    error
	}
	first, retry := make(chan outcome, 1), make(chan outcome, 1)
	paused := make(chan struct{})
	worker := func() outcome {
		result, err := h.eng.ClaimPlan(hosted, "runner", "lost-reply", "runner", ref.Workstream, "")
		return outcome{result, err}
	}
	go func() {
		first <- worker()
		<-paused
		retry <- worker()
	}()
	initial := <-first
	pause, pauseErr := h.eng.PauseDispatcher(ctx(), "operator", "pause", ref.Workstream, ref.Name)
	close(paused)
	replayed := <-retry
	if initial.err != nil || pauseErr != nil || replayed.err != nil || !replayed.result.Duplicate {
		t.Fatalf("original error %v, pause error %v, replay error %v, duplicate %t", initial.err, pauseErr, replayed.err, replayed.result.Duplicate)
	}
	before, _ := flow.PlanClaimFrom(initial.result)
	after, _ := flow.PlanClaimFrom(replayed.result)
	if before.RunID == "" || after.RunID != before.RunID || replayed.result.RunToken == "" {
		t.Fatalf("retry did not return the original claim: %v, %v", before, after)
	}
	_, err := h.eng.ClaimPlan(hosted, "runner", "new", "runner", ref.Workstream, "")
	wantCode(t, err, flow.CodeConflict)
	for _, ev := range h.eng.EventsAfter(pause.Events[0].Seq, 1000) {
		if ev.Type == flow.EvPlanClaimed {
			t.Fatalf("new claim after pause: %s", ev.Data)
		}
	}
}
