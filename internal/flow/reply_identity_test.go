package flow_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestEffectiveReviewReply(t *testing.T) {
	for _, test := range []struct {
		name      string
		reply     flow.ReviewReply
		addressed bool
		reason    string
	}{
		{"answer", flow.ReviewReply{Addressed: true, Note: "  Already covered by validation  "}, true, ""},
		{"blank note", flow.ReviewReply{Addressed: true, Note: "  "}, false, "run pushed no new commit"},
		{"unreported", flow.ReviewReply{Reason: flow.UnreportedReplyReason}, false, "run pushed no new commit"},
		{"missing", flow.ReviewReply{Reason: flow.MissingReplyReason}, false, "run pushed no new commit"},
		{"blank reason", flow.ReviewReply{Reason: "  "}, false, "run pushed no new commit"},
		{"explicit reason", flow.ReviewReply{Reason: " Needs a decision ", Note: "context"}, false, " Needs a decision "},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.reply.Comment = "T1"
			got := flow.EffectiveReviewReply(test.reply, true)
			if got.Addressed != test.addressed || got.Reason != test.reason || got.Note != test.reply.Note || got.Comment != "T1" {
				t.Fatal(got)
			}
			if got := flow.EffectiveReviewReply(test.reply, false); got != test.reply {
				t.Fatal(got)
			}
			pending := flow.PendingReplies{StartHead: "abc", Head: "abc", Replies: []flow.ReviewReply{test.reply}}
			if pending.AllEffectivelyAddressed() != test.addressed {
				t.Fatal(pending)
			}
			pending.Replies = append(pending.Replies, flow.ReviewReply{Reason: "blocked"})
			if pending.AllEffectivelyAddressed() {
				t.Fatal("mixed outcomes passed")
			}
		})
	}
}

func TestClaimGitHubIdentityAndWindowsReplay(t *testing.T) {
	for _, test := range []struct{ runAs, login, want string }{
		{"pat@example.com", "PAT", "pat"},
		{"pat@example.com", "", ""},
		{"Pat", "", "pat"},
		{"EXAMPLE[bot]", "", "example"},
		{"pat", "sam", "sam"},
		{"", "", ""},
	} {
		for _, submit := range []bool{true, false} {
			t.Run(test.runAs+"/"+test.login+map[bool]string{true: "/submit", false: "/drop"}[submit], func(t *testing.T) {
				h := newHarness(t, nil)
				h.backlog(1)
				h.approvedItem("I1", 1)
				if test.runAs != "" {
					h.ok(h.eng.SetRunAs(ctx(), "operator", "", "default", test.runAs))
				}
				h.clock.advance(123 * time.Millisecond)
				res := h.ok(h.eng.Claim(ctx(), "pat@example.com", "", "runner", "", "I1.1", test.login))
				claim, _ := flow.ClaimFrom(res)
				start := h.clock.Now()
				check := func(end time.Time, awaiting bool) {
					t.Helper()
					h.eng.View(func(s *flow.State) {
						win := s.Slices[claim.SliceID].RunWindows
						if len(win) != 1 || win[0].Login != test.want || win[0].RunID != claim.RunID || win[0].Start != start || win[0].End != end || win[0].AwaitingHead != awaiting || s.Runs[claim.RunID].GitHubLogin != test.want {
							t.Fatalf("windows=%+v run=%+v", win, s.Runs[claim.RunID])
						}
						copy := s.SliceView(claim.SliceID)
						copy.RunWindows[0].Login = "changed"
						if s.Slices[claim.SliceID].RunWindows[0].Login != test.want {
							t.Fatal("shared window backing array")
						}
					})
					before := h.slice(claim.SliceID)
					h.eng = h.reload()
					if !reflect.DeepEqual(before, h.slice(claim.SliceID)) {
						t.Fatal("replay changed window")
					}
				}
				check(time.Time{}, false)
				h.clock.advance(time.Second)
				closedAt := h.clock.Now()
				if submit {
					h.ok(h.eng.Submit(ctx(), "pat@example.com", "", claim.RunID, "topic"))
					check(time.Time{}, true)
				} else {
					h.ok(h.eng.ReleaseRun(ctx(), "pat@example.com", "", claim.RunID))
					check(closedAt, false)
				}
				h.eng.View(func(s *flow.State) {
					if s.Runs[claim.RunID].ClosedAt != closedAt {
						t.Fatal("missing close time")
					}
				})
				if submit {
					h.clock.advance(time.Second)
					end := h.clock.Now()
					h.ok(h.eng.PROpened(ctx(), "github", "", claim.SliceID, "acme/app", 7, "abc"))
					check(end, false)
				}
			})
		}
	}
	for _, login := range []string{"pat@example.com", "pat_name", "-pat", "pat-", "pat--name", "[bot]", strings.Repeat("p", 40)} {
		if _, err := flow.NormalizeGitHubLogin(login); err == nil {
			t.Fatalf("accepted %q", login)
		}
	}
}

