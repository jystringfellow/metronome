package flow_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func criteriaRequest(id string, revision int64, criteria ...string) flow.ReviseCriteriaRequest {
	kind := flow.SubjectSlice
	if !strings.Contains(id, ".") {
		kind = flow.SubjectItem
	}
	return flow.ReviseCriteriaRequest{Target: flow.Subject{Kind: kind, ID: id}, Revision: &revision, Criteria: criteria, Reason: "correct the requirement"}
}

func TestCriteriaRevision(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	before := h.slice("I1.1")
	req := criteriaRequest("I1.1", 0, "returns records")
	for _, actor := range []string{"outsider", "operator", ""} {
		_, err := h.eng.ReviseCriteria(ctx(), actor, "", req)
		wantCode(t, err, flow.CodeForbidden)
	}
	res := h.ok(h.eng.ReviseCriteria(ctx(), "pat", "edit", req))
	if len(res.Events) != 1 || res.Events[0].Type != flow.EvCriteriaRevised {
		t.Fatal(res)
	}
	var change flow.CriteriaChange
	if err := json.Unmarshal(res.Events[0].Data, &change); err != nil {
		t.Fatal(err)
	}
	if change.Revision != 1 || change.Actor != "pat" || change.Target != req.Target || !reflect.DeepEqual(change.Criteria, req.Criteria) {
		t.Fatal(change)
	}
	current := h.slice("I1.1")
	if current.Status != before.Status || current.CriteriaRevision != 1 || current.CriteriaRevisedBy != "pat" || current.CriteriaRevisedReason != req.Reason || len(current.CriteriaHistory) != 1 {
		t.Fatal(current)
	}
	retry := h.ok(h.eng.ReviseCriteria(ctx(), "pat", "edit", req))
	if !retry.Duplicate {
		t.Fatal(retry)
	}
	changed := req
	changed.Reason = "different"
	_, err := h.eng.ReviseCriteria(ctx(), "pat", "edit", changed)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ReviseCriteria(ctx(), "pat", "stale", req)
	wantCode(t, err, flow.CodeConflict)
	same := criteriaRequest("I1.1", 1, "returns records")
	seq := h.eng.LastSeq()
	if result := h.ok(h.eng.ReviseCriteria(ctx(), "pat", "noop", same)); len(result.Events) != 0 || h.eng.LastSeq() != seq {
		t.Fatal(result)
	}
	// Views own their nested arrays.
	h.eng.View(func(s *flow.State) {
		view := s.SliceView("I1.1")
		view.Criteria[0] = "mutated"
		view.CriteriaHistory[0].Criteria[0] = "mutated"
	})
	if h.slice("I1.1").Criteria[0] != "returns records" {
		t.Fatal("view aliases state")
	}
	replay := h.reload()
	replay.View(func(s *flow.State) {
		if !reflect.DeepEqual(s.SliceView("I1.1"), h.slice("I1.1")) {
			t.Fatal("replay differs")
		}
	})
	h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "sam"))
	_, err = h.eng.ReviseCriteria(ctx(), "pat", "edit", req)
	wantCode(t, err, flow.CodeForbidden)
}

