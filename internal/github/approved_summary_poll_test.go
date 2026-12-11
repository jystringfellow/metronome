package github_test

import (
	"slices"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func newApprovedSummaryPoll(t *testing.T, on bool, bots ...string) *commandPoll {
	t.Helper()
	trusted, required := append([]string{"reviewer-bot"}, bots...), []string{"reviewer"}
	slices.Sort(trusted)
	test := newCommandPollWithReviewDefaults(t, true, flow.PartialReviewSettings{TrustedBots: &trusted, RequiredAIReviewers: &required, ApprovalCoversBotSummaries: &on})
	test.snap.ReviewDecision, test.snap.Mergeable, test.snap.MergeState = "REVIEW_REQUIRED", "MERGEABLE", "BLOCKED"
	return test
}

func (test *commandPoll) summary(id, login string, bot bool, body string) {
	test.clock = test.clock.Add(time.Minute)
	test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, github.Comment{ID: id, Author: github.Author{Login: login, Bot: bot, Person: !bot},
		Body: body, URL: "https://example.com/" + id, CreatedAt: test.clock})
}

func (test *commandPoll) verdict(id, login string, person bool, state github.ReviewState, body string) {
	test.clock = test.clock.Add(4 * time.Second)
	test.snap.Reviews = append(test.snap.Reviews, github.Review{ID: id, Author: login, AuthorPerson: person, AuthorBot: !person, State: state, CommitSHA: test.snap.HeadSHA, SubmittedAt: test.clock})
	test.reviews.activity.ReviewBodies = append(test.reviews.activity.ReviewBodies, github.ReviewBody{Comment: github.Comment{ID: id, Author: github.Author{Login: login, Person: person, Bot: !person},
		Body: body, URL: "https://example.com/" + id, CreatedAt: test.clock}, State: state, CommitSHA: test.snap.HeadSHA})
}

func (test *commandPoll) settle() github.PollResult {
	test.t.Helper()
	test.clock = test.clock.Add(11 * time.Minute)
	result, err := test.poller.Once(test.t.Context())
	if err != nil || len(result.Errors) != 0 {
		test.t.Fatal(result, err)
	}
	return result
}

func recordedAction(result github.PollResult, event string) *github.Action {
	for i := range result.Recorded {
		if result.Recorded[i].Event == event {
			return &result.Recorded[i]
		}
	}
	return nil
}

func wantNoRework(t *testing.T, test *commandPoll, result github.PollResult, status flow.SliceStatus) {
	t.Helper()
	for _, action := range result.Recorded {
		if action.Event == "review-rework" || action.Event == "changes-requested" {
			t.Fatalf("covered summary started rework: %v (notes %v)", action, result.Notes)
		}
	}
	if sl := slice(t, test.engine); sl.Status != status || sl.Rework {
		t.Fatalf("slice left %s: %+v", status, sl)
	}
}

func wantRework(t *testing.T, result github.PollResult, trigger string) {
	t.Helper()
	action := recordedAction(result, "review-rework")
	if action == nil || action.Request.Trigger != trigger {
		t.Fatalf("want review-rework with trigger %q: %v (notes %v)", trigger, result.Recorded, result.Notes)
	}
}

const approvedSummaryText = "Summary: the change looks correct and is ready to merge."

