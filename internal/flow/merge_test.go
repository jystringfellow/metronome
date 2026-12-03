package flow_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMergeReworkReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claimAndApprove()
	head := h.slice(id).PR.HeadSHA
	ignore := "ignore"
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{OnBehind: &ignore}))
	h.ok(h.eng.BranchUpdateRequested(ctx(), "github", "update", id, head))
	if result := h.ok(h.eng.BranchUpdateRequested(ctx(), "github", "update", id, head)); !result.Duplicate {
		t.Fatal(result)
	}
	_, err := h.eng.BranchUpdateRequested(ctx(), "github", "different", id, head)
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, false))
	failedAt := h.clock.Now().Add(-time.Minute)
	h.ok(h.eng.ChecksRerunRequested(ctx(), "github", "rerun", id, head, failedAt))
	_, err = h.eng.ChecksRerunRequested(ctx(), "github", "different-rerun", id, head, failedAt)
	wantCode(t, err, flow.CodeConflict)
	events := h.eng.EventsAfter(0, 0)
	result := h.ok(h.eng.PRRework(ctx(), "github", "rework", id, head, flow.ResumeConflictsWithBase, ""))
	wantEventTypes(t, result, flow.EvApprovalWithdrawn, flow.EvPRReworkRequested)
	transitions, _ := h.eng.Transitions("default", events[len(events)-1].Seq, 100)
	var got []string
	for _, transition := range transitions {
		if transition.SliceID == id {
			got = append(got, transition.Transition)
		}
	}
	if !reflect.DeepEqual(got, []string{"pr_open", "rework"}) {
		t.Fatal(transitions)
	}
	before := h.slice(id)
	h.eng = h.reload()
	if after := h.slice(id); !reflect.DeepEqual(before, after) || after.PR.ApprovedSHA != "" || after.BranchUpdate.HeadSHA != head || !after.ChecksRerun.FailedAt.Equal(failedAt) {
		t.Fatal(after)
	}
	claim := h.claim("runner")
	h.eng.View(func(s *flow.State) {
		history := s.Runs[claim.RunID].History
		if history.Reason != flow.ResumeConflictsWithBase || history.ReworkReason != history.Reason || history.FailedHead != head {
			t.Fatal(history)
		}
		if s.Workstreams["default"].MergeSettings().OnBehind != "ignore" {
			t.Fatal(s.Workstreams["default"])
		}
	})
	_, err = h.eng.Submit(ctx(), "runner", "", claim.RunID, "other")
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, before.Branch))
}

func TestPRReworkBeforeApproval(t *testing.T) {
	for _, status := range []flow.SliceStatus{flow.SlicePROpen, flow.SliceInReview} {
		t.Run(string(status), func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			claim := h.claim("runner")
			id := claim.SliceID
			head := "sha-" + id
			if status == flow.SlicePROpen {
				h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "metronome/"+id))
				h.ok(h.eng.PROpened(ctx(), "github", "", id, "acme/app", 10, head))
			} else {
				h.toReview(id)
			}
			result := h.ok(h.eng.PRRework(ctx(), "github", "", id, head, flow.ResumeConflictsWithBase, ""))
			wantEventTypes(t, result, flow.EvPRReworkRequested)
			if sl := h.slice(id); sl.Status != flow.SliceQueued || !sl.Rework || sl.Resume != flow.ResumeConflictsWithBase || sl.ReworkReason != flow.ResumeConflictsWithBase || sl.FailedHead != head {
				t.Fatal(sl)
			}
		})
	}
}

func TestPRReworkRefusals(t *testing.T) {
	for _, test := range []struct {
		name                 string
		status               flow.SliceStatus
		head, reason, detail string
		code                 flow.ErrorCode
	}{
		{"queued", flow.SliceQueued, "sha-I1.1", flow.ResumeConflictsWithBase, "", flow.CodeConflict},
		{"merged", flow.SliceMerged, "sha-I1.1", flow.ResumeConflictsWithBase, "", flow.CodeConflict},
		{"wrong head", flow.SliceInReview, "other", flow.ResumeConflictsWithBase, "", flow.CodeConflict},
		{"unknown reason", flow.SliceInReview, "sha-I1.1", "unexpected", "", flow.CodeInvalid},
		{"multiline detail", flow.SliceInReview, "sha-I1.1", flow.ResumeConflictsWithBase, "first\nsecond", flow.CodeInvalid},
		{"long detail", flow.SliceInReview, "sha-I1.1", flow.ResumeConflictsWithBase, strings.Repeat("é", 251), flow.CodeInvalid},
		{"red without approval", flow.SliceInReview, "sha-I1.1", flow.ResumeChecksFailedAfterApproval, "", flow.CodeConflict},
		{"red with green approval", flow.SliceApproved, "sha-I1.1", flow.ResumeChecksFailedAfterApproval, "", flow.CodeConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			id := h.claim("runner").SliceID
			h.toReview(id)
			switch test.status {
			case flow.SliceQueued:
				h.ok(h.eng.PRRework(ctx(), "github", "", id, "sha-"+id, flow.ResumeBehindBase, ""))
			case flow.SliceMerged:
				h.ok(h.eng.PRMerged(ctx(), "github", "", id, "rev"))
			case flow.SliceApproved:
				h.ok(h.eng.PRApproved(ctx(), "github", "", id, "sha-"+id, "rev"))
			}
			before := len(h.eng.EventsAfter(0, 0))
			_, err := h.eng.PRRework(ctx(), "github", "", id, test.head, test.reason, test.detail)
			wantCode(t, err, test.code)
			if after := len(h.eng.EventsAfter(0, 0)); after != before {
				t.Fatalf("refusal recorded %d events", after-before)
			}
			if sl := h.slice(id); sl.Status != test.status {
				t.Fatal(sl)
			}
		})
	}
}

