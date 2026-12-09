package flow_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

// failedRelease takes I1 through a merge and a failed release run, and returns the failure ask and the merged slice.
func (h *harness) failedRelease(evidence string) (flagID, mergedSlice string) {
	h.t.Helper()
	h.backlog(1)
	h.approvedItem("I1", 1)
	mergedSlice = h.claimAndApprove()
	h.ok(h.eng.PRMerged(ctx(), "github", "", mergedSlice, ""))
	run := h.claimRelease("runner", "")
	report := releaseFailed
	report.Evidence = evidence
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, report))
	return h.item("I1").ReleaseFailure, mergedSlice
}

func TestFixForwardAddsSliceAndReturnsToRelease(t *testing.T) {
	h := newHarness(t, nil)
	flag, merged := h.failedRelease("deploy log line 12")
	res := h.ok(h.eng.FixForward(ctx(), "pat", "ff-1", "I1", "the migration is missing"))
	if releaseEventCount(res, flow.EvReleaseFixForward) != 1 {
		t.Fatal(res.Events)
	}
	it := h.item("I1")
	if it.Status != flow.ItemExecuting || it.HoldsRelease || len(it.Slices) != 2 || it.ReleaseFailure != "" {
		t.Fatal(it)
	}
	added := h.slice(it.Slices[1])
	for _, want := range []string{"Health check failed", "deploy log line 12", "the migration is missing", "pat"} {
		if !strings.Contains(added.Notes, want) {
			t.Fatalf("slice notes miss %q: %s", want, added.Notes)
		}
	}
	if added.Repo != h.slice(merged).Repo || added.Status != flow.SliceQueued {
		t.Fatal(added)
	}
	// The failure answer stays in the release history, with the earlier attempt.
	attempts := h.releaseHistory().Attempts
	if len(attempts) != 1 || attempts[0].FailureResolution == nil || attempts[0].FailureResolution.ID != flag ||
		!strings.Contains(attempts[0].FailureResolution.Answer, "the migration is missing") || attempts[0].Evidence != "deploy log line 12" {
		t.Fatal(attempts)
	}
	// The new slice goes through execute, review and merge, then the item holds Release again.
	second := h.claimAndApprove()
	if second != added.ID {
		t.Fatal(second, added.ID)
	}
	h.ok(h.eng.PRMerged(ctx(), "github", "", second, ""))
	it = h.item("I1")
	if it.Status != flow.ItemReleasing || !it.HoldsRelease {
		t.Fatal(it)
	}
	run := h.claimRelease("runner", "")
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, released))
	if got := len(h.releaseHistory().Attempts); got != 2 {
		t.Fatal(got)
	}
}

func TestFixForwardRequestIDAddsNoSecondSlice(t *testing.T) {
	h := newHarness(t, nil)
	h.failedRelease("")
	h.ok(h.eng.FixForward(ctx(), "pat", "ff-1", "I1", "fix it"))
	res := h.ok(h.eng.FixForward(ctx(), "pat", "ff-1", "I1", "fix it"))
	if !res.Duplicate || len(h.item("I1").Slices) != 2 {
		t.Fatal(res, h.item("I1").Slices)
	}
	_, err := h.eng.FixForward(ctx(), "pat", "ff-2", "I1", "fix it again")
	wantCode(t, err, flow.CodeConflict)
	if len(h.item("I1").Slices) != 2 {
		t.Fatal(h.item("I1").Slices)
	}
}

func TestFixForwardAuthority(t *testing.T) {
	h := newHarness(t, nil)
	flag, _ := h.failedRelease("")
	_, err := h.eng.FixForward(ctx(), "stranger", "", "I1", "fix it")
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.FixForward(ctx(), "pat", "", "I1", "  ")
	wantCode(t, err, flow.CodeInvalid)
	_, err = h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, "nonsense", "x")
	wantCode(t, err, flow.CodeInvalid)
	if h.item("I1").Status != flow.ItemReleasing {
		t.Fatal(h.item("I1"))
	}
	// The named approver may choose too.
	if approver := h.item("I1").Approver; approver != "" {
		h.ok(h.eng.FixForward(ctx(), approver, "", "I1", "approver chose this"))
	}
}