func TestCriteriaRevisionConcurrentEdits(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	before := h.eng.LastSeq()
	start := make(chan struct{})
	errors := make(chan error, 2)
	var wg sync.WaitGroup
	for _, text := range []string{"first", "second"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := h.eng.ReviseCriteria(ctx(), "pat", text, criteriaRequest("I1.1", 0, text))
			errors <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errors)
	accepted, conflicts := 0, 0
	for err := range errors {
		if err == nil {
			accepted++
		} else if flow.CodeOf(err) == flow.CodeConflict {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if accepted != 1 || conflicts != 1 || h.eng.LastSeq() != before+1 || h.slice("I1.1").CriteriaRevision != 1 {
		t.Fatal(accepted, conflicts, h.slice("I1.1"))
	}
}

func TestCriteriaRevisionStatesAndValidation(t *testing.T) {
	for _, status := range []flow.SliceStatus{flow.SliceQueued, flow.SliceRunning, flow.SliceFlagged, flow.SliceStalled, flow.SliceSubmitted, flow.SlicePROpen, flow.SliceInReview, flow.SliceApproved, flow.SliceMerged} {
		t.Run(string(status), func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			h.eng.View(func(s *flow.State) { s.Slices["I1.1"].Status = status })
			_, err := h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "new"))
			if status == flow.SliceMerged {
				wantCode(t, err, flow.CodeConflict)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, status := range []flow.ItemStatus{flow.ItemReady, flow.ItemPlanning, flow.ItemExecuting, flow.ItemAwaitingRelease, flow.ItemReleasing, flow.ItemDone, flow.ItemDropped} {
		t.Run(string(status), func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			h.eng.View(func(s *flow.State) { s.Items["I1"].Status = status })
			_, err := h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1", 0, "new"))
			if status != flow.ItemExecuting {
				wantCode(t, err, flow.CodeConflict)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, bad := range []flow.ReviseCriteriaRequest{
		{Criteria: []string{"new"}, Reason: "reason"}, criteriaRequest("I1.1", -1, "new"), criteriaRequest("I1.1", 0, " "), criteriaRequest("I1.1", 0, "bad\x00"), criteriaRequest("I1.1", 0, string([]byte{255})), criteriaRequest("I1.1", 0, strings.Repeat("x", 0)),
	} {
		if err := flow.ValidateCriteriaRevision(bad); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatal(bad, err)
		}
	}
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	h.eng.View(func(s *flow.State) { s.Slices["I1.1"].AmendHold = true })
	_, err := h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "new"))
	wantCode(t, err, flow.CodeConflict)
}

func TestCriteriaDriftOnRenewAndImmediateReports(t *testing.T) {
	for _, action := range []string{"heartbeat", "submit", "ask"} {
		t.Run(action, func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.Forks = map[string]string{"acme/app": "example/app"} })
			h.backlog(1)
			h.approvedItem("I1", 1)
			claimResult := h.ok(h.eng.Claim(ctx(), "runner", "claim", "runner", "", "I1.1"))
			claim, _ := flow.ClaimFrom(claimResult)
			grant, err := h.eng.RunGrant(claimResult.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			req := criteriaRequest("I1.1", 0, "new criteria")
			_, err = h.eng.ReviseCriteria(flow.WithRunGrant(ctx(), grant), "pat", "", req)
			wantCode(t, err, flow.CodeForbidden)
			h.ok(h.eng.ReviseCriteria(ctx(), "pat", "edit", req))
			var res flow.Result
			switch action {
			case "heartbeat":
				res = h.ok(h.eng.Heartbeat(ctx(), "runner", "", claim.RunID, "progress"))
			case "submit":
				res = h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "example"))
			case "ask":
				res = h.ok(h.eng.FlagRun(ctx(), "runner", "", claim.RunID, flow.AskAnswer, "clarify?", ""))
			}
			if res.CriteriaRevision == nil || *res.CriteriaRevision != 1 || len(res.Notes) != 1 {
				t.Fatal(res)
			}
			h.eng.View(func(s *flow.State) {
				if s.Runs[claim.RunID].CriteriaRevision != 0 || s.SliceView("I1.1").PushRepo != "example/app" {
					t.Fatal("claim snapshot changed")
				}
			})
		})
	}
}

