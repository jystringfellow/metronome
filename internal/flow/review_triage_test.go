package flow_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func triageView(h *harness, id string) flow.Slice {
	var out flow.Slice
	h.eng.View(func(s *flow.State) { out = s.SliceView(id) })
	return out
}

func assertTriageReplay(t *testing.T, h *harness, id string) {
	t.Helper()
	before := triageView(h, id)
	item := h.item(before.ItemID)
	usage := h.usage()
	flags := map[string]flow.Flag{}
	h.eng.View(func(s *flow.State) {
		for id, flag := range s.Flags {
			flags[id] = *flag
		}
	})
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		replayed := map[string]flow.Flag{}
		for id, flag := range s.Flags {
			replayed[id] = *flag
		}
		if !reflect.DeepEqual(flags, replayed) {
			t.Fatal("triage flags changed on replay")
		}
	})
	if !reflect.DeepEqual(before, triageView(h, id)) || !reflect.DeepEqual(item, h.item(before.ItemID)) || !reflect.DeepEqual(usage, h.usage()) {
		t.Fatal("triage state changed on replay")
	}
}

func TestStandingTriageReplyCompletion(t *testing.T) {
	for _, kind := range []string{"manual", "human"} {
		for _, outcome := range []string{"answered", "blank note", "explicit false", "unreported", "omitted report", "new head"} {
			t.Run(kind+"/"+outcome, func(t *testing.T) {
				h := newHarness(t, nil)
				h.backlog(1)
				h.approvedItem("I1", 2)
				sibling := h.claimAndApprove()
				id := h.claim("runner").SliceID
				h.toReview(id)
				sl := h.slice(id)
				if kind == "human" {
					h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, sl.PR.HeadSHA, "rev", "User", true))
				} else {
					h.ok(h.eng.PRApproved(ctx(), "github", "", id, sl.PR.HeadSHA, "rev"))
				}
				h.wantSlots(0, 1)
				siblingPR := h.slice(sibling).PR
				h.ok(h.eng.MergeReadiness(ctx(), "github", "", sibling, siblingPR.Repo, siblingPR.Number, siblingPR.HeadSHA, "https://example.com/sibling", true, ""))
				cycleStart := h.eng.LastSeq()
				h.ok(h.eng.MergeReadiness(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, "https://example.com/pr", true, ""))
				h.clock.advance(time.Minute)
				result := h.ok(h.eng.ReviewRework(ctx(), "github", "", id, sl.PR.HeadSHA, "triage", "", []flow.ReviewComment{{ID: "C1", Kind: "conversation", Text: "Why is this safe?"}}))
				if slices.ContainsFunc(result.Events, func(e flow.Event) bool { return e.Type == flow.EvApprovalWithdrawn }) {
					t.Fatal("triage withdrew approval")
				}
				if v := triageView(h, id); v.KeptApprovalHead != sl.PR.HeadSHA || v.MergeAsk != nil || v.ReworkReason != flow.ResumeReviewTriage {
					t.Fatal(v)
				}
				h.wantSlots(0, 1)
				_, updateErr := h.eng.BranchUpdateRequested(ctx(), "github", "", id, sl.PR.HeadSHA, "", 0)
				wantCode(t, updateErr, flow.CodeConflict)
				if triageView(h, sibling).MergeAsk == nil {
					t.Fatal("triage closed sibling merge ask")
				}
				assertTriageReplay(t, h, id)
				run := h.claim("runner")
				history := h.history(run.RunID)
				if history.ReviewTrigger != "triage" || history.ReworkReason != flow.ResumeReviewTriage {
					t.Fatal(history)
				}
				reply := flow.ReviewReply{Comment: "C1", Addressed: true, Note: "The caller validates it before use"}
				switch outcome {
				case "blank note":
					reply.Note = " "
				case "explicit false":
					reply.Addressed = false
					reply.Reason = "Needs a decision"
				}
				switch outcome {
				case "omitted report":
					h.ok(h.eng.Submit(ctx(), "runner", "", run.RunID, sl.Branch))
				case "unreported":
					h.ok(h.eng.Submit(ctx(), "runner", "", run.RunID, sl.Branch, []flow.ReviewReply{}))
				default:
					h.ok(h.eng.Submit(ctx(), "runner", "", run.RunID, sl.Branch, []flow.ReviewReply{reply}))
				}
				assertTriageReplay(t, h, id)
				head := sl.PR.HeadSHA
				if outcome == "new head" {
					head = "H2"
				}
				result = h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, head))
				withdrawn := slices.ContainsFunc(result.Events, func(e flow.Event) bool { return e.Type == flow.EvApprovalWithdrawn })
				if withdrawn != (outcome != "answered") {
					t.Fatalf("withdrawn=%v events=%+v", withdrawn, result.Events)
				}
				openedAt := slices.IndexFunc(result.Events, func(e flow.Event) bool { return e.Type == flow.EvPROpened })
				withdrawnAt := slices.IndexFunc(result.Events, func(e flow.Event) bool { return e.Type == flow.EvApprovalWithdrawn })
				if withdrawn {
					var payload struct {
						WithdrawnSHA string `json:"withdrawn_sha"`
					}
					if err := json.Unmarshal(result.Events[withdrawnAt].Data, &payload); err != nil || payload.WithdrawnSHA != sl.PR.HeadSHA || withdrawnAt <= openedAt {
						t.Fatalf("withdrawal must follow head recording and name kept head: %+v, %v", payload, err)
					}
					if triageView(h, sibling).MergeAsk != nil || h.usage().Release != 0 {
						t.Fatal("withdrawal kept sibling merge ask or Release slot")
					}
				}
				if pending := h.slice(id).PendingReplies; len(pending) != 1 || pending[0].Head != head {
					t.Fatal(pending)
				}
				assertTriageReplay(t, h, id)
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, true))
				h.ok(h.eng.ReviewRepliesPosted(ctx(), "github", "", flow.ReviewRepliesRequest{SliceID: id, RunID: run.RunID, Replied: []string{"C1"}, Posted: []string{"reply"}}))
				h.ok(h.eng.ReadyForReview(ctx(), "github", "", id))
				cycle := h.eng.EventsAfter(cycleStart, 0)
				if outcome == "answered" {
					if slices.ContainsFunc(cycle, func(e flow.Event) bool {
						return e.Type == flow.EvApprovalWithdrawn || e.Type == flow.EvReleaseSlotTaken || e.Type == flow.EvItemAwaitsRelease
					}) {
						t.Fatal("reply-only completion churned approval or Release", cycle)
					}
					if got := h.slice(id).PR; got.ApprovedBy != sl.PR.ApprovedBy || got.ApprovedKind != sl.PR.ApprovedKind {
						t.Fatal("approval identity or kind changed", got)
					}
				} else if slices.ContainsFunc(cycle, func(e flow.Event) bool { return e.Type == flow.EvPRApproved }) {
					t.Fatal("unsuccessful triage restored approval", cycle)
				}
				want := flow.SliceInReview
				if outcome == "answered" {
					want = flow.SliceApproved
					h.wantSlots(0, 1)
				} else {
					h.wantSlots(1, 0)
				}
				if got := h.slice(id); got.Status != want || (want == flow.SliceInReview && got.PR.ApprovedSHA != "") {
					t.Fatal(got)
				}
				assertTriageReplay(t, h, id)
			})
		}
	}
}

