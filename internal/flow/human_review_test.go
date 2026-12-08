package flow_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func reviewAskHarness(t *testing.T) (*harness, flow.HumanReviewRaise) {
	t.Helper()
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claim("runner").SliceID
	h.toReview(id)
	reviewers := []string{"ai"}
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "review-settings", "default", flow.PartialReviewSettings{RequiredAIReviewers: &reviewers}))
	return h, flow.HumanReviewRaise{SliceID: id, Repo: "acme/app", Number: 10, HeadSHA: "sha-" + id, Reviewers: reviewers,
		URL: "https://example.com/acme/app/pull/10"}
}

func (h *harness) raiseReview(req flow.HumanReviewRaise) flow.Result {
	h.t.Helper()
	key := flow.HumanReviewRaiseID(req.SliceID, req.Repo, req.Number, req.HeadSHA, req.Reviewers, req.AfterAskID)
	return h.ok(h.eng.HumanReviewNeeded(ctx(), "github", key, req))
}

func assertReviewAskInvariant(t *testing.T, engine *flow.Engine, req flow.HumanReviewRaise) {
	t.Helper()
	engine.View(func(s *flow.State) {
		for _, flag := range s.Flags {
			if flag.Closed || flag.Ask != flow.AskReview {
				continue
			}
			sl := s.SliceView(flag.Subject.ID)
			if sl.ID != req.SliceID || sl.Status != flow.SliceInReview || sl.PR == nil || sl.PR.Repo != req.Repo ||
				sl.PR.Number != req.Number || sl.PR.HeadSHA != req.HeadSHA || sl.ReviewAskHead != req.HeadSHA {
				t.Fatal(flag, sl, req)
			}
		}
	})
}