func TestCriteriaAmendAndReplan(t *testing.T) {
	h := amendHarness(t, false, false)
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "owner criterion")))
	decideAmend(h, "", 2, "JSON")
	claim, _ := claimAmend(h, "planner", "", "I1")
	patch := amendPatch()
	patch[0].Criteria = []string{"amended criterion"}
	h.ok(h.eng.ProposePlanForRun(ctx(), "planner", "", claim.RunID, "I1", patch))
	checkWarning := func(eng *flow.Engine) {
		eng.View(func(s *flow.State) {
			found := false
			for _, f := range s.Flags {
				if !f.Closed && f.Ask == flow.AskApprove {
					found = true
					for _, text := range []string{"Warning:", "I1.1 criteria revision 1", "pat", "correct the requirement", "owner criterion", "amended criterion"} {
						if !strings.Contains(f.Question, text) {
							t.Fatalf("missing %q: %s", text, f.Question)
						}
					}
				}
			}
			if !found {
				t.Fatal("missing amend approval ask")
			}
		})
	}
	checkWarning(h.eng)
	checkWarning(h.reload())
	rev := h.item("I1").Amend.Revision
	h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "", "I1", nil, &rev))
	sl := h.slice("I1.1")
	if sl.CriteriaRevision != 2 || sl.CriteriaRevisedBy != "" || sl.CriteriaRevisedReason != "" || !sl.CriteriaRevisedAt.IsZero() || len(sl.CriteriaHistory) != 2 || sl.CriteriaHistory[1].Origin != flow.EvAmendApproved {
		t.Fatal(sl)
	}
	_, err := h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 1, "stale"))
	wantCode(t, err, flow.CodeConflict)
	for _, automatic := range []bool{false, true} {
		t.Run(map[bool]string{false: "person", true: "automatic"}[automatic], func(t *testing.T) {
			h := amendHarness(t, automatic, false)
			h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "owner criterion")))
			h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1", 0, "item criterion")))
			rev := h.item("I1").ProposalRevision
			h.ok(h.eng.SendBackPlanAtRevision(ctx(), "pat", "", "I1", "replan", &rev))
			it := h.item("I1")
			if it.CriteriaRevision != 1 || it.RetiredCriteria["I1.1"].CriteriaRevision != 1 {
				t.Fatal(it)
			}
			h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", amendSpecs, ""))
			h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil))
			if sl := h.slice("I1.1"); sl.CriteriaRevision != 2 || sl.CriteriaRevisedBy != "" {
				t.Fatal(sl)
			}
			_, err := h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 1, "stale"))
			wantCode(t, err, flow.CodeConflict)
		})
	}
}

func TestCriteriaNotesOnlyAmendPreservesAttribution(t *testing.T) {
	h := amendHarness(t, false, false)
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "owner criterion")))
	before := h.slice("I1.1").CriteriaMetadata.Clone()
	decideAmend(h, "", 2, "JSON")
	claim, _ := claimAmend(h, "planner", "", "I1")
	patch := amendPatch()
	patch[0].Criteria = []string{"owner criterion"}
	patch[0].Notes = "updated implementation guidance"
	h.ok(h.eng.ProposePlanForRun(ctx(), "planner", "", claim.RunID, "I1", patch))
	revision := h.item("I1").Amend.Revision
	result := h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "", "I1", nil, &revision))
	if sl := h.slice("I1.1"); !reflect.DeepEqual(sl.CriteriaMetadata, before) || sl.Notes != patch[0].Notes {
		t.Fatal(sl)
	}
	for _, event := range result.Events {
		if event.Type == flow.EvCriteriaRevised {
			t.Fatal("amend emitted an owner revision", event)
		}
	}
}

func TestCriteriaRepeatedReplanGenerations(t *testing.T) {
	h := amendHarness(t, false, false)
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.2", 0, "owner criterion")))
	withdraw := func() {
		t.Helper()
		h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "replan"))
	}
	approve := func(specs []flow.SliceSpec) {
		t.Helper()
		h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", specs, ""))
		h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil))
	}
	withdraw()
	retired := h.item("I1").RetiredCriteria["I1.2"]
	// An intermediate plan omits I1.2; its retired history must survive that withdrawal.
	approve(amendSpecs[:1])
	withdraw()
	if got := h.item("I1").RetiredCriteria["I1.2"]; !reflect.DeepEqual(got, retired) {
		t.Fatal(got, retired)
	}
	specs := append([]flow.SliceSpec(nil), amendSpecs...)
	specs[1].Criteria = []string{"owner criterion"}
	approve(specs)
	for want := int64(2); want <= 3; want++ {
		sl := h.slice("I1.2")
		if sl.CriteriaRevision != want || sl.CriteriaRevisedBy != "" || sl.CriteriaRevisedReason != "" || !sl.CriteriaRevisedAt.IsZero() || len(sl.CriteriaHistory) != int(want) {
			t.Fatal(sl)
		}
		last := sl.CriteriaHistory[len(sl.CriteriaHistory)-1]
		if last.PreviousRevision != want-1 || last.Revision != want || !reflect.DeepEqual(last.PreviousCriteria, last.Criteria) || last.EventID == "" || last.At.IsZero() {
			t.Fatal(last)
		}
		_, err := h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.2", want-1, "stale"))
		wantCode(t, err, flow.CodeConflict)
		if want == 2 {
			withdraw()
			approve(specs)
		}
	}
	replay := h.reload()
	replay.View(func(s *flow.State) {
		if !reflect.DeepEqual(s.SliceView("I1.2"), h.slice("I1.2")) {
			t.Fatal("replanned criteria history differs after replay")
		}
	})
}

