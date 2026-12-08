package flow_test

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

const proposalIssuer = "https://login.example.com"

var proposalItem = flow.Subject{Kind: flow.SubjectItem, ID: "I1"}

func proposalAuth(actor string) context.Context {
	return flow.WithAuth(ctx(), proposalIssuer, actor+"-id")
}

func answerRequest(flag string) flow.ProposalRequest {
	return flow.ProposalRequest{Kind: flow.ProposalAnswer, FlagID: flag, Args: json.RawMessage(`{"answer":"Use JSON"}`), Note: "Draft"}
}

func planRequest(args string) flow.ProposalRequest {
	return flow.ProposalRequest{Kind: flow.ProposalPlanApprove, ItemID: "I1", Args: json.RawMessage(args)}
}

func proposalFlag(h *harness, subject flow.Subject, ask flow.AskType, owner string) string {
	h.t.Helper()
	result := h.ok(h.eng.RaiseFlag(ctx(), "bot", "", subject, ask, "What should we do?", owner))
	return proposalData(h.t, result.Events[0])["flag_id"].(string)
}

func proposalData(t *testing.T, ev flow.Event) map[string]any {
	t.Helper()
	var data map[string]any
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	return data
}

func proposeAnswer(h *harness, key, flag string) flow.Result {
	h.t.Helper()
	return h.ok(h.eng.ProposeAction(proposalAuth("bot"), "bot", key, answerRequest(flag)))
}

func proposalStatus(h *harness, id, want string) {
	h.t.Helper()
	h.eng.View(func(s *flow.State) {
		p := s.Proposal(id)
		if p == nil {
			h.t.Fatalf("missing proposal %s", id)
		}
		if status, _ := s.ProposalStatus(p, h.clock.Now()); status != want {
			h.t.Fatalf("proposal %s: %s, want %s", id, status, want)
		}
	})
}

func checkProposalConfirmation(t *testing.T, confirmed, direct flow.Result) {
	t.Helper()
	if len(confirmed.Events) != len(direct.Events)+1 {
		t.Fatalf("confirmed %+v, direct %+v", confirmed, direct)
	}
	var ids []any
	for index, event := range direct.Events {
		got := confirmed.Events[index]
		if got.Type != event.Type || string(got.Data) != string(event.Data) {
			t.Fatalf("confirmed %s %s, direct %s %s", got.Type, got.Data, event.Type, event.Data)
		}
		ids = append(ids, got.ID)
	}
	marker := confirmed.Events[len(ids)]
	if marker.Type != flow.EvActionConfirmed || !reflect.DeepEqual(proposalData(t, marker)["events"], ids) {
		t.Fatalf("wrong confirmation marker: %+v", marker)
	}
	for _, event := range confirmed.Events {
		if event.Actor != "pat" || event.Auth == nil || event.Auth.Issuer != proposalIssuer || event.Auth.Subject != "pat-id" {
			t.Fatalf("incorrect confirmation attribution: %+v", event)
		}
	}
}

func TestProposalAnswerConfirmation(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	flag := proposalFlag(h, proposalItem, flow.AskAnswer, "pat")
	created := proposeAnswer(h, "create", flag)
	wantEventTypes(t, created, flow.EvActionProposed)
	ev := created.Events[0]
	data := proposalData(t, ev)
	if created.ProposalID != "P1" || data["proposal_id"] != "P1" || data["item_id"] != "I1" || data["flag_id"] != flag || data["addressee"] != "pat" || ev.Actor != "bot" || ev.Auth == nil || ev.Auth.Issuer != proposalIssuer || ev.Auth.Subject != "bot-id" {
		t.Fatalf("wrong proposed event: %+v, %v", ev, data)
	}
	h.eng.View(func(s *flow.State) {
		if s.Flags[flag].Closed {
			t.Fatal("proposal closed flag")
		}
	})
	before := h.eng.LastSeq()
	for _, actor := range []string{"bot", "operator", "stranger"} {
		_, err := h.eng.ConfirmAction(proposalAuth(actor), actor, "confirm", created.ProposalID)
		wantCode(t, err, flow.CodeForbidden)
	}
	if h.eng.LastSeq() != before {
		t.Fatalf("forbidden confirm appended events: %+v", h.eng.EventsAfter(before, 0))
	}
	direct := newHarness(t, nil)
	direct.backlog(1)
	proposalFlag(direct, proposalItem, flow.AskAnswer, "pat")
	want := direct.ok(direct.eng.ResolveFlag(proposalAuth("pat"), "pat", "", flag, "Use JSON"))
	confirmed := h.ok(h.eng.ConfirmAction(proposalAuth("pat"), "pat", "confirm", created.ProposalID))
	checkProposalConfirmation(t, confirmed, want)
	if proposalData(t, confirmed.Events[0])["resolution"] != "answered" {
		t.Fatal("flag was not answered")
	}
	proposalStatus(h, created.ProposalID, "confirmed")
}