func TestHeldTriageFences(t *testing.T) {
	h, req := recordedHoldFixture(t)
	h.ok(h.eng.RecordReviewHold(ctx(), "github", req.RequestID(), req))
	sl := h.slice(req.SliceID)
	action := flow.ReviewReworkRequest{SliceID: sl.ID, HeadSHA: sl.PR.HeadSHA, Trigger: "triage", Comments: []flow.ReviewComment{{Kind: "thread", ID: "T1", Text: "Explain"}}, ReviewHoldGen: new(sl.ReviewHoldGen - 1)}
	_, err := h.eng.ReviewReworkFenced(ctx(), "github", "", action)
	wantCode(t, err, flow.CodeConflict)
	action.ReviewHoldGen = new(sl.ReviewHoldGen)
	h.ok(h.eng.ReviewReworkFenced(ctx(), "github", "", action))
	if h.slice(sl.ID).ReworkReason != flow.ResumeReviewTriage {
		t.Fatal(h.slice(sl.ID))
	}
	assertTriageReplay(t, h, sl.ID)
}

func TestStandingTriageWithdrawsOnFailureAndPark(t *testing.T) {
	for _, how := range []string{"checks", "park", "outside push", "new PR"} {
		t.Run(how, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			id := h.claimAndApprove()
			sl := h.slice(id)
			h.ok(h.eng.ReviewRework(ctx(), "github", "", id, sl.PR.HeadSHA, "triage", "", []flow.ReviewComment{{Kind: "conversation", ID: "C1", Text: "Explain"}}))
			seq := h.eng.LastSeq()
			switch how {
			case "checks":
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, sl.PR.HeadSHA, false))
			case "new PR":
				h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number+1, sl.PR.HeadSHA))
			case "outside push":
				h.ok(h.eng.ReworkFixed(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, "H2", "pat"))
			case "park":
				run := h.claim("runner")
				h.ok(h.eng.ReleaseRun(ctx(), "runner", "", run.RunID))
				h.clock.advance(48 * time.Hour)
				h.ok(h.eng.Tick(ctx()))
			}
			events := h.eng.EventsAfter(seq, 0)
			withdrawn := slices.IndexFunc(events, func(e flow.Event) bool { return e.Type == flow.EvApprovalWithdrawn })
			if withdrawn < 0 {
				t.Fatal("missing approval withdrawal")
			}
			follow := map[string]string{"checks": flow.EvChecksCompleted, "park": flow.EvSliceParked, "outside push": flow.EvReworkFixed}
			if event := follow[how]; event != "" && slices.IndexFunc(events, func(e flow.Event) bool { return e.Type == event }) <= withdrawn {
				t.Fatal("approval withdrawal must precede invalidating outcome", events)
			}
			if triageView(h, id).KeptApprovalHead != "" || h.usage().Release != 0 {
				t.Fatal(triageView(h, id), h.usage())
			}
			assertTriageReplay(t, h, id)
		})
	}
}

