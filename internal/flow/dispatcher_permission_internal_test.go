package flow

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCompletionAdmissionBeforeReconciliationAndReplay(t *testing.T) {
	storage := &archiveReceiptStore{}
	cfg := DefaultConfig()
	cfg.SignIn = true
	now := time.Now()
	engine, err := NewEngine(t.Context(), cfg, storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	must := func(result Result, err error) Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	must(engine.CreateWorkstream(t.Context(), "owner", "", "team", PartialLimits{}))
	must(engine.CreateWorkstream(t.Context(), "other-owner", "", "other", PartialLimits{}))
	must(engine.AddCollaborator(t.Context(), "owner", "", "team", "sam"))
	must(engine.AddCollaborator(t.Context(), "other-owner", "", "other", "lee"))
	must(engine.SyncBacklog(t.Context(), "owner", "", "team", []BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}))
	claimed := must(engine.ClaimPlan(t.Context(), "sam", "", "planner", "team", "I1"))
	claim, _ := PlanClaimFrom(claimed)
	grant, err := engine.RunGrant(claimed.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	// A recorded callback must still require current admission on replay.
	must(engine.ProposeRunPlanWithConfirmation(t.Context(), "sam", "complete", claim.RunID, "I1", []SliceSpec{{Title: "Example", Repo: "acme/app"}}, nil, false))
	must(engine.RemoveCollaborator(t.Context(), "owner", "", "team", "sam"))
	now = now.Add(2 * cfg.Lease)
	engine.uncertainSlackReceipt = &Event{}
	storage.loadErr = errors.New("receipt reconciliation reached store")
	beforeLoads, beforeSeq := storage.loads, engine.LastSeq()
	commands := map[string]func(context.Context, string, string) (Result, error){
		"submit": func(ctx context.Context, actor, key string) (Result, error) {
			return engine.SubmitHead(ctx, actor, key, claim.RunID, "example/complete", "", nil, LiveReplies{})
		},
		"submit-confirmed": func(ctx context.Context, actor, key string) (Result, error) {
			return engine.SubmitHeadWithConfirmation(ctx, actor, key, claim.RunID, "example/complete", "", nil, LiveReplies{}, true)
		},
		"release": func(ctx context.Context, actor, key string) (Result, error) {
			return engine.ReleaseRun(ctx, actor, key, claim.RunID)
		},
		"release-confirmed": func(ctx context.Context, actor, key string) (Result, error) {
			return engine.ReleaseRunWith(ctx, actor, key, claim.RunID, true)
		},
		"propose": func(ctx context.Context, actor, key string) (Result, error) {
			return engine.ProposeRunPlan(ctx, actor, key, claim.RunID, "I1", nil, nil)
		},
		"propose-confirmed": func(ctx context.Context, actor, key string) (Result, error) {
			return engine.ProposeRunPlanWithConfirmation(ctx, actor, key, claim.RunID, "I1", nil, nil, true)
		},
		"report": func(ctx context.Context, actor, key string) (Result, error) {
			return engine.ReportRelease(ctx, actor, key, claim.RunID, ReleaseReport{})
		},
		"report-confirmed": func(ctx context.Context, actor, key string) (Result, error) {
			return engine.ReportReleaseWithConfirmation(ctx, actor, key, claim.RunID, ReleaseReport{}, true)
		},
	}
	for name, command := range commands {
		for _, actor := range []string{"visitor", "lee", "sam"} {
			for _, key := range []string{"fresh", "complete"} {
				t.Run(name+"/"+actor+"/"+key, func(t *testing.T) {
					result, err := command(t.Context(), actor, key)
					if CodeOf(err) != CodeForbidden || len(result.Events) != 0 || engine.LastSeq() != beforeSeq || storage.loads != beforeLoads {
						t.Fatalf("result=%+v err=%v seq=%d loads=%d", result, err, engine.LastSeq(), storage.loads)
					}
				})
			}
		}
		for _, scoped := range []RunGrant{grant, {RunID: "R-other", Actor: "owner"}} {
			result, err := command(WithRunGrant(t.Context(), scoped), "owner", "complete")
			if CodeOf(err) != CodeForbidden || len(result.Events) != 0 || engine.LastSeq() != beforeSeq || storage.loads != beforeLoads {
				t.Fatalf("%s scoped refusal: %+v %v", name, result, err)
			}
		}
	}
	// Admitted callbacks retain receipt recovery before normal command processing.
	_, err = engine.ReleaseRunWith(t.Context(), "owner", "", claim.RunID, false)
	if !errors.Is(err, storage.loadErr) || storage.loads != beforeLoads+1 {
		t.Fatalf("authorized reconciliation: %v loads=%d", err, storage.loads)
	}
}

func TestRemoteHoldAdmissionBeforeReceiptReconciliation(t *testing.T) {
	storage := &archiveReceiptStore{}
	cfg := DefaultConfig()
	cfg.SignIn = true
	cfg.Operators = []string{"operator"}
	engine, err := NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(result Result, err error) Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	must(engine.CreateWorkstream(t.Context(), "owner", "", "team", PartialLimits{}))
	must(engine.AddCollaborator(t.Context(), "owner", "", "team", "member"))
	must(engine.SyncBacklog(t.Context(), "owner", "", "team", []BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "former-member"}}))
	// Seed a recorded hold to isolate admission from dispatcher closure behavior.
	d := engine.newDecider(engine.clock(), "metronome", "hold")
	d.emit(EvFlagRaised, flagRaised{FlagID: "F1", Subject: Subject{Kind: SubjectItem, ID: "I1"}, Ask: AskVerify, Owner: "addressed", Question: "Verify remote termination", UnconfirmedRemote: &UnconfirmedRemoteHold{RunID: "R1"}})
	must(engine.commit(t.Context(), d))
	engine.uncertainSlackReceipt = &Event{}
	storage.loadErr = errors.New("receipt reconciliation reached store")
	beforeLoads, beforeSeq := storage.loads, engine.LastSeq()
	for _, actor := range []string{"visitor", "member", "former-member"} {
		for _, key := range []string{"fresh", "hold"} {
			result, err := engine.ResolveFlagAsOwner(t.Context(), actor, key, "F1", "checked", "addressed")
			if CodeOf(err) != CodeForbidden || len(result.Events) != 0 || engine.LastSeq() != beforeSeq || storage.loads != beforeLoads {
				t.Fatalf("%s: %+v %v seq=%d loads=%d", actor, result, err, engine.LastSeq(), storage.loads)
			}
		}
	}
	_, err = engine.ResolveFlag(WithRunGrant(t.Context(), RunGrant{Actor: "addressed", RunID: "R1"}), "addressed", "", "F1", "checked")
	if CodeOf(err) != CodeForbidden || storage.loads != beforeLoads {
		t.Fatalf("run token reached reconciliation: %v", err)
	}
	for _, actor := range []string{"addressed", "owner", "operator"} {
		_, err = engine.ResolveFlag(t.Context(), actor, "", "F1", "checked")
		if !errors.Is(err, storage.loadErr) {
			t.Fatalf("%s authorized reconciliation: %v", actor, err)
		}
	}
}
