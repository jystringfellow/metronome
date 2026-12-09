package flow_test

import (
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestDispatchTokenFingerprintRecoveryAndFences(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 2)
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"}
	hosted := flow.WithDispatcher(ctx(), ref)
	result := h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.1"))
	claim, _ := flow.ClaimFrom(result)
	fingerprint := flow.DispatchTokenFingerprint{SHA256: strings.Repeat("ab", 32), Length: 40}
	for _, scope := range []struct {
		actor string
		ref   *flow.DispatcherRef
	}{
		{"different", &ref}, {"runner", nil}, {"runner", &flow.DispatcherRef{Workstream: "default", Name: "different", Origin: "config"}},
	} {
		context := ctx()
		if scope.ref != nil {
			context = flow.WithDispatcher(context, *scope.ref)
		}
		_, err := h.eng.RecordDispatchTokens(context, scope.actor, "", claim.RunID, []flow.DispatchTokenFingerprint{fingerprint})
		wantCode(t, err, flow.CodeConflict)
	}
	for _, invalid := range []flow.DispatchTokenFingerprint{{SHA256: "not-a-hash", Length: 40}, {SHA256: fingerprint.SHA256}, {SHA256: fingerprint.SHA256, Length: -1}, {SHA256: fingerprint.SHA256, Length: 1<<20 + 1}} {
		_, err := h.eng.RecordDispatchTokens(hosted, "runner", "", claim.RunID, []flow.DispatchTokenFingerprint{invalid})
		wantCode(t, err, flow.CodeInvalid)
	}
	h.ok(h.eng.RecordDispatchTokens(hosted, "runner", "", claim.RunID, nil))
	h.ok(h.eng.RecordDispatchTokens(hosted, "runner", "", claim.RunID, []flow.DispatchTokenFingerprint{fingerprint, fingerprint}))
	if duplicate := h.ok(h.eng.RecordDispatchTokens(hosted, "runner", "", claim.RunID, []flow.DispatchTokenFingerprint{fingerprint})); len(duplicate.Events) != 0 {
		t.Fatal("fingerprints were not deduplicated")
	}
	h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", claim.RunID, "T1", []string{"status"}))
	recovered := h.reload().RecoverableRuns(ref, "runner", "execute", h.clock.now)
	if len(recovered) != 1 || !recovered[0].DispatchTokensTracked || len(recovered[0].DispatchTokenFingerprints) != 1 || recovered[0].DispatchTokenFingerprints[0] != fingerprint {
		t.Fatal("fingerprints did not survive replay")
	}
	recovered[0].DispatchTokenFingerprints[0].SHA256 = "changed"
	again := h.eng.RecoverableRuns(ref, "runner", "execute", h.clock.now)
	if again[0].DispatchTokenFingerprints[0] != fingerprint {
		t.Fatal("recovery exposed mutable state")
	}
	h.ok(h.eng.ReleaseRun(hosted, "runner", "", claim.RunID))
	_, err := h.eng.RecordDispatchTokens(hosted, "runner", "", claim.RunID, []flow.DispatchTokenFingerprint{fingerprint})
	wantCode(t, err, flow.CodeConflict)
}