func TestCriteriaRevisionPreconditionsAndReleaseParents(t *testing.T) {
	for _, status := range []flow.ItemStatus{flow.ItemAwaitingRelease, flow.ItemReleasing, flow.ItemDone, flow.ItemDropped} {
		t.Run(string(status), func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			h.eng.View(func(s *flow.State) { s.Items["I1"].Status = status; s.Slices["I1.1"].Status = flow.SliceApproved })
			_, err := h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "updated"))
			if status == flow.ItemDone || status == flow.ItemDropped {
				wantCode(t, err, flow.CodeConflict)
			} else if err != nil {
				t.Fatal(err)
			}
			_, err = h.eng.ReviseCriteria(ctx(), "operator", "", criteriaRequest("I1.1", 0, "updated"))
			wantCode(t, err, flow.CodeForbidden)
		})
	}
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	h.ok(h.eng.TickRequest(ctx(), "other-command"))
	_, err := h.eng.ReviseCriteria(ctx(), "pat", "other-command", criteriaRequest("I1.1", 0, "new"))
	wantCode(t, err, flow.CodeConflict)
	req := criteriaRequest("I1.1", 0)
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "noop-key", req))
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "new")))
	_, err = h.eng.ReviseCriteria(ctx(), "pat", "noop-key", req)
	wantCode(t, err, flow.CodeConflict)
	for _, bad := range []flow.ReviseCriteriaRequest{
		criteriaRequest("I1.1", 0, "mrt_R1_"+strings.Repeat("a", 43)),
		criteriaRequest("I1.1", 0, make([]string, 51)...),
	} {
		if err := flow.ValidateCriteriaRevision(bad); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatal(err)
		}
	}
	for _, reason := range []string{"", "bad\x7f", "mrt_R1_" + strings.Repeat("a", 43)} {
		bad := criteriaRequest("I1.1", 1, "new")
		bad.Reason = reason
		if err := flow.ValidateCriteriaRevision(bad); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatal(err)
		}
	}
}

func TestCriteriaIntakeDivergence(t *testing.T) {
	h := newHarness(t, nil)
	items := []flow.BacklogItem{{Ref: "acme#1", Title: "Example", Owner: "pat", Criteria: []string{"source"}}}
	h.ok(h.eng.IntakeSource(ctx(), "pat", "", "default", "", items))
	h.ok(h.eng.StartPlan(ctx(), "planner", "", "default", "I1"))
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{{Title: "Slice", Repo: "acme/app"}}, ""))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil))
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1", 0, "owner criterion")))
	seq := h.eng.LastSeq()
	result := h.ok(h.eng.IntakeSource(ctx(), "pat", "", "default", "", items))
	if len(result.Events) != 0 || h.eng.LastSeq() != seq || !strings.Contains(strings.Join(result.Notes, " "), "diverge") || h.item("I1").Criteria[0] != "owner criterion" {
		t.Fatal(result, h.item("I1"))
	}
	h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Plan: intp(0)}))
	h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "revise plan"))
	if it := h.item("I1"); it.Status != flow.ItemReady || it.HoldsPlan {
		t.Fatal("send-back did not queue in Ready", it)
	}
	items[0].Title = "Updated source title"
	result = h.ok(h.eng.IntakeSource(ctx(), "pat", "", "default", "", items))
	if !strings.Contains(strings.Join(result.Notes, " "), "diverge") || h.item("I1").CriteriaRevision != 1 || h.item("I1").Criteria[0] != "owner criterion" || h.item("I1").Title != items[0].Title {
		t.Fatal(result, h.item("I1"))
	}
	h.ok(h.eng.IntakeSource(ctx(), "pat", "", "default", "", nil))
	h.ok(h.eng.IntakeSource(ctx(), "pat", "", "default", "", items))
	if h.item("I1").Criteria[0] != "owner criterion" || h.item("I1").CriteriaRevision != 1 {
		t.Fatal(h.item("I1"))
	}
}