func TestChecksRerunRequiresApprovedFailure(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claim("runner").SliceID
	h.toReview(id)
	head := "sha-" + id
	_, err := h.eng.ChecksRerunRequested(ctx(), "github", "", id, head, h.clock.Now())
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.PRApproved(ctx(), "github", "", id, head, "rev"))
	_, err = h.eng.ChecksRerunRequested(ctx(), "github", "", id, head, h.clock.Now())
	wantCode(t, err, flow.CodeConflict)
	if sl := h.slice(id); sl.ChecksRerun != nil {
		t.Fatal(sl)
	}
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, false))
	h.ok(h.eng.ChecksRerunRequested(ctx(), "github", "", id, head, h.clock.Now()))
	h.newHead(id, "bbb")
	h.reapprove(id, "bbb")
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, "bbb", false))
	h.ok(h.eng.ChecksRerunRequested(ctx(), "github", "", id, "bbb", h.clock.Now()))
	if sl := h.slice(id); sl.ChecksRerun.HeadSHA != "bbb" {
		t.Fatal(sl)
	}
}

func TestSetMergeSettingsValidationAndNoOp(t *testing.T) {
	h := newHarness(t, nil)
	bad := "unexpected"
	for _, settings := range []flow.PartialMergeSettings{{OnConflict: &bad}, {OnBehind: &bad}, {OnRedAfterApproval: &bad}} {
		_, err := h.eng.SetMergeSettings(ctx(), "operator", "", "default", settings)
		wantCode(t, err, flow.CodeInvalid)
	}
	update := "update"
	result := h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{OnBehind: &update}))
	wantEventTypes(t, result, flow.EvWorkstreamMergeSet)
	h.eng.View(func(s *flow.State) {
		ws := s.Workstreams["default"]
		if ws.SourcesForSettings()["merge.on_behind"] != flow.SettingSourceWorkstream || ws.MergeSettings() != flow.DefaultMergeSettings() {
			t.Fatal("pin changed the effective merge settings or did not become own")
		}
	})
	wantEventTypes(t, h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{OnBehind: &update})))
	ignore := "ignore"
	partial := flow.PartialMergeSettings{OnBehind: &ignore}
	wantEventTypes(t, h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", partial)), flow.EvWorkstreamMergeSet)
	wantEventTypes(t, h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", partial)))
	h.eng.View(func(s *flow.State) {
		want := flow.DefaultMergeSettings()
		want.OnBehind = ignore
		if got := s.Workstreams["default"].MergeSettings(); got != want {
			t.Fatal(got)
		}
	})
}

func TestPRReworkRefillsReleaseSlot(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Limits.Release = 1 })
	h.backlog(2)
	h.approvedItem("I1", 1)
	h.approvedItem("I2", 1)
	first, second := h.claimAndApprove(), h.claimAndApprove()
	if firstItem, secondItem := h.item("I1"), h.item("I2"); firstItem.Status != flow.ItemReleasing || secondItem.Status != flow.ItemAwaitingRelease {
		t.Fatal(firstItem, secondItem)
	}
	result := h.ok(h.eng.PRRework(ctx(), "github", "", first, "sha-"+first, flow.ResumeConflictsWithBase, ""))
	wantEventTypes(t, result, flow.EvApprovalWithdrawn, flow.EvReleaseSlotTaken, flow.EvPRReworkRequested)
	h.wantSlots(1, 1)
	if item := h.item("I1"); item.Status != flow.ItemExecuting || item.HoldsRelease {
		t.Fatal(item)
	}
	if item := h.item("I2"); item.Status != flow.ItemReleasing || !item.HoldsRelease || h.slice(second).HoldsReview {
		t.Fatal(item)
	}
	if sl := h.slice(first); sl.Status != flow.SliceQueued || sl.PR.ApprovedSHA != "" || !sl.HoldsReview {
		t.Fatal(sl)
	}
}
