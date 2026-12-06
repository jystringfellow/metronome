package cli_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

const overflowText = "unique-overflow-feedback"

func overflowReviewEnv(t *testing.T) *env {
	t.Helper()
	return reviewReworkEnvWithOverflow(t, flow.ReviewOverflow{Omitted: 17, Entries: []flow.ReviewComment{
		{Kind: "thread", ID: "T2", Author: "rev", URL: "https://example.com/T2", Text: overflowText},
		{Kind: "conversation", ID: "C2", Author: "rev", URL: "https://example.com/C2", Text: overflowText},
	}})
}

func requireInvalidReviewPage(t *testing.T, client *api.Client, path, message string) {
	t.Helper()
	err := client.Get(t.Context(), path, nil)
	var status *api.StatusError
	if !errors.As(err, &status) || status.Code != http.StatusBadRequest || flow.CodeOf(err) != flow.CodeInvalid || !strings.Contains(err.Error(), message) {
		t.Fatalf("GET %s: %v", path, err)
	}
}

func TestStoredReviewPagesAndOverflowVisibility(t *testing.T) {
	t.Parallel()
	e := overflowReviewEnv(t)
	client := api.Client{BaseURL: e.serverURL(), Actor: "laptop", HTTP: e.http}
	claim := []string{"--request-id", "paged-brief", "next", "--runner", "laptop", "--slice", "I1.1"}
	const briefPath = "/v1/runs/R2/brief"
	for _, submitted := range []bool{false, true} {
		if submitted {
			file := e.file("replies.json", []flow.ReviewReply{{Comment: "T2", Addressed: true}})
			e.ok("laptop", "submit", "R2", "--branch", "metronome/I1.1", "--replies", file)
		}
		if text := e.ok("laptop", claim...); strings.Contains(text, overflowText) || !strings.Contains(text, "review_page=2") || !strings.Contains(text, "review_page=3") || !strings.Contains(text, "17 lower-ranked") {
			t.Fatal(text)
		}
		for _, path := range []string{"/v1/board", "/v1/runs/R2/history", briefPath} {
			var body json.RawMessage
			if err := client.Get(t.Context(), path, &body); err != nil || strings.Contains(string(body), overflowText) {
				t.Fatalf("GET %s leaked overflow or failed (submitted=%v): %v", path, submitted, err)
			}
		}
		var page api.Brief
		if err := client.Get(t.Context(), briefPath+"?review_page=2", &page); err != nil {
			t.Fatal(err)
		}
		history := page.History
		if history.ReviewPage != 2 || history.ReviewPages != 2 || !history.ReviewPagesLive || history.ReviewCommentsNotice != api.ReviewCommentsNotice ||
			history.ReviewCommentsUnstored != 17 || history.ReviewCommentsOmitted != 19 || len(history.ReviewCommands) != 0 ||
			len(history.ReviewComments) != 2 || history.ReviewComments[0].Text != overflowText || history.ReviewComments[1].ID != "C2" {
			t.Fatal(history)
		}
	}
	for _, value := range []string{"", "abc", "0", "-1"} {
		requireInvalidReviewPage(t, &client, briefPath+"?review_page="+value, "positive integer")
	}
	var status *api.StatusError
	if err := client.Get(t.Context(), briefPath+"?review_page=3", nil); !errors.As(err, &status) || status.Code != http.StatusServiceUnavailable || !strings.Contains(err.Error(), "no GitHub reader is configured") {
		t.Fatalf("live page without a reader: %v", err)
	}
	requireInvalidReviewPage(t, &client, "/v1/runs/R1/brief?review_page=2", "0 review comment entries are not stored")
	requireInvalidReviewPage(t, &client, "/v1/runs/R1/brief?review_page=3", "0 review comment entries are not stored")
	var defaultBrief, pageOne json.RawMessage
	if err := client.Get(t.Context(), briefPath, &defaultBrief); err != nil {
		t.Fatal(err)
	}
	if err := client.Get(t.Context(), briefPath+"?review_page=1", &pageOne); err != nil || string(defaultBrief) != string(pageOne) {
		t.Fatal("explicit page one differs from the default brief", err)
	}
	var events json.RawMessage
	if err := client.Get(t.Context(), "/v1/events", &events); err != nil || !strings.Contains(string(events), overflowText) {
		t.Fatal("rework event did not retain overflow", err)
	}
}