// Source refresh must preserve owner revisions across withdrawal and restoration.
func TestCriteriaRevisionSendBackRefresh(t *testing.T) {
	for _, state := range []string{"planning", "ready", "restored"} {
		t.Run(state, func(t *testing.T) {
			h := newHarness(t, nil)
			items := sourceItems(1)
			items[0].Criteria = []string{"source"}
			h.intake(items...)
			h.approvedItemAt("I1", 1, 1)
			h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1", 0, "owner criterion")))
			metadata := h.item("I1").CriteriaMetadata
			tiers, approvers := []int{1}, []string{"team"}
			h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &approvers}))
			if state != "planning" {
				h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Plan: intp(0)}))
			}
			h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "revise plan"))
			check := func(stale bool) {
				t.Helper()
				it := h.item("I1")
				if !reflect.DeepEqual(it.CriteriaMetadata, metadata) || !reflect.DeepEqual(it.Criteria, []string{"owner criterion"}) || !it.PlanSentBack || it.SendBackReason != "revise plan" || it.SendBackReasonStale != stale || it.PlanConfirmedTier {
					t.Fatalf("refresh changed revision or send-back context: %+v", it)
				}
				h.eng.View(func(s *flow.State) {
					if _, allowed := s.Workstreams["default"].MergeSettings().ApprovalKind(*s.Items["I1"], s.Workstreams["default"].ReviewSettings(), nil, "team[bot]", "Bot", false); allowed {
						t.Fatal("refresh restored delegated approval authority")
					}
				})
				before := h.item("I1")
				h.eng = h.reload()
				if !reflect.DeepEqual(before, h.item("I1")) {
					t.Fatal("refresh replay differs")
				}
			}
			if state == "restored" {
				wantEventTypes(t, h.intake(), flow.EvItemShelved)
				result := h.intake(items...)
				wantEventTypes(t, result, flow.EvItemRestored)
				wantNote(t, result, "diverge")
				check(false)
			}
			result := h.intake(items...)
			wantEventTypes(t, result)
			wantNote(t, result, "diverge")
			check(false)
			items[0].Title, items[0].Details, items[0].Labels = "new title", "new details", []string{"example"}
			wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
			if it := h.item("I1"); it.Title != items[0].Title || it.Details != items[0].Details || !reflect.DeepEqual(it.Labels, items[0].Labels) {
				t.Fatal(it)
			}
			check(false)
			items[0].Intent = "new intent"
			wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
			check(true)
			items[0].Intent = ""
			wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
			check(true)
			h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Plan: intp(2)}))
			claim, ok := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "planner", "default", "I1")))
			if !ok {
				t.Fatal("missing planning claim")
			}
			brief := issuedDependencyBrief(h, claim.RunID)
			if !reflect.DeepEqual(brief.Item.CriteriaMetadata, metadata) || !reflect.DeepEqual(brief.Item.Criteria, []string{"owner criterion"}) {
				t.Fatal(brief)
			}
			h.eng.View(func(s *flow.State) {
				history, ok := s.PlanHistoryOf(claim.RunID)
				if !ok || !history.SendBackReasonStale || history.SendBackReason != "revise plan" {
					t.Fatal(history)
				}
			})
			h.ok(h.eng.ProposePlanForRun(ctx(), "planner", "", claim.RunID, "I1", []flow.SliceSpec{{Title: "Replacement", Repo: "acme/app"}}))
			h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "new reason"))
			if it := h.item("I1"); it.SendBackReasonStale || it.SendBackReason != "new reason" || !reflect.DeepEqual(it.CriteriaMetadata, metadata) {
				t.Fatal(it)
			}
		})
	}
}

func TestCriteriaFirstPRObservationQueuesUnobservedRevisions(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("runner")
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "before creation")))
	h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "example"))
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 1, "before observation")))
	h.ok(h.eng.PROpened(ctx(), "github", "", "I1.1", "acme/app", 7, "abc"))
	sl := h.slice("I1.1")
	if len(sl.PendingCriteriaSync) != 2 || sl.CriteriaPRBodySyncedRev != 0 || sl.PendingCriteriaSync[1].Revision != 2 {
		t.Fatal(sl)
	}
	h.ok(h.eng.CriteriaPRSynced(ctx(), "github", "", flow.CriteriaPRSyncedRequest{SliceID: sl.ID, Repo: "acme/app", Number: 7, Revision: 1, CommentID: "Q1"}))
	h.ok(h.eng.PROpened(ctx(), "github", "", "I1.1", "acme/app", 7, "new-head"))
	if len(h.slice("I1.1").PendingCriteriaSync) != 1 {
		t.Fatal("same-PR observation requeued acknowledged revision")
	}
}