func TestTriageOwnerAskResolutionAndReplay(t *testing.T) {
	for _, threads := range []bool{false, true} {
		t.Run(map[bool]string{false: "conversation", true: "threads"}[threads], func(t *testing.T) {
			h := newHarness(t, func(c *flow.Config) { c.WorkstreamDefaults.Review.QuietSeconds = new(0) })
			h.backlog(1)
			h.approvedItem("I1", 1)
			id := h.claimAndApprove()
			sl := h.slice(id)
			req := flow.TriageAskRequest{SliceID: id, TriageAsk: flow.TriageAsk{Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, HasThreads: threads, CommentIDs: []string{"C1"}, LatestCommentID: "C1"}}
			h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", req))
			ask := triageView(h, id).TriageAsk
			if ask == nil {
				t.Fatal("no ask")
			}
			req.FlagID = ask.FlagID
			req.ExpectedLatestCommentID = ask.LatestCommentID
			result := h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", req))
			if len(result.Events) > 0 {
				t.Fatal("duplicate ask")
			}
			h.eng.View(func(s *flow.State) {
				if s.Flags[ask.FlagID].Owner != "pat" {
					t.Fatal(s.Flags[ask.FlagID])
				}
			})
			assertTriageReplay(t, h, id)
			_, err := h.eng.BranchUpdateRequested(ctx(), "github", "", id, sl.PR.HeadSHA, "", 0)
			wantCode(t, err, flow.CodeConflict)
			result, err = h.eng.ResolveFlag(ctx(), "pat", "", ask.FlagID, "Handled")
			if threads {
				wantCode(t, err, flow.CodeConflict)
				h.ok(h.eng.TriageAskCleared(ctx(), "github", "", flow.TriageAskRequest{SliceID: id, TriageAsk: *ask}))
			} else {
				h.ok(result, err)
				if !slices.Contains(h.slice(id).ReviewHandled, "C1") {
					t.Fatal("answer did not handle comment")
				}
			}
			assertTriageReplay(t, h, id)
		})
	}
}

