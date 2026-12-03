package flow_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func (h *harness) queueRework(id string) {
	h.t.Helper()
	h.toReview(id)
	h.ok(h.eng.PRChangesRequested(ctx(), "github", "", id, "rev"))
}

func (h *harness) mergeRework(id string, pr flow.MergedPR) flow.Result {
	h.t.Helper()
	return h.ok(h.eng.PRMergedWith(ctx(), "github", "merge-"+id, id, "pat", pr, flow.MergeDetails{}))
}

func TestReworkMergeApprovesAtMergedHeadAndReplays(t *testing.T) {
	for _, status := range []flow.SliceStatus{flow.SliceQueued, flow.SliceStalled, flow.SliceRunning} {
		for _, moved := range []bool{false, true} {
			for _, green := range []bool{false, true} {
				for _, release := range []struct{ tier, limit int }{{1, 1}, {2, 1}, {2, 0}} {
					t.Run(fmt.Sprintf("%s/moved=%t/green=%t/tier=%d/release-limit=%d", status, moved, green, release.tier, release.limit), func(t *testing.T) {
						h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Release = release.limit })
						h.backlog(1)
						h.approvedItemAt("I1", 1, release.tier)
						id := h.claim("laptop").SliceID
						h.queueRework(id)
						var run flow.Claim
						if status != flow.SliceQueued {
							run = h.claim("laptop")
							if status == flow.SliceStalled {
								h.ok(h.eng.ReleaseRun(ctx(), "laptop", "", run.RunID))
							}
						}
						if sl := h.slice(id); sl.Status != status || !sl.Rework || (status != flow.SliceQueued && h.usage().Execute != 1) {
							t.Fatal(sl, h.usage())
						}
						head := "sha-" + id
						var want []string
						if status == flow.SliceRunning {
							want = append(want, flow.EvRunClosed)
						}
						if moved {
							head = "new-head"
							want = append(want, flow.EvPROpened)
						}
						fixed := status != flow.SliceRunning && moved && green
						if fixed {
							want = append(want, flow.EvChecksCompleted, flow.EvReworkFixed)
						} else {
							want = append(want, flow.EvReworkMerged)
						}
						want = append(want, flow.EvPRApproved)
						wantItem := flow.ItemDone
						switch {
						case release.tier == 2 && release.limit == 0:
							want = append(want, flow.EvItemAwaitsRelease, flow.EvPRMerged)
							wantItem = flow.ItemAwaitingRelease
						case release.tier == 2:
							want = append(want, flow.EvReleaseSlotTaken, flow.EvPRMerged)
							wantItem = flow.ItemReleasing
						default:
							want = append(want, flow.EvPRMerged, flow.EvItemDone)
						}
						result := h.mergeRework(id, flow.MergedPR{Repo: "acme/app", Number: 10, HeadSHA: head, PushedBy: "sam", ChecksGreen: green})
						var types []string
						for _, event := range result.Events {
							types = append(types, event.Type)
							switch event.Type {
							case flow.EvReworkMerged, flow.EvReworkFixed, flow.EvPRApproved:
								var payload struct {
									By      string `json:"by"`
									HeadSHA string `json:"head_sha"`
								}
								by := "pat"
								if event.Type == flow.EvReworkFixed {
									by = "sam"
								}
								if err := json.Unmarshal(event.Data, &payload); err != nil || payload.By != by || payload.HeadSHA != head {
									t.Fatal(event.Type, string(event.Data), err)
								}
							}
						}
						if !slices.Equal(types, want) {
							t.Fatalf("events %v, want %v", types, want)
						}
						sl, item, usage := h.slice(id), h.item("I1"), h.usage()
						if sl.Status != flow.SliceMerged || sl.RunID != "" || sl.Rework || sl.HoldsExecute || sl.PR.HeadSHA != head || sl.PR.ApprovedSHA != head || (fixed && (!sl.PR.ChecksGreen || !sl.PR.ChecksRecorded)) || usage.Execute != 0 {
							t.Fatal(sl, sl.PR, usage)
						}
						if item.Status != wantItem {
							t.Fatalf("item status = %s, want %s", item.Status, wantItem)
						}
						switch wantItem {
						case flow.ItemAwaitingRelease:
							h.wantSlots(1, 0)
						case flow.ItemReleasing:
							h.wantSlots(0, 1)
						default:
							h.wantSlots(0, 0)
						}
						h.eng = h.reload()
						if !reflect.DeepEqual(h.slice(id), sl) || !reflect.DeepEqual(h.item("I1"), item) || !reflect.DeepEqual(h.usage(), usage) {
							t.Fatal("replay changed slice, item or slots")
						}
						if status == flow.SliceRunning {
							h.eng.View(func(state *flow.State) {
								if closed := state.Runs[run.RunID]; !closed.Closed || closed.ClosedReason != flow.CloseSuperseded {
									t.Fatal(closed)
								}
							})
							_, submitErr := h.eng.Submit(ctx(), "laptop", "late-submit", run.RunID, "example")
							_, heartbeatErr := h.eng.Heartbeat(ctx(), "laptop", "late-heartbeat", run.RunID, "still running")
							for _, err := range []error{submitErr, heartbeatErr} {
								wantCode(t, err, flow.CodeConflict)
								if !strings.Contains(err.Error(), "run "+run.RunID+" is closed (superseded)") {
									t.Fatal(err)
								}
							}
						}
					})
				}
			}
		}
	}
}