func TestCriteriaVerifyAskProjectsItsTargetRevision(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "updated")))
	raised := h.ok(h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, flow.AskVerify, "verify this slice", "pat"))
	var ref struct {
		ID string `json:"flag_id"`
	}
	if err := json.Unmarshal(raised.Events[0].Data, &ref); err != nil {
		t.Fatal(err)
	}
	check := func(rev int64, outdated bool) {
		h.eng.View(func(s *flow.State) {
			flag := s.FlagView(s.Flags[ref.ID])
			if flag.CriteriaRevision != 1 || flag.CurrentCriteriaRevision != rev || flag.CriteriaOutOfDate != outdated {
				t.Fatal(flag)
			}
		})
	}
	check(1, false)
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 1, "updated again")))
	check(2, true)
}

func TestCriteriaReplacementPRResetsSync(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("runner")
	h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "example"))
	h.ok(h.eng.PROpened(ctx(), "github", "", "I1.1", "acme/app", 7, "abc"))
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "first")))
	h.ok(h.eng.CriteriaPRSynced(ctx(), "github", "", flow.CriteriaPRSyncedRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, Revision: 1, CommentID: "old-comment", BodySynced: true}))
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 1, "second")))
	h.ok(h.eng.PROpened(ctx(), "github", "", "I1.1", "acme/app", 8, "def"))
	sl := h.slice("I1.1")
	if sl.CriteriaPRBodySyncedRev != 0 || len(sl.CriteriaSyncComments) != 0 || len(sl.PendingCriteriaSync) != 2 {
		t.Fatal(sl)
	}
	for i, p := range sl.PendingCriteriaSync {
		if p.Repo != "acme/app" || p.Number != 8 || p.Revision != int64(i+1) {
			t.Fatal(p)
		}
	}
	_, err := h.eng.CriteriaPRSynced(ctx(), "github", "", flow.CriteriaPRSyncedRequest{SliceID: sl.ID, Repo: "acme/app", Number: 7, Revision: 2, CommentID: "late-comment"})
	wantCode(t, err, flow.CodeConflict)
	for _, p := range append([]flow.PendingCriteriaSync(nil), sl.PendingCriteriaSync...) {
		h.ok(h.eng.CriteriaPRSynced(ctx(), "github", "", flow.CriteriaPRSyncedRequest{SliceID: sl.ID, Repo: p.Repo, Number: p.Number, Revision: p.Revision, CommentID: fmt.Sprintf("new-%d", p.Revision), BodySynced: p.Revision == 2}))
	}
	if sl = h.slice("I1.1"); len(sl.PendingCriteriaSync) != 0 || sl.CriteriaPRBodySyncedRev != 2 {
		t.Fatal(sl)
	}
}

func TestCriteriaSliceViewOwnsPRAndSyncHistory(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Forks = map[string]string{"acme/app": "example/app"} })
	h.backlog(1)
	h.approvedItem("I1", 1)
	h.claim("runner")
	h.ok(h.eng.Submit(ctx(), "runner", "", "R1", "topic"))
	h.ok(h.eng.PROpened(ctx(), "github", "", "I1.1", "acme/app", 7, "abc"))
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "first")))
	h.ok(h.eng.CriteriaPRSynced(ctx(), "github", "", flow.CriteriaPRSyncedRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, Revision: 1, CommentID: "Q1", BodySynced: true}))
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 1, "second")))
	before := h.slice("I1.1")
	h.eng.View(func(s *flow.State) {
		view := s.SliceView("I1.1")
		view.PR.Repo, view.PR.Number = "other/app", 99
		view.Criteria[0] = "changed"
		view.CriteriaHistory[1].Criteria[0] = "changed"
		view.CriteriaHistory[1].PreviousCriteria[0] = "changed"
		view.PendingCriteriaSync[0].Criteria[0] = "changed"
		view.PendingCriteriaSync[0].PreviousCriteria[0] = "changed"
		view.CriteriaSyncComments[0] = "changed"
	})
	if got := h.slice("I1.1"); !reflect.DeepEqual(got, before) {
		t.Fatal("slice view aliases engine state", got, before)
	}
}

