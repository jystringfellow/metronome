package flow_test

import (
	"reflect"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestApprovalDecisionCompatibility(t *testing.T) {
	for _, decision := range []string{"APPROVED", "", "REVIEW_REQUIRED", "CHANGES_REQUESTED", "UNKNOWN"} {
		t.Run(decision, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			id := h.claim("runner").SliceID
			h.toReview(id)
			_, err := h.eng.PRApprovedWith(ctx(), "github", "", id, h.slice(id).PR.HeadSHA, "rev", "", false, &decision)
			if decision == "" || decision == "APPROVED" {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				wantCode(t, err, flow.CodeConflict)
				if h.slice(id).Status != flow.SliceInReview || h.item("I1").HoldsRelease {
					t.Fatal("unsatisfied decision approved")
				}
			}
		})
	}
}

func TestPartialApprovalEvidenceChangesAndReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claim("runner").SliceID
	h.toReview(id)
	sl := h.slice(id)
	req := flow.PRApprovals{SliceID: id, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, ReviewDecision: "REVIEW_REQUIRED"}
	if r := h.ok(h.eng.PRApprovalsRecorded(ctx(), "github", "empty", req)); len(r.Events) != 0 {
		t.Fatal(r)
	}
	req.Approvals = []string{"Sam", "rev", "sam"}
	wantEventTypes(t, h.ok(h.eng.PRApprovalsRecorded(ctx(), "github", "first", req)), flow.EvPRApprovalsRecorded)
	h.eng.View(func(s *flow.State) {
		view := s.SliceView(id)
		if !reflect.DeepEqual(view.PR.Approvals, []string{"rev", "sam"}) {
			t.Fatal(view.PR)
		}
		view.PR.Approvals[0] = "tampered"
		if s.Slices[id].PR.Approvals[0] != "rev" {
			t.Fatal("SliceView aliases approvals")
		}
	})
	if r := h.ok(h.eng.PRApprovalsRecorded(ctx(), "github", "unchanged", req)); len(r.Events) != 0 {
		t.Fatal(r)
	}
	req.Approvals = nil
	wantEventTypes(t, h.ok(h.eng.PRApprovalsRecorded(ctx(), "github", "dismissed", req)), flow.EvPRApprovalsRecorded)
	req.Approvals = []string{"rev", "sam"}
	wantEventTypes(t, h.ok(h.eng.PRApprovalsRecorded(ctx(), "github", "again", req)), flow.EvPRApprovalsRecorded)
	before := h.slice(id)
	h.eng = h.reload()
	if !reflect.DeepEqual(before, h.slice(id)) {
		t.Fatal("partial evidence changed on replay")
	}
	h.newHead(id, "new")
	if len(h.slice(id).PR.Approvals) != 0 {
		t.Fatal("new head kept partial approval")
	}
}

func TestReviewDecisionWithdrawalReleasesSlotAndReplays(t *testing.T) {
	for _, checks := range []string{"green", "unrecorded", "red"} {
		t.Run(checks, func(t *testing.T) {
			h := newHarness(t, func(c *flow.Config) { c.Limits.Release = 1 })
			h.backlog(2)
			h.approvedItem("I1", 1)
			h.approvedItem("I2", 1)
			id := h.claimAndApprove()
			next := h.claimAndApprove()
			if !h.item("I1").HoldsRelease || h.item("I2").HoldsRelease {
				t.Fatal("initial Release allocation")
			}
			if checks == "red" {
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, h.slice(id).PR.HeadSHA, false))
			}
			if checks == "unrecorded" {
				// Simulate an older log whose approved event predated recorded checks.
				events := h.eng.EventsAfter(0, 0)
				for i := range events {
					if events[i].Type == flow.EvChecksCompleted {
						events = append(events[:i], events[i+1:]...)
						break
					}
				}
				// Replay the modified fixture, never a production log.
				replacement := newHarness(t, func(c *flow.Config) { c.Limits.Release = 1 })
				if _, err := replacement.store.Append(ctx(), events); err != nil {
					t.Fatal(err)
				}
				replacement.eng = replacement.reload()
				h = replacement
			}
			sl := h.slice(id)
			decision := "REVIEW_REQUIRED"
			args := func() (flow.Result, error) {
				return h.eng.PRApprovalWithdrawn(ctx(), "github", "withdraw", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, sl.Version, &decision)
			}
			r := h.ok(args())
			if checks == "green" {
				wantEventTypes(t, r, flow.EvApprovalWithdrawn, flow.EvPRReadyForReview, flow.EvReleaseSlotTaken)
			} else {
				wantEventTypes(t, r, flow.EvApprovalWithdrawn, flow.EvReleaseSlotTaken)
			}
			got := h.slice(id)
			want := flow.SlicePROpen
			if checks == "green" {
				want = flow.SliceInReview
			}
			if got.Status != want || got.PR.ApprovedSHA != "" || got.PR.ApprovedBy != "" || got.PR.ApprovedKind != "" || got.HoldsExecute || !got.HoldsReview || h.item("I1").Status != flow.ItemExecuting || !h.item("I2").HoldsRelease {
				t.Fatalf("withdrawal state: %+v; next %+v", got, h.slice(next))
			}
			if retry := h.ok(args()); !retry.Duplicate {
				t.Fatal(retry)
			}
			before, item, usage := h.slice(id), h.item("I1"), h.usage()
			nextSlice, nextItem := h.slice(next), h.item("I2")
			var flags map[string]*flow.Flag
			h.eng.View(func(s *flow.State) { flags = s.Flags })
			h.eng = h.reload()
			if !reflect.DeepEqual(before, h.slice(id)) || !reflect.DeepEqual(item, h.item("I1")) || !reflect.DeepEqual(usage, h.usage()) || !reflect.DeepEqual(nextSlice, h.slice(next)) || !reflect.DeepEqual(nextItem, h.item("I2")) {
				t.Fatal("withdrawal changed on cold replay")
			}
			h.eng.View(func(s *flow.State) {
				if !reflect.DeepEqual(flags, s.Flags) {
					t.Fatal("asks changed on cold replay")
				}
			})
		})
	}
}