func TestProposalAnswerForSlice(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	flag := proposalFlag(h, flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, flow.AskAnswer, "pat")
	created := proposeAnswer(h, "", flag)
	wantEventTypes(t, created, flow.EvActionProposed)
	if data := proposalData(t, created.Events[0]); data["item_id"] != "I1" || data["flag_id"] != flag {
		t.Fatalf("wrong slice ask target: %v", data)
	}
	confirmed := h.ok(h.eng.ConfirmAction(proposalAuth("pat"), "pat", "", created.ProposalID))
	wantEventTypes(t, confirmed, flow.EvFlagResolved, flow.EvActionConfirmed)
	if data := proposalData(t, confirmed.Events[0]); data["flag_id"] != flag || data["resolution"] != "answered" {
		t.Fatalf("wrong slice ask resolution: %v", data)
	}
}

func TestProposalPlanPinsRevisionAcrossReplay(t *testing.T) {
	setup := func() (*harness, flow.Result) {
		h := newHarness(t, nil)
		h.backlog(1)
		h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
		plan := h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", gateTestSlices, "pat"))
		return h, plan
	}
	h, plan := setup()
	h.eng = h.reload()
	first := h.ok(h.eng.ProposeAction(proposalAuth("bot"), "bot", "", planRequest(`{}`)))
	extra := proposalFlag(h, proposalItem, flow.AskApprove, "other")
	second := h.ok(h.eng.ProposeAction(proposalAuth("bot"), "bot", "", planRequest(`{"tier":0}`)))
	pinned := proposalData(t, plan.Events[1])["flag_id"]
	for _, test := range []struct {
		result flow.Result
		tier   float64
	}{{first, 2}, {second, 0}} {
		data := proposalData(t, test.result.Events[0])
		if data["tier"] != nil || data["args"].(map[string]any)["tier"] != test.tier || data["flag_id"] != pinned || data["flag_id"] == extra || data["plan_seq"] != float64(plan.Events[0].Seq) || data["addressee"] != "pat" {
			t.Fatalf("incorrect pin: %v", data)
		}
		proposalStatus(h, test.result.ProposalID, "pending")
	}
	direct, _ := setup()
	proposalFlag(direct, proposalItem, flow.AskApprove, "other")
	revision := direct.item("I1").ProposalRevision
	want := direct.ok(direct.eng.ApprovePlanAtRevision(proposalAuth("pat"), "pat", "", "I1", intp(0), &revision))
	confirmed := h.ok(h.eng.ConfirmAction(proposalAuth("pat"), "pat", "confirm", second.ProposalID))
	wantEventTypes(t, confirmed, flow.EvFlagResolved, flow.EvFlagResolved, flow.EvPlanApproved, flow.EvActionConfirmed)
	checkProposalConfirmation(t, confirmed, want)
	if got := proposalData(t, confirmed.Events[2])["revision"]; got != float64(plan.Events[0].Seq) {
		t.Fatalf("approved revision = %v, want %d", got, plan.Events[0].Seq)
	}
	before := h.eng.LastSeq()
	_, err := h.eng.ApprovePlanAtRevision(proposalAuth("pat"), "pat", "confirm", "I1", intp(0), &revision)
	wantCode(t, err, flow.CodeConflict)
	wantEventTypes(t, flow.Result{Events: h.eng.EventsAfter(before, 0)})
	h.eng = h.reload()
	proposalStatus(h, first.ProposalID, "stale")
	proposalStatus(h, second.ProposalID, "confirmed")
	h.eng.View(func(s *flow.State) {
		if item := s.Items["I1"]; item.PlanApprovedBy != "pat" {
			t.Fatalf("plan approved by %q, want pat", item.PlanApprovedBy)
		}
		for _, event := range confirmed.Events {
			if p := s.ProposalForEvent(event.ID); p == nil || p.ID != second.ProposalID {
				t.Fatalf("missing result index after replay: %s", event.ID)
			}
		}
	})
	wantEventTypes(t, h.ok(h.eng.SendBackPlanAtRevision(proposalAuth("pat"), "pat", "", "I1", "Needs detail", &revision)), flow.EvPlanSentBack)
}