func TestTriageAskRoutingAndAutomaticCleanup(t *testing.T) {
	for _, tier := range []string{"owner", "fallback", "workstream", "operator", "actor"} {
		t.Run(tier, func(t *testing.T) {
			h := newHarness(t, func(c *flow.Config) { c.WorkstreamDefaults.Review.QuietSeconds = new(0) })
			h.backlog(1)
			h.approvedItem("I1", 1)
			id := h.claimAndApprove()
			sl := h.slice(id)
			if tier != "owner" {
				if _, err := h.store.Append(ctx(), []flow.Event{{ID: "ownerless", Type: flow.EvItemOwnerChanged, Actor: "operator", At: h.clock.Now(), Data: json.RawMessage(`{"item_id":"I1","previous":"pat","owner":""}`)}}); err != nil {
					t.Fatal(err)
				}
				h.eng = h.reload()
			}
			switch tier {
			case "fallback":
				h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{FallbackApprovers: &[]string{"sam", "alex"}}))
			case "workstream":
				h.ok(h.eng.AddOwner(ctx(), "operator", "", "default", "team"))
			case "actor":
				h.cfg.Operators = nil
				h.eng = h.reload()
			}
			req := flow.TriageAskRequest{SliceID: id, TriageAsk: flow.TriageAsk{Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, CommentIDs: []string{"C1"}, LatestCommentID: "C1"}}
			result := h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", req))
			want := map[string]string{"owner": "pat", "fallback": "alex", "workstream": "team", "operator": "operator", "actor": "github"}[tier]
			ask := triageView(h, id).TriageAsk
			h.eng.View(func(s *flow.State) {
				if got := s.Flags[ask.FlagID].Owner; got != want {
					t.Fatalf("owner=%s want=%s", got, want)
				}
			})
			if (len(result.Notes) > 0) != (tier == "actor") {
				t.Fatal(result.Notes)
			}
			ask.CommentIDs[0] = "mutated"
			if h.slice(id).TriageAsk.CommentIDs[0] != "C1" {
				t.Fatal("aliased comment IDs")
			}
			assertTriageReplay(t, h, id)
			h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, "H2"))
			if !h.slice(id).TriageAsk.Closed {
				t.Fatal("head move kept obsolete triage ask")
			}
			assertTriageReplay(t, h, id)
		})
	}
}

func TestStandingTriageKeepsAwaitingRelease(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Limits.Release = 0 })
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claimAndApprove()
	sl := h.slice(id)
	if h.item("I1").Status != flow.ItemAwaitingRelease {
		t.Fatal(h.item("I1"))
	}
	h.ok(h.eng.ReviewRework(ctx(), "github", "", id, sl.PR.HeadSHA, "triage", "", []flow.ReviewComment{{Kind: "conversation", ID: "C1", Text: "Explain"}}))
	run := h.claim("runner")
	h.ok(h.eng.Submit(ctx(), "runner", "", run.RunID, sl.Branch, []flow.ReviewReply{{Comment: "C1", Addressed: true, Note: "The caller checks this"}}))
	h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, sl.PR.HeadSHA, true))
	h.ok(h.eng.ReviewRepliesPosted(ctx(), "github", "", flow.ReviewRepliesRequest{SliceID: id, RunID: run.RunID, Replied: []string{"C1"}, Posted: []string{"reply"}}))
	out := h.ok(h.eng.ReadyForReview(ctx(), "github", "", id))
	if h.item("I1").Status != flow.ItemAwaitingRelease || h.slice(id).Status != flow.SliceApproved || !h.slice(id).HoldsReview {
		t.Fatal(h.item("I1"), h.slice(id))
	}
	if slices.ContainsFunc(out.Events, func(e flow.Event) bool {
		return e.Type == flow.EvItemAwaitsRelease || e.Type == flow.EvReleaseSlotTaken
	}) {
		t.Fatal(out.Events)
	}
	assertTriageReplay(t, h, id)
}

