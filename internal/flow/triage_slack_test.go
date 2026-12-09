package flow_test

import (
	"slices"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func slackTriageHarness(t *testing.T, threads bool) (*harness, flow.SlackAsk) {
	t.Helper()
	h := newHarness(t, func(c *flow.Config) {
		c.Operators = []string{"operator", "pat"}
		c.WorkstreamDefaults.Review.QuietSeconds = new(0)
	})
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	id := h.claimAndApprove()
	pr := h.slice(id).PR
	h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", flow.TriageAskRequest{SliceID: id, TriageAsk: flow.TriageAsk{Repo: pr.Repo, Number: pr.Number, HeadSHA: pr.HeadSHA, HasThreads: threads, CommentIDs: []string{"C1"}, LatestCommentID: "C1"}}))
	flag := h.slice(id).TriageAsk.FlagID
	for _, view := range h.eng.SlackAsks() {
		if view.FlagID == flag {
			return h, view
		}
	}
	t.Fatal("triage ask missing from Slack")
	return nil, flow.SlackAsk{}
}

func deliverTriageAnswer(h *harness, view flow.SlackAsk) flow.SlackAskMessage {
	h.t.Helper()
	if view.Action != "answer" {
		h.t.Fatal("conversation triage lacks answer button", view)
	}
	m := flow.SlackAskMessage{SlackAskSpan: view.SlackAskSpan, Op: flow.SlackAskPost, Action: "answer", Recipient: askPrincipal.User, SlackAskCoordinates: flow.SlackAskCoordinates{Team: askPrincipal.Team, Channel: askPrincipal.Channel, TS: askPrincipal.TS}}
	h.ok(h.eng.RecordSlackAskMessage(ctx(), m))
	return m
}

func TestSlackTriageThreadsRefuseAndDisableAnswers(t *testing.T) {
	_, view := slackTriageHarness(t, true)
	if view.Action != "" {
		t.Fatal("thread-backed ask offered answer button", view)
	}
	for _, choice := range []bool{false, true} {
		t.Run(map[bool]string{false: "answer", true: "choice"}[choice], func(t *testing.T) {
			h, view := slackTriageHarness(t, false)
			m := deliverTriageAnswer(h, view)
			ask := *h.slice(view.SliceID).TriageAsk
			prior := ask.LatestCommentID
			ask.HasThreads, ask.LatestCommentID, ask.CommentIDs = true, "T1", []string{"C1", "T1"}
			h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", flow.TriageAskRequest{SliceID: view.SliceID, TriageAsk: ask, ExpectedLatestCommentID: prior}))
			before := h.eng.LastSeq()
			disabled := false
			for _, update := range h.eng.SlackAsks() {
				if update.FlagID == m.FlagID && update.Op == flow.SlackAskDisable {
					disabled = true
				}
			}
			if !disabled {
				t.Fatal("previously delivered answer button was not disabled")
			}
			_, err := h.eng.CanAnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal)
			wantCode(t, err, flow.CodeConflict)
			if choice {
				_, err = h.eng.AnswerSlackAskChoice(ctx(), m.Person, m.FlagID, m.OwnedSeq, "", "Handled", askPrincipal)
			} else {
				_, err = h.eng.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, "Handled", askPrincipal)
			}
			wantCode(t, err, flow.CodeConflict)
			h.eng.View(func(s *flow.State) {
				if s.Flags[m.FlagID].Closed || s.Slices[view.SliceID].TriageAsk.Closed {
					t.Fatal("refused answer mutated triage state")
				}
			})
			if h.eng.LastSeq() != before {
				t.Fatal("refused answer appended events")
			}
			assertTriageReplay(t, h, view.SliceID)
		})
	}
}

func TestSlackTriageConversationAnswerAndReplay(t *testing.T) {
	h, view := slackTriageHarness(t, false)
	m := deliverTriageAnswer(h, view)
	before := h.slice(view.SliceID).Version
	result := h.ok(h.eng.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, "Explained the behavior", askPrincipal))
	wantEventTypes(t, result, flow.EvFlagResolved, flow.EvTriageAskCleared)
	sl := h.slice(view.SliceID)
	if !sl.TriageAsk.Closed || !slices.Contains(sl.ReviewHandled, "C1") || sl.Version != before+1 {
		t.Fatal("Slack answer did not handle triage", sl)
	}
	seq := h.eng.LastSeq()
	for _, eng := range []*flow.Engine{h.eng, h.reload()} {
		replay := h.ok(eng.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, "Explained the behavior", askPrincipal))
		if !replay.Duplicate || eng.LastSeq() != seq {
			t.Fatal("Slack retry appended events")
		}
		_, err := eng.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, "Different", askPrincipal)
		wantCode(t, err, flow.CodeConflict)
	}
	assertTriageReplay(t, h, view.SliceID)
}

func TestSlackTriageStaleTargetsRefuseWithoutTick(t *testing.T) {
	for _, change := range []string{"head", "repo", "number", "status"} {
		t.Run(change, func(t *testing.T) {
			h, view := slackTriageHarness(t, false)
			m := deliverTriageAnswer(h, view)
			h.eng.View(func(s *flow.State) {
				sl := s.Slices[view.SliceID]
				switch change {
				case "head":
					sl.PR.HeadSHA = "H2"
				case "repo":
					sl.PR.Repo = "acme/other"
				case "number":
					sl.PR.Number++
				case "status":
					sl.Status = flow.SliceQueued
				}
			})
			before := h.eng.LastSeq()
			_, err := h.eng.CanAnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal)
			wantCode(t, err, flow.CodeConflict)
			_, err = h.eng.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, "Handled", askPrincipal)
			wantCode(t, err, flow.CodeConflict)
			if h.eng.LastSeq() != before || h.slice(view.SliceID).TriageAsk.Closed {
				t.Fatal("Slack refusal ran housekeeping")
			}
			h.ok(h.eng.Tick(ctx()))
			if !h.slice(view.SliceID).TriageAsk.Closed {
				t.Fatal("tick failed to close stale ask")
			}
		})
	}
}

func TestVetoAutoMergeImmediatelyClosesTriageAsk(t *testing.T) {
	h, id := autoHoldHarness(t)
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{QuietSeconds: new(0)}))
	pr := h.slice(id).PR
	h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", flow.TriageAskRequest{SliceID: id, TriageAsk: flow.TriageAsk{Repo: pr.Repo, Number: pr.Number, HeadSHA: pr.HeadSHA, CommentIDs: []string{"C1"}, LatestCommentID: "C1"}}))
	flag := h.slice(id).TriageAsk.FlagID
	result := h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "", id, "Please revise"))
	if !slices.ContainsFunc(result.Events, func(ev flow.Event) bool { return ev.Type == flow.EvTriageAskCleared }) {
		t.Fatal("veto did not immediately clear triage")
	}
	h.eng.View(func(s *flow.State) {
		sl := s.Slices[id]
		if sl.Status != flow.SliceQueued || !sl.TriageAsk.Closed || !s.Flags[flag].Closed || slices.Contains(sl.ReviewHandled, "C1") {
			t.Fatal("veto left stale triage state", sl)
		}
	})
	assertTriageReplay(t, h, id)
}
