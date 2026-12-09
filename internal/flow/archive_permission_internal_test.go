package flow

import (
	"context"
	"errors"
	"testing"
)

type archiveReceiptStore struct {
	holdTestStore
	loads   int
	loadErr error
}

func (s *archiveReceiptStore) Load(ctx context.Context) ([]Event, error) {
	s.loads++
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	return s.holdTestStore.Load(ctx)
}

func TestArchiveRefusesBeforeSlackReceiptReconciliation(t *testing.T) {
	storage := &archiveReceiptStore{}
	cfg := DefaultConfig()
	cfg.SignIn = true
	cfg.Operators = []string{"operator"}
	engine, err := NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	engine.uncertainSlackReceipt = &Event{}
	storage.loadErr = errors.New("receipt reconciliation reached store")
	beforeLoads, beforeSeq := storage.loads, engine.LastSeq()
	for _, archive := range []bool{false, true} {
		for _, token := range []bool{false, true} {
			actor, ctx := "visitor", t.Context()
			if token {
				actor, ctx = "operator", WithRunGrant(ctx, RunGrant{Actor: "operator", RunID: "R1"})
			}
			result, err := engine.changeArchive(ctx, actor, "", "default", archive)
			if CodeOf(err) != CodeForbidden || len(result.Events) != 0 || engine.LastSeq() != beforeSeq || storage.loads != beforeLoads {
				t.Fatalf("archive=%v token=%v: %+v %v loads=%d", archive, token, result, err, storage.loads)
			}
		}
	}
	_, err = engine.ArchiveWorkstream(t.Context(), "operator", "", "default")
	if !errors.Is(err, storage.loadErr) || storage.loads != beforeLoads+1 {
		t.Fatalf("authorized reconciliation: %v loads=%d", err, storage.loads)
	}
}