func TestPollApprovedSummary(t *testing.T) {
	t.Run("required AI approval covers earlier bot summary", func(t *testing.T) {
		test := newApprovedSummaryPoll(t, true)
		test.summary("S1", "reviewer-bot[bot]", true, approvedSummaryText)
		test.verdict("R1", "reviewer", true, github.ReviewApproved, "Approved: no blocking issues.")
		wantNoRework(t, test, test.settle(), flow.SliceInReview)
	})
	t.Run("switch off keeps the summary as a rework trigger", func(t *testing.T) {
		test := newApprovedSummaryPoll(t, false)
		test.summary("S1", "reviewer-bot[bot]", true, approvedSummaryText)
		test.verdict("R1", "reviewer", true, github.ReviewApproved, "Approved: no blocking issues.")
		wantRework(t, test.settle(), "comments")
	})
	t.Run("counted approver covers earlier bot summary", func(t *testing.T) {
		recorded := newApprovedSummaryPoll(t, true)
		recorded.verdict("A1", "rev", true, github.ReviewApproved, "Looks good to me.")
		result := recorded.settle()
		if recordedAction(result, "review-approvals") == nil || !slices.Equal(slice(t, recorded.engine).PR.Approvals, []string{"rev"}) {
			t.Fatalf("approver not counted: %v %+v", result.Recorded, slice(t, recorded.engine).PR)
		}
		for _, on := range []bool{true, false} {
			test := newApprovedSummaryPoll(t, on)
			test.summary("S1", "reviewer-bot[bot]", true, approvedSummaryText)
			test.verdict("A1", "rev", true, github.ReviewApproved, "Looks good to me.")
			if on {
				wantNoRework(t, test, test.settle(), flow.SliceInReview)
			} else {
				wantRework(t, test.settle(), "comments")
			}
		}
	})
	t.Run("approved slice triage ignores covered summary", func(t *testing.T) {
		for _, on := range []bool{true, false} {
			test := newApprovedSummaryPoll(t, on)
			test.approveTriage()
			test.snap.ReviewDecision = "APPROVED"
			test.summary("S1", "reviewer-bot[bot]", true, approvedSummaryText)
			test.verdict("R1", "reviewer", true, github.ReviewApproved, "Approved: no blocking issues.")
			if on {
				wantNoRework(t, test, test.settle(), flow.SliceApproved)
			} else {
				wantRework(t, test.settle(), "triage")
			}
		}
	})
	t.Run("change request at head still starts rework", func(t *testing.T) {
		test := newApprovedSummaryPoll(t, true)
		test.summary("S1", "reviewer-bot[bot]", true, approvedSummaryText)
		test.verdict("R1", "reviewer", true, github.ReviewApproved, "Approved: no blocking issues.")
		test.verdict("C1", "rev", true, github.ReviewChangesRequested, "Please handle the empty case.")
		if result := test.settle(); recordedAction(result, "changes-requested") == nil {
			t.Fatal(result.Recorded, result.Notes)
		}
	})
	t.Run("bot summary without approval still starts rework", func(t *testing.T) {
		test := newApprovedSummaryPoll(t, true)
		test.summary("S1", "reviewer-bot[bot]", true, approvedSummaryText)
		wantRework(t, test.settle(), "comments")
	})
	t.Run("bot summary after the approval still starts rework", func(t *testing.T) {
		test := newApprovedSummaryPoll(t, true)
		test.verdict("R1", "reviewer", true, github.ReviewApproved, "Approved: no blocking issues.")
		test.summary("S1", "reviewer-bot[bot]", true, "One more thing: the timeout is too short.")
		wantRework(t, test.settle(), "comments")
	})
	t.Run("unresolved bot thread still starts rework", func(t *testing.T) {
		test := newApprovedSummaryPoll(t, true)
		test.clock = test.clock.Add(time.Minute)
		test.reviews.activity.Threads = []github.Thread{{ID: "T1", Path: "main.go", Line: 3, Comments: []github.Comment{{ID: "TC1", Author: github.Author{Login: "reviewer-bot[bot]", Bot: true},
			Body: "This branch never closes the file.", URL: "https://example.com/TC1", CreatedAt: test.clock}}}}
		test.verdict("R1", "reviewer", true, github.ReviewApproved, "Approved: no blocking issues.")
		wantRework(t, test.settle(), "comments")
	})
	t.Run("fix command still starts rework", func(t *testing.T) {
		test := newApprovedSummaryPoll(t, true)
		test.summary("S1", "reviewer-bot[bot]", true, "/metronome fix\nRename the helper.")
		test.verdict("R1", "reviewer", true, github.ReviewApproved, "Approved: no blocking issues.")
		wantRework(t, test.settle(), "command")
	})
	t.Run("later person approval keeps the cover", func(t *testing.T) {
		test := newApprovedSummaryPoll(t, true)
		test.summary("S1", "reviewer-bot[bot]", true, approvedSummaryText)
		test.verdict("R1", "reviewer", true, github.ReviewApproved, "Approved: no blocking issues.")
		test.verdict("A1", "rev", true, github.ReviewApproved, "Agreed, ship it.")
		wantNoRework(t, test, test.settle(), flow.SliceInReview)
	})
	t.Run("summary by the required AI reviewer login is covered", func(t *testing.T) {
		test := newApprovedSummaryPoll(t, true)
		test.summary("S1", "reviewer", false, approvedSummaryText)
		test.verdict("R1", "reviewer", true, github.ReviewApproved, "Approved: no blocking issues.")
		wantNoRework(t, test, test.settle(), flow.SliceInReview)
	})
	t.Run("another trusted bot summary is covered until it requests changes", func(t *testing.T) {
		test := newApprovedSummaryPoll(t, true, "other-bot")
		test.summary("S1", "other-bot[bot]", true, approvedSummaryText)
		test.verdict("R1", "reviewer", true, github.ReviewApproved, "Approved: no blocking issues.")
		wantNoRework(t, test, test.settle(), flow.SliceInReview)
		test.verdict("C1", "other-bot[bot]", false, github.ReviewChangesRequested, "The retry loop never ends.")
		wantRework(t, test.settle(), "comments")
	})
	t.Run("delegate approval without required AI review gives no cover", func(t *testing.T) {
		test := newApprovedSummaryPoll(t, true)
		tiers, delegates := []int{1}, []string{"rev"}
		result, err := test.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &delegates})
		must(t, result, err)
		test.summary("S1", "reviewer-bot[bot]", true, approvedSummaryText)
		test.verdict("A1", "rev", false, github.ReviewApproved, "")
		out := test.settle()
		if approvals := slice(t, test.engine).PR.Approvals; len(approvals) != 0 {
			t.Fatalf("delegate approval recorded before required review: %v", approvals)
		}
		wantRework(t, out, "comments")
	})
}
