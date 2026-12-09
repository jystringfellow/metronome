package flow_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

type dispatcherAppendFailure struct {
	flow.Store
	calls, failAt int
}

func (s *dispatcherAppendFailure) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	s.calls++
	if s.calls == s.failAt {
		return nil, errors.New("injected dispatcher append failure")
	}
	return s.Store.Append(ctx, events)
}

func TestPendingDispatcherClosureAtomicityAndPromotionRetry(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprint(failAt), func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
			h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
			h.backlog(1)
			h.approvedItem("I1", 1)
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
			added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
			ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
			hosted := flow.WithDispatcher(ctx(), ref)
			claim, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.1")))
			h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
			injected := &dispatcherAppendFailure{Store: h.store, failAt: failAt}
			engine, err := flow.NewEngine(ctx(), h.cfg, injected, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			result, err := engine.ReleaseRun(hosted, "runner", "close", claim.RunID)
			if failAt == 1 {
				if err == nil {
					t.Fatal("closure append unexpectedly succeeded")
				}
				engine.View(func(s *flow.State) {
					if s.Runs[claim.RunID].Closed {
						t.Fatal("failed append closed the run")
					}
					for _, flag := range s.Flags {
						if flag.UnconfirmedRemote != nil {
							t.Fatal("failed append persisted a hold")
						}
					}
				})
				injected.failAt = 0
				result = h.ok(engine.ReleaseRun(hosted, "runner", "close", claim.RunID))
			} else {
				if err != nil || len(result.Events) != 2 || len(result.Notes) == 0 {
					t.Fatalf("durable close not reported after promotion failure: %+v, %v", result, err)
				}
				engine.View(func(s *flow.State) {
					if !s.Runs[claim.RunID].Closed || s.Workstreams["default"].Dispatchers["build"].Pending == nil {
						t.Fatal("lost close/pending boundary")
					}
					foundHold := false
					for _, flag := range s.Flags {
						foundHold = foundHold || (!flag.Closed && flag.UnconfirmedRemote != nil && flag.UnconfirmedRemote.RunID == claim.RunID)
					}
					if !foundHold {
						t.Fatal("promotion failure lost the committed verification hold")
					}
				})
				engine = h.reload()
				h.ok(engine.Tick(ctx()))
			}
			retry := h.ok(engine.ReleaseRun(hosted, "runner", "close", claim.RunID))
			if !retry.Duplicate || len(retry.Events) != 2 {
				t.Fatalf("close did not replay: %+v", retry)
			}
			engine.View(func(s *flow.State) {
				if s.Workstreams["default"].Dispatchers["build"].Pending != nil {
					t.Fatal("promotion not recovered")
				}
				holds := 0
				for _, flag := range s.Flags {
					if flag.UnconfirmedRemote != nil {
						holds++
					}
				}
				if holds != 1 {
					t.Fatalf("holds=%d, want one", holds)
				}
			})
		})
	}
}

func TestPendingRemoteAmendWithdrawalAndTimeout(t *testing.T) {
	for _, scenario := range []string{"withdrawal", "timeout"} {
		t.Run(scenario, func(t *testing.T) {
			h := amendHarness(t, true, false)
			h.cfg.Loops = loopTestPolicy{}
			h.eng = h.reload()
			h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
			decideAmend(h, "", 2, "JSON")
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Stage, spec.Remote = "plan", "worker", "planner", "plan", true
			added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
			ref := flow.DispatcherRef{Workstream: "default", Name: "plan", Origin: "stored", Revision: added.Events[0].Seq}
			claim, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(flow.WithDispatcher(ctx(), ref), "planner", "", "planner", "default", "I1")))
			if scenario == "timeout" {
				data, err := json.Marshal(map[string]any{"flag_id": fmt.Sprintf("F%d", len(h.engFlags())+1), "subject": flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, "ask": flow.AskAnswer, "question": "Which example?", "owner": "pat", "timeout_at": h.clock.now.Add(time.Minute)})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.store.Append(ctx(), []flow.Event{{ID: "amend-timer-ask", Type: flow.EvFlagRaised, Actor: "pat", At: h.clock.now, Data: data}}); err != nil {
					t.Fatal(err)
				}
				h.eng = h.reload()
			}
			h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "plan", flow.DispatcherPatch{Runner: new("next")}))
			var closed flow.Result
			if scenario == "withdrawal" {
				closed = h.ok(h.eng.SendBackPlan(ctx(), "pat", "withdraw", "I1", "Revisit the baseline"))
			} else {
				h.clock.advance(2 * time.Minute)
				h.eng.View(func(s *flow.State) {
					if run := s.Runs[claim.RunID]; run.Closed || !h.clock.now.Before(run.LeaseUntil) {
						t.Fatalf("amend timeout must precede lease expiry: %+v", run)
					}
				})
				closed = h.ok(h.eng.Tick(ctx()))
				for _, ev := range closed.Events {
					if ev.Type == flow.EvAmendParked {
						t.Fatal("same-tick timeout parked past verification")
					}
				}
			}
			holds := 0
			for _, ev := range closed.Events {
				if ev.Type == flow.EvFlagRaised {
					holds++
				}
			}
			if holds != 1 {
				t.Fatalf("closure did not atomically add a hold: %+v", closed)
			}
			h.eng = h.reload()
			h.eng.View(func(s *flow.State) {
				if !s.Runs[claim.RunID].Closed || s.Runs[claim.RunID].ClosedReason != flow.CloseSuperseded {
					t.Fatal("wrong amend closure")
				}
				if s.Workstreams["default"].Dispatchers["plan"].Pending != nil {
					t.Fatal("pending not promoted")
				}
			})
			h.clock.advance(48 * time.Hour)
			h.ok(h.eng.Tick(ctx()))
			_, err := h.eng.ClaimPlan(ctx(), "other", "", "other", "default", "I1")
			wantCode(t, err, flow.CodeConflict)
			found := false
			for _, flag := range h.engFlags() {
				if flag.UnconfirmedRemote != nil && !flag.Closed {
					found = true
				}
			}
			if !found {
				t.Fatal("amend cleanup lost verification")
			}
		})
	}
}