func TestProposalRefusals(t *testing.T) {
	t.Run("plan", func(t *testing.T) {
		h := newHarness(t, nil)
		h.backlog(1)
		refuse := func(args string, code flow.ErrorCode) {
			t.Helper()
			before := h.eng.LastSeq()
			_, err := h.eng.ProposeAction(proposalAuth("bot"), "bot", "", planRequest(args))
			wantCode(t, err, code)
			if h.eng.LastSeq() != before {
				t.Fatal("refused plan appended events")
			}
		}
		refuse(`{}`, flow.CodeConflict)
		h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
		refuse(`{}`, flow.CodeConflict)
		h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", gateTestSlices, "planner"))
		refuse(`{}`, flow.CodeConflict)
		refuse(`{"tier":-1}`, flow.CodeInvalid)
		refuse(`{"tier":4}`, flow.CodeInvalid)
		gate, err := flow.ParsePlanGate("never")
		if err != nil {
			t.Fatal(err)
		}
		h = planGateHarness(t, gate, intp(1))
		proposeWithToken(h, claimGatePlan(h))
		refuse(`{}`, flow.CodeConflict)
	})
	t.Run("answer", func(t *testing.T) {
		h := newHarness(t, nil)
		h.backlog(1)
		h.approvedItemAt("I1", 1, 1)
		itemApprove := proposalFlag(h, proposalItem, flow.AskApprove, "pat")
		slice := h.claimAndApprove()
		sliceApprove := proposalFlag(h, flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, flow.AskApprove, "pat")
		h.ok(h.eng.MergeReadiness(ctx(), "github", "", slice, "acme/app", 10, "sha-"+slice, "", true, ""))
		var merge string
		h.eng.View(func(s *flow.State) { merge = s.SliceView(slice).MergeAsk.ID })
		for _, flag := range []string{itemApprove, sliceApprove, merge} {
			_, err := h.eng.ProposeAction(proposalAuth("bot"), "bot", "", answerRequest(flag))
			wantCode(t, err, flow.CodeConflict)
		}
		release := newHarness(t, nil)
		release.backlog(1)
		release.approvedItem("I1", 1)
		release.ok(release.eng.PRMerged(ctx(), "github", "", release.claimAndApprove(), ""))
		release.ok(release.eng.ReportRelease(ctx(), "releaser", "", release.claimRelease("releaser", "I1").RunID, released))
		_, err := release.eng.ProposeAction(proposalAuth("bot"), "bot", "", answerRequest(release.item("I1").ReleaseSignoff))
		wantCode(t, err, flow.CodeConflict)
	})
	t.Run("review ask", func(t *testing.T) {
		h, req := reviewAskHarness(t)
		h.raiseReview(req)
		asks := h.inbox("pat")
		if len(asks) != 1 || asks[0].Ask != flow.AskReview {
			t.Fatalf("wanted one open review ask, got %v", asks)
		}
		before := h.eng.LastSeq()
		_, err := h.eng.ProposeAction(proposalAuth("bot"), "bot", "", answerRequest(asks[0].ID))
		wantCode(t, err, flow.CodeConflict)
		if h.eng.LastSeq() != before {
			t.Fatal("refused answer appended events")
		}
	})
}