func TestTriageOwnerAskDurabilityAndObservationFence(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.WorkstreamDefaults.Review.QuietSeconds = new(0) })
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claimAndApprove()
	sl := h.slice(id)
	req := flow.TriageAskRequest{SliceID: id, ExpectedVersion: new(sl.Version), TriageAsk: flow.TriageAsk{Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, CommentIDs: []string{"C1"}, LatestCommentID: "C1"}}
	h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", req))
	ask := h.slice(id).TriageAsk
	staleClear := flow.TriageAskRequest{SliceID: id, ExpectedVersion: req.ExpectedVersion, TriageAsk: *ask}
	_, err := h.eng.TriageAskCleared(ctx(), "github", "", staleClear)
	wantCode(t, err, flow.CodeConflict)
	req.FlagID, req.ExpectedLatestCommentID, req.HasThreads = ask.FlagID, "C1", true
	_, err = h.eng.TriageAskNeeded(ctx(), "github", "", req)
	wantCode(t, err, flow.CodeConflict)
	req.ExpectedVersion = new(h.slice(id).Version)
	h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", req))
	h.clock.advance(72 * time.Hour)
	h.ok(h.eng.Tick(ctx()))
	h.eng.View(func(s *flow.State) {
		if f := s.Flags[ask.FlagID]; f.Closed || !f.TimeoutAt.IsZero() {
			t.Fatal(f)
		}
	})
	_, err = h.eng.ResolveFlag(ctx(), "pat", "", ask.FlagID, "Done")
	wantCode(t, err, flow.CodeConflict)
	assertTriageReplay(t, h, id)
}

func TestStandingTriageAdmissionWithdrawsForNewFeedback(t *testing.T) {
	for _, feedback := range []string{"change request", "command"} {
		t.Run(feedback, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			id := h.claimAndApprove()
			sl := h.slice(id)
			h.clock.advance(time.Minute)
			h.ok(h.eng.ReviewRework(ctx(), "github", "", id, sl.PR.HeadSHA, "triage", "", []flow.ReviewComment{{ID: "C1", Kind: "conversation", Text: "Explain"}}))
			run := h.claim("runner")
			h.ok(h.eng.Submit(ctx(), "runner", "", run.RunID, sl.Branch, []flow.ReviewReply{{Comment: "C1", Addressed: true, Note: "The caller validates this"}}))
			h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA))
			h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, sl.PR.HeadSHA, true))
			h.ok(h.eng.ReviewRepliesPosted(ctx(), "github", "", flow.ReviewRepliesRequest{SliceID: id, RunID: run.RunID, Replied: []string{"C1"}, Posted: []string{"reply"}}))
			if feedback == "command" {
				h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number))
				h.clock.advance(time.Minute)
				h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", id, flow.RecordedCommand{Repo: sl.PR.Repo, Number: sl.PR.Number, HistoryCommand: flow.HistoryCommand{Kind: "conversation", CommandID: "C2", EntryID: "C2", Author: "rev", CreatedAt: h.clock.Now(), Text: "Fix the new edge case"}}))
			}
			result := h.ok(h.eng.ReadyForReviewFenced(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, nil, feedback == "change request"))
			wantEventTypes(t, result, flow.EvApprovalWithdrawn, flow.EvPRReadyForReview)
			if got := triageView(h, id); got.Status != flow.SliceInReview || got.KeptApprovalHead != "" || got.PR.ApprovedSHA != "" || h.item("I1").HoldsRelease {
				t.Fatal(got, h.item("I1"))
			}
			assertTriageReplay(t, h, id)
		})
	}
}

func TestTriageSinceClearsAtEveryReworkBoundary(t *testing.T) {
	for _, event := range []string{flow.EvPRChangesRequested, flow.EvPRReworkRequested, flow.EvReworkFixed, flow.EvReworkCleared, flow.EvChecksCompleted, flow.EvReviewReworkRequested} {
		t.Run(event, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			id := h.claimAndApprove()
			sl := h.slice(id)
			h.clock.advance(time.Minute)
			h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, "H2"))
			if h.slice(id).PR.TriageSince.IsZero() {
				t.Fatal("fixture has no preserved floor")
			}
			data := json.RawMessage(`{"slice_id":"I1.1","head_sha":"H2","reason":"conflicts_with_base","by":"rev","trigger":"triage","success":false,"comments":[{"kind":"conversation","id":"C1","text":"Explain"}]}`)
			if _, err := h.store.Append(ctx(), []flow.Event{{ID: "rework-boundary", Type: event, Actor: "github", At: h.clock.Now(), Data: data}}); err != nil {
				t.Fatal(err)
			}
			h.eng = h.reload()
			if !h.slice(id).PR.TriageSince.IsZero() {
				t.Fatal("rework retained stale feedback floor", h.slice(id).PR)
			}
			h.clock.advance(time.Minute)
			h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, "H3"))
			if !h.slice(id).PR.TriageSince.IsZero() {
				t.Fatal("old floor leaked onto H3", h.slice(id).PR)
			}
			assertTriageReplay(t, h, id)
		})
	}
}