func TestMergeRefusesMismatchedPRAndHead(t *testing.T) {
	for _, status := range []flow.SliceStatus{flow.SliceSubmitted, flow.SlicePROpen, flow.SliceInReview, flow.SliceApproved, flow.SliceQueued, flow.SliceStalled, flow.SliceRunning, flow.SliceFlagged, flow.SliceMerged} {
		t.Run(string(status), func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItemAt("I1", 1, 1)
			claim := h.claim("laptop")
			id, head := claim.SliceID, "sha-"+claim.SliceID
			switch status {
			case flow.SliceSubmitted, flow.SlicePROpen:
				h.ok(h.eng.Submit(ctx(), "laptop", "", claim.RunID, "example"))
				if status == flow.SlicePROpen {
					h.newHead(id, head)
				}
			case flow.SliceInReview, flow.SliceApproved, flow.SliceMerged:
				h.toReview(id)
				if status == flow.SliceApproved {
					h.ok(h.eng.PRApproved(ctx(), "github", "", id, head, "rev"))
				}
				if status == flow.SliceMerged {
					h.ok(h.eng.PRMerged(ctx(), "github", "initial-merge", id, "pat"))
				}
			default:
				h.queueRework(id)
				if status != flow.SliceQueued {
					claim = h.claim("laptop")
				}
				if status == flow.SliceStalled {
					h.ok(h.eng.ReleaseRun(ctx(), "laptop", "", claim.RunID))
				}
				if status == flow.SliceFlagged {
					h.ok(h.eng.FlagRun(ctx(), "laptop", "", claim.RunID, flow.AskAnswer, "CSV or JSON?", ""))
				}
			}
			before := h.slice(id)
			if before.Status != status {
				t.Fatal(before)
			}
			refuse := func(requestID, by string, pr flow.MergedPR) {
				t.Helper()
				result, err := h.eng.PRMergedWith(ctx(), "github", requestID, id, by, pr, flow.MergeDetails{})
				wantCode(t, err, flow.CodeConflict)
				if len(result.Events) != 0 || !reflect.DeepEqual(h.slice(id), before) {
					t.Fatal(result, h.slice(id))
				}
			}
			refuse("wrong-repo", "pat", flow.MergedPR{Repo: "acme/other", Number: 10, HeadSHA: head})
			refuse("wrong-number", "pat", flow.MergedPR{Repo: "acme/app", Number: 11, HeadSHA: head})
			pr := flow.MergedPR{Repo: "acme/app", Number: 10, HeadSHA: head}
			switch status {
			case flow.SlicePROpen, flow.SliceInReview, flow.SliceApproved:
				pr.HeadSHA = "different"
				refuse("wrong-head", "pat", pr)
			case flow.SliceFlagged:
				refuse("flagged", "pat", pr)
			case flow.SliceQueued, flow.SliceStalled, flow.SliceRunning:
				refuse("no-merger", "", pr)
				refuse("no-repo", "pat", flow.MergedPR{Number: pr.Number, HeadSHA: head})
				refuse("no-number", "pat", flow.MergedPR{Repo: pr.Repo, HeadSHA: head})
				pr.HeadSHA = ""
				refuse("no-head", "pat", pr)
			case flow.SliceMerged:
				matching := h.mergeRework(id, pr)
				omitted := h.ok(h.eng.PRMerged(ctx(), "github", "repeat-omitted", id, ""))
				if len(matching.Events)+len(omitted.Events) != 0 || !reflect.DeepEqual(h.slice(id), before) {
					t.Fatal(matching, omitted)
				}
			}
		})
	}
}