func TestRunnerNotesHistoryReplayAndSubmitBoundary(t *testing.T) {
	for _, changesRequested := range []bool{false, true} {
		for _, notes := range [][]flow.ReviewComment{nil, {}, {{ID: "self", Kind: "conversation", Author: "pat", Text: "Earlier runner explanation"}}} {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			first := h.claim("runner")
			h.toReview(first.SliceID)
			sl := h.slice(first.SliceID)
			feedback := []flow.ReviewComment{{ID: "reviewer", Kind: "thread", Text: "Please clarify"}}
			if changesRequested {
				h.ok(h.eng.PRChangesRequestedWith(ctx(), "github", "", sl.ID, "rev", feedback, flow.ReviewOverflow{}, notes))
			} else {
				h.ok(h.eng.ReviewReworkWith(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "comments", "rev", feedback, flow.ReviewOverflow{}, notes))
			}
			claim := h.claim("runner")
			history := h.history(claim.RunID)
			if len(history.RunnerNotes) != len(notes) || !reflect.DeepEqual(history.ReviewComments, feedback) {
				t.Fatal(history)
			}
			h.eng = h.reload()
			if !reflect.DeepEqual(history, h.history(claim.RunID)) {
				t.Fatal("notes changed on replay")
			}
			if len(notes) > 0 {
				_, err := h.eng.SubmitWith(ctx(), "runner", "", claim.RunID, sl.Branch, []flow.ReviewReply{{Comment: "self", Addressed: true, Note: "Already answered"}}, flow.LiveReplies{})
				wantCode(t, err, flow.CodeInvalid)
				h.eng.View(func(s *flow.State) {
					if s.Runs[claim.RunID].Closed {
						t.Fatal("invalid note ID closed run")
					}
				})
			}
			h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, sl.Branch, []flow.ReviewReply{{Comment: "reviewer", Reason: "   "}}))
			pending := h.slice(sl.ID).PendingReplies[0]
			if len(pending.Comments) != 1 || pending.Comments[0].ID != "reviewer" || pending.Replies[0].Reason != flow.MissingReplyReason || len(h.slice(sl.ID).RunnerNotes) != 0 {
				t.Fatal(pending)
			}
			data, err := json.Marshal(history)
			if err != nil || !strings.Contains(string(data), "\"runner_notes\":[") {
				t.Fatal(string(data), err)
			}
		}
	}
}

func TestClaimGitHubLoginRetryAndValidation(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	before := h.eng.LastSeq()
	_, err := h.eng.Claim(ctx(), "pat", "", "runner", "", "I1.1", "rev@example.com")
	wantCode(t, err, flow.CodeInvalid)
	if h.eng.LastSeq() != before {
		t.Fatal("invalid login appended claim")
	}
	res := h.ok(h.eng.Claim(ctx(), "pat", "claim", "runner", "", "I1.1", "Pat"))
	claim, _ := flow.ClaimFrom(res)
	h.ok(h.eng.Claim(ctx(), "pat", "claim", "runner", "", "I1.1", "sam"))
	h.eng.View(func(s *flow.State) {
		if s.Runs[claim.RunID].GitHubLogin != "pat" || len(s.Slices[claim.SliceID].RunWindows) != 1 || s.Slices[claim.SliceID].RunWindows[0].Login != "pat" {
			t.Fatal("retry changed claim identity")
		}
	})
}