func TestProposalTimedOutAnswerIsStale(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	flagID := proposalFlag(h, proposalItem, flow.AskAnswer, "pat")
	id := proposeAnswer(h, "create", flagID).ProposalID
	check := func(closed bool, wantStatus, wantReason string) {
		t.Helper()
		before := h.eng.LastSeq()
		h.eng.View(func(state *flow.State) {
			if flag := state.Flags[flagID]; flag.Closed != closed || (closed && flag.Outcome != "timed_out") {
				t.Fatalf("unexpected flag: %+v", flag)
			}
			proposal := state.Proposal(id)
			if status, reason := state.ProposalStatus(proposal, h.clock.Now()); status != wantStatus || reason != wantReason {
				t.Fatalf("status = (%q, %q), want (%q, %q)", status, reason, wantStatus, wantReason)
			}
			for _, stored := range []string{"confirmed", "declined", "withdrawn", "stale"} {
				copy := *proposal
				copy.Status = stored
				if status, reason := state.ProposalStatus(&copy, h.clock.Now()); status != stored || reason != "" {
					t.Fatalf("stored %q: status = (%q, %q)", stored, status, reason)
				}
			}
		})
		if h.eng.LastSeq() != before {
			t.Fatal("status check appended events")
		}
	}
	h.clock.advance(h.cfg.AskTimeout - time.Nanosecond)
	check(false, "pending", "")
	h.clock.advance(time.Nanosecond)
	check(false, "stale", "timed_out")
	h.ok(h.eng.Tick(ctx()))
	check(true, "stale", "timed_out")
}

func TestProposalStaleness(t *testing.T) {
	for _, cause := range []string{"direct answer", "direct answer with owner precondition", "timeout", "new revision", "plan declined"} {
		t.Run(cause, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			var created flow.Result
			switch cause {
			case "new revision", "plan declined":
				h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
				h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", gateTestSlices, "pat"))
				created = h.ok(h.eng.ProposeAction(proposalAuth("bot"), "bot", "", planRequest(`{}`)))
				if cause == "new revision" {
					h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", gateTestSlices, "pat"))
				} else {
					wantEventTypes(t, h.ok(h.eng.SendBackPlan(proposalAuth("pat"), "pat", "", "I1", "Needs detail")), flow.EvFlagResolved, flow.EvPlanDeclined)
				}
			default:
				flag := proposalFlag(h, proposalItem, flow.AskAnswer, "pat")
				created = proposeAnswer(h, "", flag)
				switch cause {
				case "direct answer":
					h.ok(h.eng.ResolveFlag(ctx(), "bot", "", flag, "Use JSON"))
				case "direct answer with owner precondition":
					resolved := h.ok(h.eng.ResolveFlagAsOwner(proposalAuth("pat"), "pat", "", flag, "Use JSON", "pat"))
					wantEventTypes(t, resolved, flow.EvFlagResolved)
					if data := proposalData(t, resolved.Events[0]); data["owner"] != "pat" || data["resolution"] != "answered" {
						t.Fatalf("wrong owner-checked resolution: %v", data)
					}
				case "timeout":
					h.clock.advance(h.cfg.AskTimeout + time.Second)
				}
			}
			if cause != "timeout" {
				proposalStatus(h, created.ProposalID, "stale")
			}
			before := h.eng.LastSeq()
			_, err := h.eng.ConfirmAction(proposalAuth("pat"), "pat", "confirm", created.ProposalID)
			wantCode(t, err, flow.CodeConflict)
			_, err = h.eng.DeclineAction(proposalAuth("pat"), "pat", "", created.ProposalID, "")
			wantCode(t, err, flow.CodeConflict)
			_, err = h.eng.WithdrawAction(proposalAuth("bot"), "bot", "", created.ProposalID, "")
			wantCode(t, err, flow.CodeConflict)
			_, err = h.eng.DeclineAction(proposalAuth("other"), "other", "", created.ProposalID, "")
			wantCode(t, err, flow.CodeForbidden)
			_, err = h.eng.WithdrawAction(proposalAuth("other"), "other", "", created.ProposalID, "")
			wantCode(t, err, flow.CodeForbidden)
			after := flow.Result{Events: h.eng.EventsAfter(before, 0)}
			if cause == "timeout" {
				wantEventTypes(t, after, flow.EvFlagTimedOut)
			} else {
				wantEventTypes(t, after)
			}
			proposalStatus(h, created.ProposalID, "stale")
		})
	}
}