func TestHumanReviewAskLifecycle(t *testing.T) {
	for _, test := range []struct {
		name    string
		command func(*harness, flow.HumanReviewRaise) (flow.Result, error)
	}{
		{"new head", func(h *harness, req flow.HumanReviewRaise) (flow.Result, error) {
			return h.eng.PROpened(ctx(), "github", "new-head", req.SliceID, req.Repo, req.Number, "new-head")
		}},
		{"replacement PR", func(h *harness, req flow.HumanReviewRaise) (flow.Result, error) {
			return h.eng.PROpened(ctx(), "github", "replacement", req.SliceID, req.Repo, req.Number+1, req.HeadSHA)
		}},
		{"same PR", func(h *harness, req flow.HumanReviewRaise) (flow.Result, error) {
			return h.eng.PROpened(ctx(), "github", "same-pr", req.SliceID, req.Repo, req.Number, req.HeadSHA)
		}},
		{"failed checks", func(h *harness, req flow.HumanReviewRaise) (flow.Result, error) {
			return h.eng.ChecksCompleted(ctx(), "github", "failed", req.SliceID, req.HeadSHA, false)
		}},
		{"approval", func(h *harness, req flow.HumanReviewRaise) (flow.Result, error) {
			return h.eng.PRApproved(ctx(), "github", "approved", req.SliceID, req.HeadSHA, "person")
		}},
		{"changes requested", func(h *harness, req flow.HumanReviewRaise) (flow.Result, error) {
			return h.eng.PRChangesRequested(ctx(), "github", "changes", req.SliceID, "person")
		}},
		{"review rework", func(h *harness, req flow.HumanReviewRaise) (flow.Result, error) {
			return h.eng.ReviewRework(ctx(), "github", "review-rework", req.SliceID, req.HeadSHA, "command", "person", []flow.ReviewComment{{Kind: "thread", ID: "comment"}})
		}},
		{"PR rework", func(h *harness, req flow.HumanReviewRaise) (flow.Result, error) {
			return h.eng.PRRework(ctx(), "github", "pr-rework", req.SliceID, req.HeadSHA, flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{})
		}},
		{"merged", func(h *harness, req flow.HumanReviewRaise) (flow.Result, error) {
			return h.eng.PRMerged(ctx(), "github", "merged", req.SliceID, "person")
		}},
		{"changed reviewers", func(h *harness, _ flow.HumanReviewRaise) (flow.Result, error) {
			return h.eng.SetReviewSettings(ctx(), "operator", "changed-reviewers", "default", flow.PartialReviewSettings{RequiredAIReviewers: &[]string{"other"}})
		}},
		{"changed fallbacks", func(h *harness, _ flow.HumanReviewRaise) (flow.Result, error) {
			return h.eng.SetReviewSettings(ctx(), "operator", "changed-fallbacks", "default", flow.PartialReviewSettings{FallbackApprovers: &[]string{"lee"}})
		}},
		{"park", func(h *harness, req flow.HumanReviewRaise) (flow.Result, error) {
			h.eng.View(func(s *flow.State) {
				sl := s.Slices[req.SliceID]
				sl.Status, sl.StalledAt = flow.SliceStalled, h.clock.now
			})
			h.clock.advance(h.cfg.StallTimeout)
			return h.eng.TickRequest(ctx(), "park")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, req := reviewAskHarness(t)
			h.eng.View(func(s *flow.State) { s.Slices[req.SliceID].Approvers = []string{"person"} })
			h.raiseReview(req)
			assertReviewAskInvariant(t, h.eng, req)
			ask := h.inbox("pat")[0]
			var span flow.SlackAskSpan
			for _, view := range h.eng.SlackAsks() {
				if view.FlagID == ask.ID {
					span = view.SlackAskSpan
				}
			}
			h.ok(h.eng.RecordSlackAskMessage(ctx(), flow.SlackAskMessage{SlackAskSpan: span, Op: flow.SlackAskPost, SlackAskCoordinates: flow.SlackAskCoordinates{Team: "T1", Channel: "D1", TS: "1.1"}}))
			result := h.ok(test.command(h, req))
			var closed bool
			for _, event := range result.Events {
				if event.Type != flow.EvFlagResolved {
					continue
				}
				var data struct {
					ID         string `json:"flag_id"`
					Answer     string `json:"answer"`
					Resolution string `json:"resolution"`
				}
				if err := json.Unmarshal(event.Data, &data); err != nil || data.ID != ask.ID || data.Answer == "" || data.Resolution != "closed_without_answer" {
					t.Fatal(data, err)
				}
				closed = true
			}
			if !closed || len(h.inbox("pat")) != 0 {
				t.Fatal(result)
			}
			view, ok := h.eng.SlackAsk(span)
			want := "Closed without answer"
			switch test.name {
			case "approval", "changes requested", "review rework":
				want = "Closed: review submitted"
			case "merged":
				want = "Closed: PR merged"
			}
			if !ok || view.Op != flow.SlackAskClose || view.Resolution != want || (want != "Closed without answer" && view.Resolver != "") || view.ItemID != "I1" || view.SliceID != req.SliceID || view.Question == "" {
				t.Fatalf("unexpected Slack close: %+v", view)
			}
			assertReviewAskInvariant(t, h.eng, req)
		})
	}
}

func TestHumanReviewAskInheritedSettings(t *testing.T) {
	for _, test := range []struct {
		name      string
		defaults  []string
		wantClose bool
	}{
		{name: "different effective reviewers", defaults: []string{"other"}, wantClose: true},
		{name: "same effective reviewers", defaults: []string{"ai"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, req := reviewAskHarness(t)
			h.cfg.WorkstreamDefaults.Review.RequiredAIReviewers = &test.defaults
			h.eng = h.reload()
			h.raiseReview(req)
			askID := h.inbox("pat")[0].ID
			assertOpen := func() {
				t.Helper()
				if inbox := h.inbox("pat"); len(inbox) != 1 || inbox[0].ID != askID {
					t.Fatalf("expected review ask %s to remain open, got %v", askID, inbox)
				}
			}
			partial := flow.PartialReviewSettings{RequiredAIReviewers: &req.Reviewers}
			result := h.ok(h.eng.SetReviewSettings(ctx(), "operator", "same-reviewers", "default", partial))
			wantEventTypes(t, result)
			assertOpen()

			result = h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "inherit-reviewers", "default", []string{"review.required_ai_reviewers"}))
			if test.wantClose {
				wantEventTypes(t, result, flow.EvWorkstreamSettingsInherited, flow.EvFlagResolved)
				var closed struct {
					ID         string `json:"flag_id"`
					Answer     string `json:"answer"`
					Resolution string `json:"resolution"`
				}
				if err := json.Unmarshal(result.Events[1].Data, &closed); err != nil || closed.ID != askID ||
					closed.Answer != "review settings changed" || closed.Resolution != "closed_without_answer" {
					t.Fatalf("unexpected review ask resolution: %+v (%v)", closed, err)
				}
				if inbox := h.inbox("pat"); len(inbox) != 0 {
					t.Fatalf("expected review ask to close, got %v", inbox)
				}
				return
			}
			wantEventTypes(t, result, flow.EvWorkstreamSettingsInherited)
			assertOpen()
			result = h.ok(h.eng.SetReviewSettings(ctx(), "operator", "pin-reviewers", "default", partial))
			wantEventTypes(t, result, flow.EvWorkstreamReviewSet)
			assertOpen()
		})
	}
}