func TestTriageWithdrawalTimestampOnlyFencesItsHead(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claimAndApprove()
	sl := h.slice(id)
	h.ok(h.eng.ReviewRework(ctx(), "github", "", id, sl.PR.HeadSHA, "triage", "", []flow.ReviewComment{{ID: "C1", Kind: "conversation", Text: "Explain"}}))
	run := h.claim("runner")
	h.ok(h.eng.Submit(ctx(), "runner", "", run.RunID, sl.Branch))
	h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA))
	withdrawn := h.slice(id).PR.ApprovalWithdrawnAt
	if withdrawn.IsZero() {
		t.Fatal("no freshness fence")
	}
	h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA))
	if !h.slice(id).PR.ApprovalWithdrawnAt.Equal(withdrawn) {
		t.Fatal("same-head fence lost")
	}
	h.clock.advance(time.Minute)
	h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, "H2"))
	if !h.slice(id).PR.ApprovalWithdrawnAt.IsZero() {
		t.Fatal("old head freshness fence leaked")
	}
	assertTriageReplay(t, h, id)
}

func TestTriageAskHistoryKeepsOnlyAnsweredDecisions(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.WorkstreamDefaults.Review.QuietSeconds = new(0) })
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claimAndApprove()
	sl := h.slice(id)
	ask := func(comment string) *flow.TriageAsk {
		h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", flow.TriageAskRequest{SliceID: id, TriageAsk: flow.TriageAsk{Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, CommentIDs: []string{comment}, LatestCommentID: comment}}))
		return triageView(h, id).TriageAsk
	}
	automatic := ask("C1")
	h.ok(h.eng.TriageAskCleared(ctx(), "github", "", flow.TriageAskRequest{SliceID: id, TriageAsk: *automatic}))
	answered := ask("C2")
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", answered.FlagID, "Explained the behavior"))
	h.ok(h.eng.ReviewRework(ctx(), "github", "", id, sl.PR.HeadSHA, "triage", "", []flow.ReviewComment{{ID: "C3", Kind: "conversation", Text: "Explain"}}))
	run := h.claim("runner")
	history := h.history(run.RunID)
	if len(history.Asks) != 1 || history.Asks[0].ID != answered.FlagID || history.Asks[0].Answer != "Explained the behavior" {
		t.Fatal(history.Asks)
	}
	assertTriageReplay(t, h, id)
	if !reflect.DeepEqual(history, h.history(run.RunID)) {
		t.Fatal("history changed on replay")
	}
}