func TestProposalOwnerChanges(t *testing.T) {
	for _, mode := range []string{"manual", "source", "source already matches"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.IntakeActors = []string{"source-bot"} })
			items := sourceItems(1)
			intake := func() flow.Result {
				return h.ok(h.eng.IntakeSource(ctx(), "source-bot", "", "default", "", items))
			}
			intake()
			owner := "pat"
			if mode == "source already matches" {
				h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "lee"))
				owner = "lee"
			}
			created := proposeAnswer(h, "", proposalFlag(h, proposalItem, flow.AskAnswer, owner))
			var changed flow.Result
			if mode == "manual" {
				changed = h.ok(h.eng.SetOwner(ctx(), "pat", "owner", "I1", "lee"))
				replay := h.ok(h.eng.SetOwner(ctx(), "pat", "owner", "I1", "lee"))
				if !replay.Duplicate || !reflect.DeepEqual(replay.Events, changed.Events) {
					t.Fatalf("legacy owner replay changed: %+v", replay)
				}
			} else {
				items[0].Owner = "lee"
				changed = intake()
			}
			if mode == "source already matches" {
				wantEventTypes(t, changed, flow.EvItemOwnerChanged)
				h.ok(h.eng.ConfirmAction(proposalAuth("lee"), "lee", "", created.ProposalID))
				return
			}
			wantEventTypes(t, changed, flow.EvItemOwnerChanged, flow.EvActionClosed)
			data := proposalData(t, changed.Events[1])
			if data["status"] != "stale" || data["reason"] != nil || data["proposal_id"] != created.ProposalID {
				t.Fatalf("wrong stale close: %v", data)
			}
			h.ok(h.eng.SetOwner(ctx(), "lee", "", "I1", "pat"))
			h.eng = h.reload()
			proposalStatus(h, created.ProposalID, "stale")
			_, err := h.eng.ConfirmAction(proposalAuth("pat"), "pat", "", created.ProposalID)
			wantCode(t, err, flow.CodeConflict)
		})
	}
}

func TestProposalAuthorizationAndReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	flag := proposalFlag(h, proposalItem, flow.AskAnswer, "pat")
	first := proposeAnswer(h, "create", flag)
	second := proposeAnswer(h, "", flag)
	before := h.eng.LastSeq()
	for _, auth := range []context.Context{ctx(), flow.WithAuth(ctx(), "", "bot-id"), flow.WithAuth(ctx(), proposalIssuer, ""), flow.WithRunGrant(proposalAuth("bot"), flow.RunGrant{})} {
		_, err := h.eng.ProposeAction(auth, "bot", "create", answerRequest(flag))
		wantCode(t, err, flow.CodeForbidden)
		_, err = h.eng.ConfirmAction(auth, "pat", "", first.ProposalID)
		wantCode(t, err, flow.CodeForbidden)
		_, err = h.eng.DeclineAction(auth, "pat", "", first.ProposalID, "")
		wantCode(t, err, flow.CodeForbidden)
		_, err = h.eng.WithdrawAction(auth, "bot", "", first.ProposalID, "")
		wantCode(t, err, flow.CodeForbidden)
	}
	if replay := proposeAnswer(h, "create", flag); !replay.Duplicate || replay.ProposalID != first.ProposalID {
		t.Fatalf("wrong create replay: %+v", replay)
	}
	for _, auth := range []context.Context{flow.WithAuth(ctx(), "https://other.example.com", "bot-id"), proposalAuth("other")} {
		_, err := h.eng.ProposeAction(auth, "bot", "create", answerRequest(flag))
		wantCode(t, err, flow.CodeConflict)
	}
	_, err := h.eng.ResolveFlag(proposalAuth("bot"), "bot", "create", flag, "Direct")
	wantCode(t, err, flow.CodeConflict)
	wantEventTypes(t, h.ok(h.eng.TickRequest(ctx(), "create")))
	if h.eng.LastSeq() != before {
		t.Fatal("replay or refusal appended events")
	}
	legacy := h.ok(h.eng.RaiseFlag(ctx(), "bot", "legacy", proposalItem, flow.AskAnswer, "Other?", "pat"))
	_, err = h.eng.ProposeAction(proposalAuth("bot"), "bot", "legacy", answerRequest(flag))
	wantCode(t, err, flow.CodeConflict)
	if replay := h.ok(h.eng.ResolveFlag(ctx(), "bot", "legacy", flag, "Direct")); !replay.Duplicate || !reflect.DeepEqual(legacy.Events, replay.Events) {
		t.Fatalf("legacy replay changed: %+v", replay)
	}
	ops := []struct {
		name      string
		allowed   []string
		forbidden []string
		call      func(context.Context, string, string, string) (flow.Result, error)
	}{
		{"decline", []string{"pat", "operator"}, []string{"bot", "other"}, func(auth context.Context, actor, key, id string) (flow.Result, error) {
			return h.eng.DeclineAction(auth, actor, key, id, "Declined")
		}},
		{"withdraw", []string{"bot", "operator"}, []string{"pat", "other"}, func(auth context.Context, actor, key, id string) (flow.Result, error) {
			return h.eng.WithdrawAction(auth, actor, key, id, "Withdrawn")
		}},
		{"confirm", []string{"pat"}, []string{"bot", "operator", "other"}, h.eng.ConfirmAction},
	}
	for _, op := range ops {
		for _, actor := range op.allowed {
			id := proposeAnswer(h, "", flag).ProposalID
			for _, forbidden := range op.forbidden {
				_, err := op.call(proposalAuth(forbidden), forbidden, "", id)
				wantCode(t, err, flow.CodeForbidden)
			}
			key := op.name + "-" + actor
			result := h.ok(op.call(proposalAuth(actor), actor, key, id))
			before := h.eng.LastSeq()
			replay := h.ok(op.call(proposalAuth(actor), actor, key, id))
			if !replay.Duplicate || !reflect.DeepEqual(replay.Events, result.Events) {
				t.Fatalf("wrong %s replay: %+v", op.name, replay)
			}
			for _, other := range ops {
				if other.name != op.name {
					_, err := other.call(proposalAuth(actor), actor, key, id)
					want := flow.CodeConflict
					// Close authorization precedes request-ID replay checks.
					if other.name != "confirm" && !slices.Contains(other.allowed, actor) {
						want = flow.CodeForbidden
					}
					wantCode(t, err, want)
				}
			}
			_, err := op.call(proposalAuth(actor), actor, key, second.ProposalID)
			wantCode(t, err, flow.CodeConflict)
			_, err = op.call(flow.WithAuth(ctx(), "https://other.example.com", actor+"-id"), actor, key, id)
			wantCode(t, err, flow.CodeConflict)
			_, err = h.eng.ProposeAction(proposalAuth(actor), actor, key, answerRequest(flag))
			wantCode(t, err, flow.CodeConflict)
			_, err = op.call(proposalAuth(actor), actor, "", id)
			wantCode(t, err, flow.CodeConflict)
			if h.eng.LastSeq() != before {
				t.Fatalf("%s replays appended events", op.name)
			}
		}
	}
}

func TestProposalReplayPrecedesLegacyManagementChecks(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	flag := proposalFlag(h, proposalItem, flow.AskAnswer, "pat")
	proposeAnswer(h, "create", flag)
	legacy := h.ok(h.eng.CreateWorkstream(ctx(), "pat", "management", "team", flow.PartialLimits{}))
	before := h.eng.LastSeq()
	_, err := h.eng.CreateWorkstream(proposalAuth("bot"), "bot", "create", "team", flow.PartialLimits{})
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.CreateWorkstream(proposalAuth("bot"), "bot", "management", "team", flow.PartialLimits{})
	wantCode(t, err, flow.CodeForbidden)
	replay := h.ok(h.eng.CreateWorkstream(ctx(), "pat", "management", "team", flow.PartialLimits{}))
	if !replay.Duplicate || !reflect.DeepEqual(replay.Events, legacy.Events) {
		t.Fatalf("legacy management replay changed: %+v", replay)
	}
	wantEventTypes(t, flow.Result{Events: h.eng.EventsAfter(before, 0)})
}