func TestReviewPageRejectsPlanAndRelease(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"plan", "release"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			var e *env
			run := "R1"
			if stage == "plan" {
				e = newEnv(t)
				seedPlanning(e)
			} else {
				e = newReleaseServiceEnv(t)
				e.ok("operator", "workstream", "set", "default", "--release-claim-tiers", "all")
				seedRelease(e)
				run = "R2"
			}
			e.ok("laptop", "next", "--stage", stage, "--runner", "laptop", "--item", "I1")
			client := api.Client{BaseURL: e.serverURL(), Actor: "laptop", HTTP: e.http}
			for _, page := range []string{"1", "2", "3"} {
				requireInvalidReviewPage(t, &client, "/v1/runs/"+run+"/brief?review_page="+page, "execution briefs only")
			}
		})
	}
}

func TestReviewPageAndRepliesAfterPRReplacement(t *testing.T) {
	t.Parallel()
	e := overflowReviewEnv(t)
	e.ok("github", "github", "pr-opened", "--slice", "I1.1", "--repo", "acme/app", "--number", "8", "--head", "replaced")
	e.ok("laptop", "next", "--runner", "laptop", "--slice", "I1.1")
	client := api.Client{BaseURL: e.serverURL(), Actor: "laptop", HTTP: e.http}
	requireInvalidReviewPage(t, &client, "/v1/runs/R2/brief?review_page=2", "0 review comment entries are not stored")
	var brief api.Brief
	if err := client.Get(t.Context(), "/v1/runs/R2/brief", &brief); err != nil || brief.History.ReviewPages != 0 || brief.History.ReviewCommentsUnstored != 0 {
		t.Fatal(brief.History, err)
	}
	for _, id := range []string{"T2", "C2"} {
		body := api.SubmitRequest{Branch: "metronome/I1.1", Replies: []flow.ReviewReply{{Comment: id}}}
		err := client.Post(t.Context(), "/v1/runs/R2/submit", "", body, nil)
		var status *api.StatusError
		if !errors.As(err, &status) || status.Code != http.StatusBadRequest || flow.CodeOf(err) != flow.CodeInvalid || e.runRecord("R2").Closed {
			t.Fatalf("submit with old ID %s: %v", id, err)
		}
	}
}

func TestMCPReviewPageAndReplyValidation(t *testing.T) {
	t.Parallel()
	e := overflowReviewEnv(t)
	peer := startMCP(t, e.deps(), "--server", e.serverURL(), "--as", "laptop", "mcp", "--runner", "laptop")
	peer.ok("next_work", map[string]any{"slice": "I1.1"}, nil)
	first := peer.ok("get_brief", map[string]any{"run_id": "R2"}, nil)
	second := peer.ok("get_brief", map[string]any{"run_id": "R2", "review_page": 2}, nil)
	if strings.Contains(first, overflowText) || !strings.Contains(second, overflowText) {
		t.Fatal("MCP did not forward the selected page")
	}
	peer.fails("get_brief", map[string]any{"run_id": "R2", "review_page": 0}, "invalid: review_page must be a positive integer")
	args := map[string]any{"run_id": "R2", "branch": "metronome/I1.1"}
	for _, test := range []struct {
		name    string
		replies []flow.ReviewReply
		want    string
	}{
		{"missing", []flow.ReviewReply{{Comment: ""}}, "missing or duplicate reply comment ID"},
		{"duplicate", []flow.ReviewReply{{Comment: "T2"}, {Comment: "T2"}}, "missing or duplicate reply comment ID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			args["replies"] = test.replies
			peer.fails("submit_work", args, test.want, "still open")
			if e.runRecord("R2").Closed {
				t.Fatal("invalid reply ID closed the run")
			}
		})
	}
	args["replies"] = []flow.ReviewReply{{Comment: "not-in-brief"}}
	peer.fails("submit_work", args, "no GitHub reader is configured")
	if e.runRecord("R2").Closed {
		t.Fatal("unavailable live verification closed the run")
	}
	before := e.runEventKinds("R2")
	for _, invalid := range []flow.ReviewReply{
		{Comment: "T2", Addressed: true, Note: "two\nlines"},
		{Comment: "T2", Reason: "two\nlines"},
	} {
		args["replies"] = []flow.ReviewReply{invalid}
		peer.fails("submit_work", args, "must be single-line", "still open")
		if e.runRecord("R2").Closed || !slices.Equal(e.runEventKinds("R2"), before) {
			t.Fatal("invalid reply text emitted an event or closed the run")
		}
	}
	args["replies"] = []flow.ReviewReply{{Comment: "T2", Addressed: true, Note: "Added a test"}}
	peer.ok("submit_work", args, nil)
	sl := e.board().Slices[0]
	if sl.Status != flow.SliceSubmitted || len(sl.PendingReplies) != 1 || len(sl.PendingReplies[0].Replies) != 3 ||
		sl.PendingReplies[0].Replies[2] != (flow.ReviewReply{Comment: "T2", Addressed: true, Note: "Added a test"}) {
		t.Fatal(sl)
	}
}
