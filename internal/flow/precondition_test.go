package flow_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestItemOwnerPrecondition(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.IntakeActors = []string{"pat"} })
	items := sourceItems(1, 2)
	h.intake(items...)
	pat := "pat"
	subject := flow.Subject{Kind: flow.SubjectItem, ID: "I1"}
	h.ok(h.eng.RaiseFlag(ctx(), "planner", "", subject, flow.AskAnswer, "Which format?", ""))
	proposal := h.ok(h.eng.ProposeAction(proposalAuth("planner"), "planner", "", answerRequest("F1")))
	before := h.eng.LastSeq()
	wrong := "sam"
	_, err := h.eng.SetOwnerIf(ctx(), pat, "stale", "I1", "lee", &wrong)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.SetOwnerIf(ctx(), pat, "", "I99", "lee", &wrong)
	wantCode(t, err, flow.CodeNotFound)
	wantNoPreconditionEvents(t, h.eng, before, flow.EvItemOwnerChanged, flow.EvActionClosed)
	check := func(owner, status string) {
		t.Helper()
		h.eng.View(func(s *flow.State) {
			if s.Items["I1"].Owner != owner || s.Flags["F1"].Owner != owner {
				t.Fatal(s.Items["I1"].Owner, s.Flags["F1"].Owner)
			}
			for _, action := range s.AllProposals() {
				if action.ID == proposal.ProposalID && action.Status == status {
					return
				}
			}
			t.Fatalf("proposal %s not %s", proposal.ProposalID, status)
		})
	}
	check("pat", "pending")
	first := h.ok(h.eng.SetOwnerIf(ctx(), pat, "owner", "I1", "sam", &pat))
	wantEventTypes(t, first, flow.EvItemOwnerChanged, flow.EvActionClosed)
	check("sam", "stale")
	duplicate := h.ok(h.eng.SetOwnerIf(ctx(), pat, "owner", "I1", "sam", &pat))
	if !duplicate.Duplicate || !reflect.DeepEqual(duplicate.Events, first.Events) {
		t.Fatal(duplicate)
	}
	h.ok(h.eng.Assign(ctx(), "sam", "assign", "I1", "laptop"))
	h.ok(h.eng.AddRule(ruleAuth(pat), pat, "rule", "default", flow.RuleSpec{Trigger: flow.EvItemDone}))
	h.ok(h.eng.TickRequest(ctx(), "tick"))
	items[0].Owner = "lee"
	intake := h.ok(h.eng.IntakeBacklog(ctx(), pat, "intake", "default", items))
	if releaseEventCount(intake, flow.EvItemOwnerChanged) != 1 {
		t.Fatal(intake)
	}
	before = h.eng.LastSeq()
	for _, test := range []struct {
		id, item, owner string
		expected        *string
	}{
		{"owner", "I1", "sam", &wrong}, {"owner", "I2", "sam", &pat}, {"owner", "I1", "lee", &pat},
		{"assign", "I1", "sam", &pat}, {"intake", "I1", "lee", &wrong}, {"former-owner", "I1", "sam", &pat},
	} {
		_, err := h.eng.SetOwnerIf(ctx(), pat, test.id, test.item, test.owner, test.expected)
		wantCode(t, err, flow.CodeConflict)
	}
	for _, id := range []string{"rule", "tick"} {
		_, err := h.eng.SetOwnerIf(ctx(), pat, id, "I1", "sam", &pat)
		wantCode(t, err, flow.CodeForbidden)
	}
	_, err = h.eng.SetOwner(ctx(), pat, "", "I1", "sam")
	wantCode(t, err, flow.CodeForbidden)
	wantNoPreconditionEvents(t, h.eng, before, flow.EvItemOwnerChanged, flow.EvActionClosed)
	check("lee", "stale")
}

func wantNoPreconditionEvents(t *testing.T, engine *flow.Engine, after int64, types ...string) {
	t.Helper()
	for _, event := range engine.EventsAfter(after, 0) {
		for _, kind := range types {
			if event.Type == kind {
				t.Fatalf("unexpected event %s: %s", event.Type, event.Data)
			}
		}
	}
}

func TestReleaseDonePrecondition(t *testing.T) {
	for _, kind := range []string{"run", "verify", "unclaimed"} {
		t.Run(kind, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			slice := h.claim("builder").SliceID
			h.toReview(slice)
			h.ok(h.eng.PRMerged(ctx(), "github", "", slice, "rev"))
			wait := func() flow.ReleaseWaitRef {
				t.Helper()
				var item flow.Item
				h.eng.View(func(state *flow.State) { item = state.ItemView("I1") })
				if item.ReleaseWait == nil {
					t.Fatalf("no release wait for %s (%s)", item.ID, item.Status)
				}
				return item.ReleaseWait.Ref()
			}
			unclaimed := wait()
			run := h.claimRelease("pat", "I1")
			running := wait()
			stale := func(expected flow.ReleaseWaitRef) {
				t.Helper()
				before := h.eng.LastSeq()
				_, err := h.eng.ReleaseDoneIf(ctx(), "pat", "stale", "I1", &expected)
				wantCode(t, err, flow.CodeConflict)
				wantNoPreconditionEvents(t, h.eng, before, flow.EvReleaseDone, flow.EvRunClosed)
			}
			stale(unclaimed)
			stale(flow.ReleaseWaitRef{Kind: "run", RunID: "R99"})
			if kind == "verify" {
				h.ok(h.eng.ReportRelease(ctx(), "pat", "", run.RunID, released))
				stale(running)
				stale(flow.ReleaseWaitRef{Kind: "verify", FlagID: "F99"})
			} else if kind == "unclaimed" {
				h.ok(h.eng.ReleaseRun(ctx(), "pat", "", run.RunID))
				stale(running)
			}
			expected := wait()
			if expected.Kind != kind {
				t.Fatal(expected)
			}
			first := h.ok(h.eng.ReleaseDoneIf(ctx(), "pat", "finish", "I1", &expected))
			h.wantDone("I1")
			duplicate := h.ok(h.eng.ReleaseDoneIf(ctx(), "pat", "finish", "I1", &expected))
			if !duplicate.Duplicate || !reflect.DeepEqual(duplicate.Events, first.Events) {
				t.Fatal(duplicate)
			}
			_, err := h.eng.ReleaseDoneIf(ctx(), "pat", "finish", "I2", &expected)
			wantCode(t, err, flow.CodeConflict)
			expected.FlagID = "F99"
			_, err = h.eng.ReleaseDoneIf(ctx(), "pat", "finish", "I1", &expected)
			wantCode(t, err, flow.CodeConflict)
		})
	}
}