func TestReleaseFailureChoices(t *testing.T) {
	t.Run("run again behaves like a plain answer", func(t *testing.T) {
		h := newHarness(t, nil)
		flag, _ := h.failedRelease("")
		h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, flow.ReleaseChoiceRunAgain, "try again"))
		it := h.item("I1")
		if it.Status != flow.ItemReleasing || !it.HoldsRelease || len(it.Slices) != 1 || it.ReleaseFailure != "" {
			t.Fatal(it)
		}
		if a := h.releaseHistory().Attempts[0].FailureResolution; a == nil || a.Answer != "try again" {
			t.Fatal(a)
		}
		h.claimRelease("runner", "")
	})
	t.Run("fix forward", func(t *testing.T) {
		h := newHarness(t, nil)
		flag, _ := h.failedRelease("")
		h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, flow.ReleaseChoiceFixForward, "patch it"))
		if it := h.item("I1"); it.Status != flow.ItemExecuting || len(it.Slices) != 2 {
			t.Fatal(it)
		}
	})
	t.Run("release done", func(t *testing.T) {
		h := newHarness(t, nil)
		flag, _ := h.failedRelease("")
		h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, flow.ReleaseChoiceReleaseDone, "deployed by hand"))
		h.wantDone("I1")
		if a := h.releaseHistory().Attempts[0].FailureResolution; a == nil || !strings.Contains(a.Answer, "deployed by hand") {
			t.Fatal(a)
		}
	})
	t.Run("drop", func(t *testing.T) {
		h := newHarness(t, nil)
		flag, _ := h.failedRelease("")
		h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, flow.ReleaseChoiceDrop, "not needed"))
		if it := h.item("I1"); it.Status != flow.ItemDropped || it.HoldsRelease {
			t.Fatal(it)
		}
	})
	t.Run("the ask names the choices", func(t *testing.T) {
		h := newHarness(t, nil)
		flag, _ := h.failedRelease("")
		h.eng.View(func(s *flow.State) {
			for _, choice := range flow.ReleaseChoices {
				if !strings.Contains(s.Flags[flag].Question, choice) {
					t.Fatal(choice, s.Flags[flag].Question)
				}
			}
		})
	})
}

func TestFixForwardReleasesSlotToWaitingItem(t *testing.T) {
	h := newHarness(t, nil)
	h.failedRelease("")
	h.ok(h.eng.FixForward(ctx(), "pat", "", "I1", "fix it"))
	if used := stageUsage(h, "default").Release; used != 0 {
		t.Fatal("slot still held", used)
	}
}

func stageUsage(h *harness, ws string) (u flow.StageUsage) {
	h.eng.View(func(s *flow.State) { u = s.StageUsage(ws) })
	return u
}

func TestFixForwardReplayIsStable(t *testing.T) {
	h := newHarness(t, nil)
	h.failedRelease("evidence")
	h.ok(h.eng.FixForward(ctx(), "pat", "ff", "I1", "fix it"))
	before, _ := json.Marshal([]flow.Item{h.item("I1")})
	h.eng = h.reload()
	after, _ := json.Marshal([]flow.Item{h.item("I1")})
	if !reflect.DeepEqual(before, after) {
		t.Fatal(string(before), string(after))
	}
}

// A log written before fix forward holds a failed release whose report has no evidence and a one-line question.
// It must replay to the same state and still accept every old answer.
func TestPreFixForwardLogReplaysUnchanged(t *testing.T) {
	h := newHarness(t, nil)
	flag, _ := h.failedRelease("")
	before, _ := json.Marshal([]flow.Item{h.item("I1")})
	h.eng = h.reload()
	after, _ := json.Marshal([]flow.Item{h.item("I1")})
	if !reflect.DeepEqual(before, after) {
		t.Fatal(string(before), string(after))
	}
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", flag, "try again"))
	if a := h.releaseHistory().Attempts[0]; a.Evidence != "" || a.FailureResolution.Answer != "try again" {
		t.Fatal(a)
	}
}