func TestCriteriaRevisionTextBounds(t *testing.T) {
	for _, target := range []string{"I1", "I1.1"} {
		for _, char := range []string{"x", "界"} {
			for _, field := range []string{"reason", "criterion"} {
				t.Run(target+char+field, func(t *testing.T) {
					h := newHarness(t, nil)
					h.backlog(1)
					h.approvedItem("I1", 1)
					h.ok(h.eng.PROpened(ctx(), "github", "", "I1.1", "acme/app", 7, "abc"))
					req := criteriaRequest(target, 0, "new")
					limit := flow.MaxCriterionRunes
					if field == "reason" {
						limit = flow.MaxCriteriaReasonRunes
						req.Reason = strings.Repeat(char, limit+1)
					} else {
						req.Criteria = []string{strings.Repeat(char, limit+1)}
					}
					before := h.eng.LastSeq()
					oldSlice, oldItem := h.slice("I1.1"), h.item("I1")
					_, err := h.eng.ReviseCriteria(ctx(), "pat", "bounded", req)
					wantCode(t, err, flow.CodeInvalid)
					if before != h.eng.LastSeq() || !reflect.DeepEqual(oldSlice, h.slice("I1.1")) || !reflect.DeepEqual(oldItem, h.item("I1")) {
						t.Fatal("refused edit changed criteria state")
					}
					if field == "reason" {
						req.Reason = strings.Repeat(char, limit)
					} else {
						req.Criteria = []string{strings.Repeat(char, limit)}
					}
					h.ok(h.eng.ReviseCriteria(ctx(), "pat", "bounded", req))
				})
			}
		}
	}
}

func TestCriteriaSyncAuthorization(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.CriteriaSyncActor = "poller"
		cfg.ServiceActors = map[string]bool{"intake": true}
	})
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.ok(h.eng.Claim(ctx(), "runner", "", "runner", "", "I1.1"))
	grant, err := h.eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	h.ok(h.eng.PROpened(ctx(), "github", "", "I1.1", "acme/app", 7, "abc"))
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 0, "new")))
	req := flow.CriteriaPRSyncedRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, Revision: 1, CommentID: "reviewer-comment"}
	before := h.slice("I1.1")
	for _, who := range []string{"pat", "outsider", "github", "intake", ""} {
		_, err := h.eng.CriteriaPRSynced(ctx(), who, "ack", req)
		wantCode(t, err, flow.CodeForbidden)
		if !reflect.DeepEqual(before, h.slice("I1.1")) {
			t.Fatal("unauthorized ack changed pending work")
		}
	}
	_, err = h.eng.CriteriaPRSynced(flow.WithRunGrant(ctx(), grant), "operator", "ack", req)
	wantCode(t, err, flow.CodeForbidden)
	req.CommentID = "notice"
	h.ok(h.eng.CriteriaPRSynced(ctx(), "poller", "ack", req))
	if r := h.ok(h.eng.CriteriaPRSynced(ctx(), "poller", "ack", req)); !r.Duplicate {
		t.Fatal(r)
	}
	changed := req
	changed.CommentID = "different"
	_, err = h.eng.CriteriaPRSynced(ctx(), "poller", "ack", changed)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.CriteriaPRSynced(ctx(), "pat", "ack", req)
	wantCode(t, err, flow.CodeForbidden)
	// Revocation applies even to an exact retry after replay.
	h.cfg.CriteriaSyncActor = ""
	h.eng = h.reload()
	_, err = h.eng.CriteriaPRSynced(ctx(), "poller", "ack", req)
	wantCode(t, err, flow.CodeForbidden)
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1.1", 1, "newer")))
	req.Revision = 2
	h.ok(h.eng.CriteriaPRSynced(ctx(), "operator", "", req))
}

func TestCriteriaSyncRequiresExplicitConfiguration(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.CriteriaSyncActor = ""
		cfg.Operators = nil
		cfg.ServiceActors = map[string]bool{"github": true}
	})
	for _, who := range []string{"github", "operator", "pat", ""} {
		_, err := h.eng.CriteriaPRSynced(ctx(), who, "", flow.CriteriaPRSyncedRequest{})
		wantCode(t, err, flow.CodeForbidden)
	}
}