func TestLegacyTriageFieldsAbsentAndApprovalRecoveryReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	id := h.claim("runner").SliceID
	h.toReview(id)
	events, err := h.store.Load(ctx())
	if err != nil {
		t.Fatal(err)
	}
	raw := `[
 {"id":"legacy-approved","type":"pr_approved","at":"2026-11-26T09:01:00Z","actor":"github","data":{"slice_id":"I1.1","head_sha":"sha-I1.1","by":"rev","keeps_review":false}},
 {"id":"legacy-red","type":"checks_completed","at":"2026-11-26T09:02:00Z","actor":"github","data":{"slice_id":"I1.1","head_sha":"sha-I1.1","success":false}},
 {"id":"legacy-withdrawn","type":"approval_withdrawn","at":"2026-11-26T09:02:00Z","actor":"github","data":{"slice_id":"I1.1","withdrawn_sha":"sha-I1.1","head_sha":"sha-I1.1"}},
 {"id":"legacy-rework","type":"pr_rework_requested","at":"2026-11-26T09:02:00Z","actor":"github","data":{"slice_id":"I1.1","head_sha":"sha-I1.1","reason":"checks_failed_after_approval"}}
 ]`
	var legacy []flow.Event
	if err := json.Unmarshal([]byte(raw), &legacy); err != nil {
		t.Fatal(err)
	}
	events = append(events, legacy...)
	encoded, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"approved_at"`, `"triage_since"`, `"approval_withdrawn_at"`, `"triage_ask"`, `"standing"`} {
		if strings.Contains(string(encoded), field) {
			t.Fatal("fixture contains a new field", field)
		}
	}
	if err := json.Unmarshal(encoded, &events); err != nil {
		t.Fatal(err)
	}
	h.store = store.NewMemory()
	if _, err := h.store.Append(ctx(), events); err != nil {
		t.Fatal(err)
	}
	h.clock.advance(10 * time.Minute)
	h.eng = h.reload()
	sl := triageView(h, id)
	if sl.Status != flow.SliceQueued || sl.ReworkEvent != "legacy-rework" || sl.KeptApprovalHead != "" || sl.TriageAsk != nil || !sl.PR.TriageSince.IsZero() || !sl.PR.ApprovalWithdrawnAt.IsZero() {
		t.Fatal(sl)
	}
	assertTriageReplay(t, h, id)
	h.ok(h.eng.ReworkFixedWith(ctx(), "github", "", id, "acme/app", 10, "sha-I1.1", "", "legacy-rework"))
	if sl := triageView(h, id); sl.Status != flow.SliceApproved || sl.PR.ApprovedBy != "rev" || !sl.PR.ChecksGreen || sl.KeptApprovalHead != "" {
		t.Fatal(sl)
	}
	assertTriageReplay(t, h, id)
}

func TestTriageAskSupersedesReplyAsk(t *testing.T) {
	h, hold, reply := replyAskFixture(t)
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{QuietSeconds: new(0)}))
	sl := h.slice(hold.SliceID)
	req := flow.TriageAskRequest{SliceID: sl.ID, ReviewHoldGen: new(sl.ReviewHoldGen), TriageAsk: flow.TriageAsk{Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, HasThreads: true, CommentIDs: []string{"T1", "C1"}, LatestCommentID: "C1"}}
	out := h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", req))
	assertReplyClosed(t, out, reply.ID, "review triage owns these comments")
	hold.Gen = h.slice(sl.ID).ReviewHoldGen
	h.ok(h.eng.HoldAskNeeded(ctx(), "github", "", flow.HoldAskRequest{ReviewHoldTarget: hold.ReviewHoldTarget, AfterAskID: reply.ID}))
	if got := triageView(h, sl.ID); len(got.ReplyAsks) != 0 || got.TriageAsk == nil || got.TriageAsk.Closed {
		t.Fatal("duplicate reply ask during triage", got)
	}
	ask := triageView(h, sl.ID).TriageAsk
	_, err := h.eng.ResolveFlag(ctx(), "pat", "", ask.FlagID, "Handled")
	wantCode(t, err, flow.CodeConflict)
	req.FlagID, req.ExpectedLatestCommentID = ask.FlagID, ask.LatestCommentID
	req.HasThreads, req.CommentIDs = false, []string{"C1"}
	h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", req))
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", ask.FlagID, "Explained on the PR"))
	if got := h.slice(sl.ID); !slices.Contains(got.ReviewHandled, "C1") || slices.Contains(got.ReviewHandled, "T1") {
		t.Fatal("answer handled IDs outside current observation", got.ReviewHandled)
	}
	assertTriageReplay(t, h, sl.ID)
}

func TestTriageAskClosesOnStatusChange(t *testing.T) {
	for _, transition := range []string{"review entry", "triage", "changes requested", "merge rework", "merged", "approval withdrawn", "checks failed", "dropped"} {
		t.Run(transition, func(t *testing.T) {
			h, hold := recordedHoldFixture(t)
			h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{QuietSeconds: new(0)}))
			h.ok(h.eng.RecordReviewHold(ctx(), "github", "", hold))
			sl := h.slice(hold.SliceID)
			if transition == "changes requested" || transition == "approval withdrawn" {
				h.ok(h.eng.ReadyForReview(ctx(), "operator", "", sl.ID))
				h.ok(h.eng.PRApproved(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "rev"))
				sl = h.slice(sl.ID)
			}
			h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", flow.TriageAskRequest{SliceID: sl.ID, ReviewHoldGen: new(sl.ReviewHoldGen), TriageAsk: flow.TriageAsk{Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, HasThreads: true, CommentIDs: []string{"T1"}, LatestCommentID: "T1"}}))
			seq := h.eng.LastSeq()
			switch transition {
			case "review entry":
				h.ok(h.eng.ReadyForReview(ctx(), "operator", "", sl.ID))
			case "triage":
				h.ok(h.eng.ReviewReworkFenced(ctx(), "github", "", flow.ReviewReworkRequest{SliceID: sl.ID, HeadSHA: sl.PR.HeadSHA, Trigger: "triage", ReviewHoldGen: new(sl.ReviewHoldGen), Comments: []flow.ReviewComment{{ID: "T1", Kind: "thread", Text: "Explain"}}}))
			case "checks failed":
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, false))
			case "dropped":
				h.ok(h.eng.DropSlice(ctx(), "operator", "", sl.ID, "No longer needed"))
			case "approval withdrawn":
				sl = h.slice(sl.ID)
				h.ok(h.eng.PRApprovalWithdrawn(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, sl.Version, new("REVIEW_REQUIRED")))
			case "changes requested":
				h.ok(h.eng.PRChangesRequested(ctx(), "github", "", sl.ID, "rev"))
			case "merge rework":
				h.ok(h.eng.PRRework(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
			case "merged":
				h.ok(h.eng.PRMerged(ctx(), "github", "", sl.ID, "pat"))
			}
			ask := h.slice(sl.ID).TriageAsk
			if ask == nil || !ask.Closed || slices.Contains(h.slice(sl.ID).ReviewHandled, "T1") {
				t.Fatal("obsolete ask survived or auto-close handled feedback", ask)
			}
			events := h.eng.EventsAfter(seq, 0)
			if !slices.ContainsFunc(events, func(e flow.Event) bool { return e.Type == flow.EvTriageAskCleared }) {
				t.Fatal("missing durable cleanup event", events)
			}
			h.eng.View(func(s *flow.State) {
				if !s.Flags[ask.FlagID].Closed {
					t.Fatal("tracked flag remains open")
				}
			})
			assertTriageReplay(t, h, sl.ID)
		})
	}
}

func TestStandingTriageRespectsReviewDecision(t *testing.T) {
	for _, kind := range []string{"manual", "human"} {
		for _, decision := range []string{"", "APPROVED", "REVIEW_REQUIRED", "CHANGES_REQUESTED", "UNKNOWN"} {
			t.Run(kind+"/"+decision, func(t *testing.T) {
				h := newHarness(t, nil)
				h.backlog(1)
				h.approvedItem("I1", 1)
				id := h.claim("runner").SliceID
				h.toReview(id)
				sl := h.slice(id)
				if kind == "human" {
					h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, sl.PR.HeadSHA, "rev", "User", true))
				} else {
					h.ok(h.eng.PRApproved(ctx(), "github", "", id, sl.PR.HeadSHA, "rev"))
				}
				h.clock.advance(time.Minute)
				h.ok(h.eng.ReviewRework(ctx(), "github", "", id, sl.PR.HeadSHA, "triage", "", []flow.ReviewComment{{ID: "C1", Kind: "conversation", Text: "Explain"}}))
				run := h.claim("runner")
				h.ok(h.eng.Submit(ctx(), "runner", "", run.RunID, sl.Branch, []flow.ReviewReply{{Comment: "C1", Addressed: true, Note: "The caller validates this"}}))
				h.ok(h.eng.PROpened(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA))
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, sl.PR.HeadSHA, true))
				h.ok(h.eng.ReviewRepliesPosted(ctx(), "github", "", flow.ReviewRepliesRequest{SliceID: id, RunID: run.RunID, Replied: []string{"C1"}, Posted: []string{"reply"}}))
				result := h.ok(h.eng.ReadyForReviewWithDecision(ctx(), "github", "", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, nil, &decision))
				approved := decision == "" || decision == "APPROVED"
				if approved {
					wantEventTypes(t, result, flow.EvPRReadyForReview, flow.EvPRApproved)
				} else {
					wantEventTypes(t, result, flow.EvApprovalWithdrawn, flow.EvPRReadyForReview)
				}
				got := triageView(h, id)
				if (got.Status == flow.SliceApproved) != approved || h.item("I1").HoldsRelease != approved || (!approved && (got.Status != flow.SliceInReview || got.PR.ApprovedSHA != "" || got.PR.ApprovalWithdrawnAt.IsZero())) {
					t.Fatal(got, h.item("I1"))
				}
				assertTriageReplay(t, h, id)
			})
		}
	}
}
