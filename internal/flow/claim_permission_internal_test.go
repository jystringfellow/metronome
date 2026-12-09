package flow

import (
	"errors"
	"testing"
)

func TestWildcardReplayRefusesBeforeSlackReceiptReconciliation(t *testing.T) {
	for _, action := range []string{"claim", "handoff"} {
		t.Run(action, func(t *testing.T) {
			storage := &archiveReceiptStore{}
			cfg := DefaultConfig()
			cfg.SignIn = true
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
			for _, ws := range []string{"team", "other"} {
				must(engine.CreateWorkstream(t.Context(), "owner", "", ws, PartialLimits{}))
				must(engine.AddCollaborator(t.Context(), "owner", "", ws, "sam"))
			}
			must(engine.SyncBacklog(t.Context(), "owner", "", "team", []BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "sam"}}))
			retry := func(key string) (Result, error) {
				if action == "handoff" {
					return engine.HandOff(t.Context(), "sam", key, "laptop", "cloud", "", "", false)
				}
				return engine.ClaimPlan(t.Context(), "sam", key, "planner", "", "")
			}
			must(retry("wildcard-write"))
			must(engine.RemoveCollaborator(t.Context(), "owner", "", "team", "sam"))
			engine.uncertainSlackReceipt = &Event{}
			storage.loadErr = errors.New("receipt reconciliation reached store")
			beforeLoads, beforeSeq := storage.loads, engine.LastSeq()
			result, err := retry("wildcard-write")
			if CodeOf(err) != CodeForbidden || len(result.Events) != 0 || engine.LastSeq() != beforeSeq || storage.loads != beforeLoads {
				t.Fatalf("retry: code=%s events=%d seq=%d loads=%d error=%v", CodeOf(err), len(result.Events), engine.LastSeq(), storage.loads, err)
			}
			_, err = retry("fresh-write")
			if !errors.Is(err, storage.loadErr) || storage.loads != beforeLoads+1 {
				t.Fatalf("authorized wildcard reconciliation: %v loads=%d", err, storage.loads)
			}
		})
	}
}