func TestHumanReviewAskOwnerTimeoutAndHistory(t *testing.T) {
	h, req := reviewAskHarness(t)
	result := h.raiseReview(req)
	wantEventTypes(t, result, flow.EvFlagRaised)
	ask := h.inbox("pat")[0]
	if !strings.Contains(ask.Question, "Review acme/app#10 on GitHub: "+req.URL) || !ask.TimeoutAt.IsZero() {
		t.Fatal(ask)
	}
	_, err := h.eng.ResolveFlag(ctx(), "pat", "answer", ask.ID, "Done")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.RaiseFlag(ctx(), "pat", "raise", ask.Subject, flow.AskReview, "Review", "pat")
	wantCode(t, err, flow.CodeInvalid)
	h.ok(h.eng.SetOwner(ctx(), "pat", "owner", "I1", "sam"))
	h.clock.advance(h.cfg.AskTimeout + h.cfg.StallTimeout)
	h.ok(h.eng.TickRequest(ctx(), "tick"))
	assertReviewAskInvariant(t, h.eng, req)
	if inbox := h.inbox("sam"); len(h.inbox("pat")) != 0 || len(inbox) != 1 || inbox[0].ID != ask.ID {
		t.Fatal(inbox)
	}
	h.ok(h.eng.PRChangesRequested(ctx(), "github", "changes", req.SliceID, "person"))
	claim := h.claim("runner")
	if history := h.history(claim.RunID); len(history.Asks) != 0 {
		t.Fatal(history)
	}
	_, err = h.eng.FlagRun(ctx(), "runner", "flag-run", claim.RunID, flow.AskReview, "Review", "sam")
	wantCode(t, err, flow.CodeInvalid)
}

func TestHumanReviewAskRequiresRecordedChecks(t *testing.T) {
	h, req := reviewAskHarness(t)
	h.ok(h.eng.PROpened(ctx(), "github", "reset", req.SliceID, req.Repo, req.Number, req.HeadSHA))
	result, err := h.eng.HumanReviewNeeded(ctx(), "github", "raise", req)
	wantCode(t, err, flow.CodeConflict)
	if len(result.Events) != 0 || h.slice(req.SliceID).Status != flow.SliceInReview {
		t.Fatal(result)
	}
}

func TestHumanReviewAskWithoutRecipients(t *testing.T) {
	h, req := reviewAskHarness(t)
	h.eng.View(func(s *flow.State) { s.Items["I1"].Owner = "" })
	result := h.raiseReview(req)
	if len(result.Events) != 0 || len(result.Notes) != 1 || !strings.Contains(result.Notes[0], "no item owner or fallback approvers") {
		t.Fatal(result)
	}
}

func TestHumanReviewAskTransitions(t *testing.T) {
	h, req := reviewAskHarness(t)
	result := h.raiseReview(req)
	transitions, _ := h.eng.Transitions("default", result.Events[0].Seq-1, 10)
	if len(transitions) != 2 || transitions[0].Transition != "asked" || transitions[1].Transition != flow.TransitionHumanReviewNeeded ||
		transitions[1].SliceID != req.SliceID || !reflect.DeepEqual(transitions[1].PR, &flow.TransitionPR{Repo: req.Repo, Number: req.Number, Head: req.HeadSHA}) ||
		transitions[1].Ask == nil || transitions[1].Ask.Type != flow.AskReview || transitions[1].Ask.Owner != "pat" || !reflect.DeepEqual(transitions[1].Ask, transitions[0].Ask) {
		t.Fatal(transitions)
	}
}