func TestReworkMergeUnblocksSiblingSlice(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.ok(h.eng.StartPlan(ctx(), "test", "", "", "I1"))
	h.ok(h.eng.ProposePlan(ctx(), "test", "", "I1", []flow.SliceSpec{
		{Title: "first", Repo: "acme/app"},
		{Title: "second", Repo: "acme/app", After: []int{1}},
	}, ""))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", intp(1), nil))
	h.queueRework(h.claim("laptop").SliceID)
	_, err := h.eng.Claim(ctx(), "laptop", "blocked-sibling", "laptop", "", "I1.2")
	wantCode(t, err, flow.CodeConflict)
	h.mergeRework("I1.1", flow.MergedPR{Repo: "acme/app", Number: 10, HeadSHA: "sha-I1.1"})
	if claim := h.claim("laptop"); claim.SliceID != "I1.2" {
		t.Fatal(claim)
	}
}

func prepareReworkMergeItemDependency(t *testing.T, tier int) *harness {
	t.Helper()
	var tweak func(*flow.Config)
	if tier == 2 {
		tweak = func(cfg *flow.Config) { cfg.Limits.Release = 1 }
	}
	h := newHarness(t, tweak)
	items := sourceItems(1, 2)
	items[1].After = []string{"ACME-1"}
	h.intake(items...)
	h.approvedItemAt("I1", 1, tier)
	h.approvedItemAt("I2", 1, 1)
	h.queueRework(h.claim("laptop").SliceID)
	if view := itemDependencyView(h, "I2.1"); !slices.Equal(view.WaitsOnItems, []string{"ACME-1"}) {
		t.Fatal(view)
	}
	h.mergeRework("I1.1", flow.MergedPR{Repo: "acme/app", Number: 10, HeadSHA: "sha-I1.1"})
	return h
}

func TestReworkMergeUnblocksDependentItemAtTierZeroOrOne(t *testing.T) {
	for _, tier := range []int{0, 1} {
		t.Run(fmt.Sprint(tier), func(t *testing.T) {
			h := prepareReworkMergeItemDependency(t, tier)
			if view := itemDependencyView(h, "I2.1"); len(view.WaitsOnItems) != 0 || len(view.ItemDependencies) != 1 || view.ItemDependencies[0].Status != flow.ItemDone {
				t.Fatal(view)
			}
			if claim := h.claim("laptop"); claim.SliceID != "I2.1" {
				t.Fatal(claim)
			}
		})
	}
}

func TestReworkMergeLeavesDependentItemBlockedUntilTierTwoRelease(t *testing.T) {
	h := prepareReworkMergeItemDependency(t, 2)
	if view := itemDependencyView(h, "I2.1"); !slices.Equal(view.WaitsOnItems, []string{"ACME-1"}) || view.ItemDependencies[0].Status != flow.ItemReleasing {
		t.Fatal(view)
	}
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	if claim := h.claim("laptop"); claim.SliceID != "I2.1" {
		t.Fatal(claim)
	}
}