func TestPlanProposalRevisionReplays(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	for _, title := range []string{"First", "Second"} {
		before := h.item("I1").ProposalRevision
		result := h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{{Title: title, Repo: "acme/app"}}, ""))
		var revision int64
		for _, event := range result.Events {
			if event.Type == flow.EvPlanProposed {
				revision = event.Seq
			}
		}
		var replayed int64
		h.reload().View(func(state *flow.State) { replayed = state.Items["I1"].ProposalRevision })
		if revision <= before || replayed != revision {
			t.Fatal(before, revision, replayed)
		}
	}
}

func TestSendBackRevisionPrecondition(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		approved  bool
		eventType string
	}{
		{"decline pending plan", false, flow.EvPlanDeclined},
		{"withdraw approved plan", true, flow.EvPlanSentBack},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
			h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, ""))
			if scenario.approved {
				h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", intp(2)))
			}
			revision := h.item("I1").ProposalRevision
			stale := revision + 1
			const reason = "Needs more detail"
			var decline struct {
				ItemID   string `json:"item_id"`
				Revision int64  `json:"revision"`
			}
			assertUnchanged := func(before flow.Item, seq int64) {
				t.Helper()
				if after := h.item("I1"); !reflect.DeepEqual(after, before) {
					t.Fatalf("item changed: %+v → %+v", before, after)
				}
				for _, event := range h.eng.EventsAfter(seq, 0) {
					if event.Type == scenario.eventType {
						if err := json.Unmarshal(event.Data, &decline); err != nil || decline.ItemID == "I1" {
							t.Fatal(event, err)
						}
					}
				}
			}
			before, seq := h.item("I1"), h.eng.LastSeq()
			_, err := h.eng.SendBackPlanAtRevision(ctx(), "pat", "stale", "I1", reason, &stale)
			wantCode(t, err, flow.CodeConflict)
			assertUnchanged(before, seq)

			first := h.ok(h.eng.SendBackPlanAtRevision(ctx(), "pat", "confirmed", "I1", reason, &revision))
			for _, event := range first.Events {
				if event.Type == scenario.eventType {
					if err := json.Unmarshal(event.Data, &decline); err != nil {
						t.Fatal(err)
					}
				}
			}
			before, seq = h.item("I1"), h.eng.LastSeq()
			if decline.ItemID != "I1" || decline.Revision != revision || before.Status != flow.ItemPlanning || len(before.Proposal) != 0 || before.SendBackReason != reason {
				t.Fatal(first, before)
			}
			replay := h.ok(h.eng.SendBackPlanAtRevision(ctx(), "pat", "confirmed", "I1", reason, &revision))
			if !replay.Duplicate || !reflect.DeepEqual(first.Events, replay.Events) {
				t.Fatal(first, replay)
			}
			assertUnchanged(before, seq)
			_, err = h.eng.SendBackPlanAtRevision(ctx(), "pat", "confirmed", "I1", reason, &stale)
			wantCode(t, err, flow.CodeConflict)
			assertUnchanged(before, seq)
		})
	}
}

func TestFlagOwnerPreconditionDoesNotReplayAClosureAsAnAnswer(t *testing.T) {
	tier := 2
	h := planGateHarness(t, flow.PlanGate{Approval: "never"}, &tier)
	proposeWithToken(h, claimGatePlan(h))
	item := h.item("I1")
	if item.AutoApproval == nil || item.ProposalRevision <= 0 {
		t.Fatal(item)
	}
	closed := h.ok(h.eng.SendBackPlanAtRevision(ctx(), "pat", "send-back", "I1", "Needs detail", &item.ProposalRevision))
	wantEventTypes(t, closed, flow.EvFlagResolved, flow.EvPlanSentBack)
	after := h.eng.LastSeq()
	result, err := h.eng.ResolveFlagAsOwner(ctx(), "pat", "send-back", item.AutoApproval.NoticeID, "Answer", "pat")
	wantCode(t, err, flow.CodeConflict)
	if len(result.Events) != 0 || result.Duplicate {
		t.Fatal(result)
	}
	for _, event := range h.eng.EventsAfter(after, 0) {
		if event.Type == flow.EvFlagResolved {
			t.Fatal(event)
		}
	}
}
