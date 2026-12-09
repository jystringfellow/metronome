package flow

import (
	"context"
	"encoding/hex"
	"slices"
)

// DispatchTokenFingerprint retains recognition of a credential without storing it.
// Length permits matching a credential embedded in output or an artifact.
type DispatchTokenFingerprint struct {
	SHA256 string `json:"sha256"`
	Length int    `json:"length"`
}

func (f DispatchTokenFingerprint) Valid() bool {
	decoded, err := hex.DecodeString(f.SHA256)
	return err == nil && len(decoded) == 32 && f.Length > 0 && f.Length <= 1<<20
}

type dispatchTokensRecorded struct {
	RunID        string                     `json:"run_id"`
	Fingerprints []DispatchTokenFingerprint `json:"fingerprints"`
}

// RecordDispatchTokens is restricted to the current in-process dispatcher and
// claimant. The caller must commit fingerprints before handing tokens to a child.
func (e *Engine) RecordDispatchTokens(ctx context.Context, actor, requestID, runID string, fingerprints []DispatchTokenFingerprint) (Result, error) {
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		run := d.s.Runs[runID]
		ref := DispatcherFrom(ctx)
		if run == nil || run.Closed || run.Claimant != actor || !d.now.Before(run.LeaseUntil) || ref == nil || run.Dispatcher == nil || *ref != *run.Dispatcher || !d.s.currentDispatcher(*ref) {
			return fail(CodeConflict, "run cannot record dispatch token fingerprints")
		}
		if len(fingerprints) > 256 || slices.ContainsFunc(fingerprints, func(f DispatchTokenFingerprint) bool { return !f.Valid() }) {
			return fail(CodeInvalid, "invalid dispatch token fingerprints")
		}
		var added []DispatchTokenFingerprint
		for _, fingerprint := range fingerprints {
			if !slices.Contains(run.DispatchTokenFingerprints, fingerprint) && !slices.Contains(added, fingerprint) {
				added = append(added, fingerprint)
			}
		}
		if !run.DispatchTokensTracked || len(added) > 0 {
			d.emit(EvDispatchTokensRecorded, dispatchTokensRecorded{RunID: runID, Fingerprints: added})
		}
		return nil
	})
}