func TestSameHeadRecoveryUnsatisfiedDecisionDoesNotRestore(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claimAndApprove()
	event := queueApprovalRework(h, id, "rework")
	sl := h.slice(id)
	decision := "REVIEW_REQUIRED"
	wantEventTypes(t, h.ok(h.eng.ReworkFixedWith(ctx(), "github", "fixed", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, "", event, &decision)), flow.EvChecksCompleted, flow.EvReworkFixed)
	if got := h.slice(id); got.Status != flow.SliceInReview || got.PR.ApprovedSHA != "" || h.item("I1").HoldsRelease {
		t.Fatal(got)
	}
}

func TestApprovalWithdrawalFences(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claimAndApprove()
	sl := h.slice(id)
	for _, mode := range []string{"repo", "number", "head", "version", "omitted", "empty", "approved", "changes"} {
		t.Run(mode, func(t *testing.T) {
			repo, number, head, version, decision := sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, sl.Version, new("REVIEW_REQUIRED")
			switch mode {
			case "repo":
				repo = "acme/other"
			case "number":
				number++
			case "head":
				head = "stale"
			case "version":
				version--
			case "omitted":
				decision = nil
			case "empty":
				decision = new("")
			case "approved":
				decision = new("APPROVED")
			case "changes":
				decision = new("CHANGES_REQUESTED")
			}
			before := h.eng.LastSeq()
			if _, err := h.eng.PRApprovalWithdrawn(ctx(), "github", "", id, repo, number, head, version, decision); err == nil || h.eng.LastSeq() != before {
				t.Fatal("unfenced withdrawal", err)
			}
		})
	}
}

func TestReviewReworkClearsPartialApprovalsOnReplay(t *testing.T) {
	for _, trigger := range []string{"command", "comments"} {
		t.Run(trigger, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			id := h.claim("runner").SliceID
			h.toReview(id)
			sl := h.slice(id)
			h.ok(h.eng.PRApprovalsRecorded(ctx(), "github", "", flow.PRApprovals{
				SliceID: id, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA,
				Approvals: []string{"rev"}, ReviewDecision: "REVIEW_REQUIRED",
			}))
			wantEventTypes(t, h.ok(h.eng.ReviewRework(ctx(), "github", "", id, sl.PR.HeadSHA, trigger, "pat",
				[]flow.ReviewComment{{Kind: "conversation", ID: "feedback", Author: "pat", Text: "Please add tests"}})), flow.EvReviewReworkRequested)
			before := h.slice(id)
			if before.Status != flow.SliceQueued || !before.Rework || len(before.PR.Approvals) != 0 || before.PR.ReviewDecision != "" {
				t.Fatal("review rework retained partial evidence", before)
			}
			h.eng = h.reload()
			if !reflect.DeepEqual(before, h.slice(id)) {
				t.Fatal("review rework changed on cold replay")
			}
		})
	}
}
