package flow_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestReviewReworkAndRepliesReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("example")
	h.toReview(claim.SliceID)
	sl := h.slice(claim.SliceID)
	h.clock.advance(time.Minute)
	comments := []flow.ReviewComment{{Kind: "thread", ID: "T1", Author: "pat", Path: "app.go", Line: 7, Text: "Please add tests", CreatedAt: h.clock.Now()}, {Kind: "conversation", ID: "C1", Author: "sam", Text: "Check edge cases"}}
	_, err := h.eng.ReviewRework(ctx(), "github", "", sl.ID, "wrong", "command", "pat", comments)
	wantCode(t, err, flow.CodeConflict)
	for _, invalid := range [][]flow.ReviewComment{nil, make([]flow.ReviewComment, 101), {{Kind: "thread", ID: "T1", Text: strings.Repeat("x", 8193)}}} {
		_, err := h.eng.ReviewRework(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "command", "pat", invalid)
		wantCode(t, err, flow.CodeInvalid)
	}
	h.ok(h.eng.ReviewRework(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "command", "pat", comments))
	footer := "Written by an agent.\nFor pat."
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", sl.Workstream, flow.PartialReviewSettings{ReplyFooter: (*flow.ReplyFooter)(&footer)}))
	rework := h.claim("example")
	history := h.history(rework.RunID)
	_, err = h.eng.Submit(ctx(), "example", "", rework.RunID, "other-branch")
	wantCode(t, err, flow.CodeConflict)
	if history.ReviewTrigger != "command" || !reflect.DeepEqual(history.ReviewComments, comments) {
		t.Fatalf("history=%+v", history)
	}
	_, err = h.eng.Submit(ctx(), "example", "", rework.RunID, history.Branch, []flow.ReviewReply{{Comment: "unknown"}})
	wantCode(t, err, flow.CodeInvalid)
	h.ok(h.eng.Submit(ctx(), "example", "", rework.RunID, history.Branch, []flow.ReviewReply{{Comment: "T1", Addressed: true, Note: "Added tests"}}))
	pending := h.slice(sl.ID).PendingReplies[0]
	if pending.Head != "" || pending.StartHead != sl.PR.HeadSHA || pending.Replies[1].Addressed || pending.Replies[1].Reason == "" || pending.Footer != footer {
		t.Fatalf("pending=%+v", pending)
	}
	changed := flow.ReplyFooter("New signature")
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", sl.Workstream, flow.PartialReviewSettings{ReplyFooter: &changed}))
	if h.slice(sl.ID).PendingReplies[0].Footer != footer {
		t.Fatal("pending footer changed")
	}
	h.clock.advance(time.Minute)
	h.ok(h.eng.PROpened(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number, "newhead"))
	before := h.slice(sl.ID)
	if before.PendingReplies[0].Head != "newhead" || !before.PR.HeadSeenAt.Equal(h.clock.Now()) || !before.PR.FirstSeenAt.Equal(sl.PR.FirstSeenAt) {
		t.Fatalf("slice=%+v", before)
	}
	h.eng = h.reload()
	if !reflect.DeepEqual(before, h.slice(sl.ID)) || !reflect.DeepEqual(history, h.history(rework.RunID)) {
		t.Fatal("review state changed on replay")
	}
	h.ok(h.eng.ReviewRepliesPosted(ctx(), "github", "", flow.ReviewRepliesRequest{SliceID: sl.ID, RunID: rework.RunID, Replied: []string{"T1", "C1"}, Posted: []string{"P1", "P2"}}))
	before = h.slice(sl.ID)
	if len(before.PendingReplies) != 0 || !reflect.DeepEqual(before.ReviewHandled, []string{"C1"}) || len(before.ReviewReplies) != 2 {
		t.Fatalf("slice=%+v", before)
	}
	h.eng = h.reload()
	if !reflect.DeepEqual(before, h.slice(sl.ID)) {
		t.Fatal("reply state changed on replay")
	}
}

func TestClaimReviewScopeAndLiveRepliesReplay(t *testing.T) {
	h, sl, previous := reviewCommandHarness(t)
	h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number))
	h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, previous))
	first := []flow.ReviewComment{{Kind: "conversation", ID: "stored", Text: "Stored feedback"}}
	h.ok(h.eng.ReviewRework(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "comments", "rev", first))
	prior := h.claim("example")
	legacyHistory := h.history(prior.RunID)
	if scope, ok := legacyHistory.ReviewScope(); ok || scope.Live {
		t.Fatal("legacy rework enabled live reads")
	}
	branch := legacyHistory.Branch
	h.ok(h.eng.Submit(ctx(), "example", "", prior.RunID, branch))
	h.clock.advance(time.Minute)
	head := "next-head"
	h.newHead(sl.ID, head)
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", sl.ID, head, true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "", sl.ID))
	h.clock.advance(time.Minute)
	cutoff := h.clock.Now()
	overflow := flow.ReviewOverflow{Entries: []flow.ReviewComment{{Kind: "conversation", ID: "overflow"}}, Omitted: 1}
	h.ok(h.eng.ReviewReworkWith(ctx(), "github", "", sl.ID, head, "comments", "rev", first, overflow))
	h.clock.advance(time.Minute)
	current := flow.RecordedCommand{Repo: sl.PR.Repo, Number: sl.PR.Number, HistoryCommand: flow.HistoryCommand{
		CommandID: "new-command", EntryID: "new-command", Kind: "conversation", Author: "rev", CreatedAt: h.clock.Now(), Text: "Follow up",
	}}
	h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, current))
	trusted := []string{"review-bot"}
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", sl.Workstream, flow.PartialReviewSettings{TrustedBots: &trusted}))
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest(sl.ID, 0, "claim criteria")))
	run := h.claim("example")
	history := h.history(run.RunID)
	scope, ok := history.ReviewScope()
	if !ok || !scope.Live || scope.Repo != sl.PR.Repo || scope.Number != sl.PR.Number || scope.HeadSHA != head ||
		!scope.Cutoff.Equal(cutoff) || !scope.FirstSeenAt.Equal(sl.PR.FirstSeenAt) || len(history.ReviewCommands) != 1 ||
		history.ReviewCommands[0].CommandID != current.CommandID || !slices.Equal(scope.Stored, []string{"new-command", "stored", "overflow"}) ||
		!slices.Contains(scope.Owned, previous.CommandID) || slices.Contains(scope.Owned, current.CommandID) ||
		!slices.Equal(scope.Settings.TrustedBots, trusted) || !slices.Equal(scope.Approvers, sl.Approvers) {
		t.Fatalf("unexpected claim scope: %+v", scope)
	}
	copy, _ := history.ReviewScope()
	copy.Settings.TrustedBots[0], copy.Stored[0] = "changed", "changed"
	copy.RunWindows[0].Login = "changed"
	copy, _ = history.ReviewScope()
	if !reflect.DeepEqual(copy, scope) {
		t.Fatal("scope accessor mutated claim history")
	}
	entry := flow.ReviewComment{ID: "live", Kind: "thread", URL: "https://example.com/live", Path: "app.go", Line: 17, Text: "not stored", Author: "rev"}
	h.ok(h.eng.SubmitWith(ctx(), "example", "", run.RunID, branch, []flow.ReviewReply{{Comment: entry.ID, Addressed: true}},
		flow.LiveReplies{Repo: scope.Repo, Number: scope.Number, Entries: []flow.ReviewComment{entry}}))
	pending := h.slice(sl.ID).PendingReplies
	entry.Text, entry.Author = "", ""
	if reply := pending[len(pending)-1]; reply.Comments[len(reply.Comments)-1] != entry {
		t.Fatalf("live reply was not stored as metadata: %+v", reply.Comments)
	}
	legacyJSON, err := json.Marshal(legacyHistory)
	if err != nil {
		t.Fatal(err)
	}
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest(sl.ID, 1, "later criteria")))
	laterBots := []string{"different-bot"}
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", sl.Workstream, flow.PartialReviewSettings{TrustedBots: &laterBots}))
	h.eng = h.reload()
	h.eng.View(func(state *flow.State) {
		if state.Runs[run.RunID].CriteriaRevision != 1 || state.Slices[sl.ID].CriteriaRevision != 2 {
			t.Fatal("criteria claim snapshot changed on replay")
		}
	})
	replayed, _ := h.history(run.RunID).ReviewScope()
	replayedLegacy := h.history(prior.RunID)
	replayedJSON, err := json.Marshal(replayedLegacy)
	if err != nil || string(replayedJSON) != string(legacyJSON) || !reflect.DeepEqual(replayedLegacy, legacyHistory) ||
		!reflect.DeepEqual(scope, replayed) || !reflect.DeepEqual(pending, h.slice(sl.ID).PendingReplies) {
		t.Fatalf("review scope, legacy history or live replies changed on replay: %v", err)
	}
}

func TestLegacyLiveClaimSettingsReplay(t *testing.T) {
	h, sl, previous := reviewCommandHarness(t)
	bots := []string{"example-bot"}
	h.cfg.WorkstreamDefaults.Review.TrustedBots = &bots
	h.eng = h.reload()
	h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number))
	h.ok(h.eng.ReviewRework(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "comments", "rev", []flow.ReviewComment{{Kind: "conversation", ID: "handled"}}))
	replied := h.claim("example")
	h.ok(h.eng.Submit(ctx(), "example", "", replied.RunID, sl.Branch, []flow.ReviewReply{{Comment: "handled", Addressed: true, Note: "Added tests"}}))
	h.clock.advance(time.Minute)
	intermediateHead := "reply-head"
	h.newHead(sl.ID, intermediateHead)
	h.ok(h.eng.ReviewRepliesPosted(ctx(), "github", "", flow.ReviewRepliesRequest{SliceID: sl.ID, RunID: replied.RunID, Replied: []string{"handled"}, Posted: []string{"posted-reply"}}))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", sl.ID, intermediateHead, true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "", sl.ID))
	h.clock.advance(time.Minute)
	previous.CreatedAt = h.clock.Now()
	h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, previous))
	first := []flow.ReviewComment{{Kind: "conversation", ID: "stored"}}
	h.ok(h.eng.ReviewRework(ctx(), "github", "", sl.ID, intermediateHead, "comments", "rev", first))
	prior := h.ok(h.eng.Claim(ctx(), "example", "", "example", "", sl.ID))
	for _, event := range prior.Events {
		if event.Type == flow.EvSliceClaimed && strings.Contains(string(event.Data), `"review_settings"`) {
			t.Fatal("non-live claim recorded settings")
		}
	}
	claim, _ := flow.ClaimFrom(prior)
	h.ok(h.eng.Submit(ctx(), "example", "", claim.RunID, sl.Branch))
	h.clock.advance(time.Minute)
	head := "next-head"
	h.newHead(sl.ID, head)
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", sl.ID, head, true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "", sl.ID))
	h.clock.advance(time.Minute)
	cutoff := h.clock.Now()
	h.ok(h.eng.ReviewReworkWith(ctx(), "github", "", sl.ID, head, "comments", "rev", first, flow.ReviewOverflow{Omitted: 1}))
	settings := flow.DefaultReviewSettings()
	settings.TrustedBots = bots
	want := flow.ReviewScope{RunWindows: append(h.slice(sl.ID).RunWindows, flow.RunWindow{RunID: "R99", Start: cutoff}), Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: head, SliceID: sl.ID, FirstSeenAt: sl.PR.FirstSeenAt, Cutoff: cutoff, Approvers: sl.Approvers, Handled: []string{"handled"}, Replies: []string{"posted-reply"}, Owned: []string{"A", "A"}, Stored: []string{"stored"}, Settings: settings, Live: true}
	legacy := flow.Event{ID: "legacy-live/0", Type: flow.EvSliceClaimed, Actor: "example", At: cutoff, Data: json.RawMessage(`{"run_id":"R99","slice_id":"I1.1","runner_id":"example","lease_until":"2026-11-27T00:00:00Z","takes_execute":true,"takes_review":false}`)}
	if _, err := h.store.Append(ctx(), []flow.Event{legacy}); err != nil {
		t.Fatal(err)
	}
	check := func() {
		h.eng = h.reload()
		h.eng.View(func(state *flow.State) {
			run := state.Runs["R99"]
			scope, ok := run.History.ReviewScope()
			if !ok || !reflect.DeepEqual(scope, want) || run.Closed || state.Slices[sl.ID].Status != flow.SliceRunning {
				t.Fatalf("legacy scope = %+v, want %+v", scope, want)
			}
		})
	}
	check()
	check()
	h.cfg.WorkstreamDefaults.Review.TrustedBots = nil
	want.Settings = flow.DefaultReviewSettings()
	check()
}

func TestSubmitWithDeduplicatesLiveReplies(t *testing.T) {
	h, sl, _ := reviewCommandHarness(t)
	first := flow.ReviewComment{ID: "stored", Kind: "conversation", Text: "Stored feedback"}
	overflow := flow.ReviewComment{ID: "overflow", Kind: "thread", URL: "https://example.com/overflow", Path: "app.go", Line: 7}
	live := flow.ReviewComment{ID: "live", Kind: "thread", URL: "https://example.com/live", Path: "app.go", Line: 8}
	h.ok(h.eng.ReviewReworkWith(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "comments", "rev", []flow.ReviewComment{first},
		flow.ReviewOverflow{Entries: []flow.ReviewComment{overflow}, Omitted: 1}))
	run := h.claim("example")
	replies := []flow.ReviewReply{{Comment: first.ID, Addressed: true}, {Comment: overflow.ID, Addressed: true}, {Comment: live.ID, Addressed: true}}
	result := h.ok(h.eng.SubmitWith(ctx(), "example", "", run.RunID, sl.Branch, replies, flow.LiveReplies{
		Repo: sl.PR.Repo, Number: sl.PR.Number, Entries: []flow.ReviewComment{
			{ID: first.ID, Kind: "review"}, {ID: overflow.ID, Kind: "review"}, live, {ID: live.ID, Kind: "review"},
		},
	}))
	var pending flow.PendingReplies
	if len(result.Events) != 2 || result.Events[1].Type != flow.EvReviewRepliesSubmitted {
		t.Fatalf("missing reply event: %+v", result.Events)
	}
	if err := json.Unmarshal(result.Events[1].Data, &pending); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pending.Comments, []flow.ReviewComment{first, overflow, live}) || !slices.Equal(pending.Replies, replies) {
		t.Fatalf("reply event did not preserve unique entries in page order: %+v", pending)
	}
}

func TestSubmitWithRejectsStaleLiveReviewScope(t *testing.T) {
	for _, state := range []string{"changed PR", "closed run"} {
		t.Run(state, func(t *testing.T) {
			h, sl, _ := reviewCommandHarness(t)
			h.ok(h.eng.ReviewReworkWith(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "comments", "rev",
				[]flow.ReviewComment{{Kind: "conversation", ID: "stored"}}, flow.ReviewOverflow{Omitted: 1}))
			run := h.claim("example")
			if state == "changed PR" {
				h.ok(h.eng.PROpened(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number+1, "replacement"))
			} else {
				h.ok(h.eng.ReleaseRun(ctx(), "example", "", run.RunID))
			}
			seq := h.eng.LastSeq()
			result, err := h.eng.SubmitWith(ctx(), "example", "", run.RunID, sl.Branch, []flow.ReviewReply{{Comment: "live"}},
				flow.LiveReplies{Repo: sl.PR.Repo, Number: sl.PR.Number, Entries: []flow.ReviewComment{{Kind: "thread", ID: "live"}}})
			wantCode(t, err, flow.CodeConflict)
			if len(result.Events) != 0 || h.eng.LastSeq() != seq {
				t.Fatal("stale live submit emitted an event")
			}
		})
	}
}

func TestReviewOverflowValidation(t *testing.T) {
	h, sl, _ := reviewCommandHarness(t)
	comments := []flow.ReviewComment{{Kind: "conversation", ID: "first"}}
	valid := flow.ReviewComment{Kind: "thread", ID: "next"}
	tooMany := make([]flow.ReviewComment, flow.ReviewOverflowLimit+1)
	for index := range tooMany {
		tooMany[index] = flow.ReviewComment{Kind: "thread", ID: fmt.Sprintf("T%d", index)}
	}
	bad := "\xff"
	for _, test := range []struct {
		name string
		data flow.ReviewOverflow
	}{
		{"too many", flow.ReviewOverflow{Entries: tooMany}},
		{"long text", flow.ReviewOverflow{Entries: []flow.ReviewComment{{Kind: "thread", ID: "next", Text: strings.Repeat("界", 1001)}}}},
		{"bad text", flow.ReviewOverflow{Entries: []flow.ReviewComment{{Kind: "thread", ID: "next", Text: bad}}}},
		{"bad author", flow.ReviewOverflow{Entries: []flow.ReviewComment{{Kind: "thread", ID: "next", Author: bad}}}},
		{"bad path", flow.ReviewOverflow{Entries: []flow.ReviewComment{{Kind: "thread", ID: "next", Path: bad}}}},
		{"bad URL", flow.ReviewOverflow{Entries: []flow.ReviewComment{{Kind: "thread", ID: "next", URL: bad}}}},
		{"bad ID", flow.ReviewOverflow{Entries: []flow.ReviewComment{{Kind: "thread", ID: bad}}}},
		{"bad kind", flow.ReviewOverflow{Entries: []flow.ReviewComment{{Kind: "unknown", ID: "next"}}}},
		{"empty ID", flow.ReviewOverflow{Entries: []flow.ReviewComment{{Kind: "thread"}}}},
		{"duplicate ID", flow.ReviewOverflow{Entries: []flow.ReviewComment{valid, valid}}},
		{"page one ID", flow.ReviewOverflow{Entries: comments}},
		{"negative omitted", flow.ReviewOverflow{Omitted: -1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			before, err := h.store.Load(ctx())
			if err != nil {
				t.Fatal(err)
			}
			result, err := h.eng.ReviewReworkWith(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "comments", "rev", comments, test.data)
			wantCode(t, err, flow.CodeInvalid)
			if len(result.Events) != 0 {
				t.Fatal(result.Events)
			}
			result, err = h.eng.PRChangesRequestedWith(ctx(), "github", "", sl.ID, "rev", comments, test.data)
			wantCode(t, err, flow.CodeInvalid)
			after, err := h.store.Load(ctx())
			if err != nil || len(result.Events) != 0 || len(after) != len(before) {
				t.Fatal(result.Events, len(before), len(after), err)
			}
		})
	}
}

func TestReviewOverflowCountsAndCommandPromotion(t *testing.T) {
	h, sl, command := reviewCommandHarness(t)
	const unstored = 3
	comments := []flow.ReviewComment{{Kind: "conversation", ID: "page-one"}}
	overflow := []flow.ReviewComment{{Kind: "conversation", ID: "A", Text: "Original feedback"}, {Kind: "thread", ID: "T"}}
	h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number))
	h.ok(h.eng.ReviewReworkWith(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "comments", "rev", comments, flow.ReviewOverflow{Entries: overflow, Omitted: unstored}))
	h.clock.advance(time.Second)
	command.CreatedAt = h.clock.Now()
	h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, command))
	h.clock.advance(time.Second)
	command.EntryID, command.CommandID, command.CreatedAt = "unstored", "unstored", h.clock.Now()
	h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, command))
	run := h.claim("example")
	history := h.history(run.RunID)
	if !reflect.DeepEqual(history.Overflow, overflow[1:]) || history.ReviewPages != 2 || history.ReviewComments[0].ID != "A" || history.ReviewComments[1].ID != "unstored" {
		t.Fatal(history)
	}
	actualLeftOffPageOne := len(history.Overflow) + unstored - 1
	if history.ReviewCommentsUnstored != unstored || history.ReviewCommentsOmitted != actualLeftOffPageOne+1 {
		t.Fatal(history)
	}
	h.eng = h.reload()
	if !reflect.DeepEqual(history, h.history(run.RunID)) {
		t.Fatal("claim overflow changed on replay")
	}
}

func TestReviewOverflowDoesNotFollowReplacementPR(t *testing.T) {
	h, sl, _ := reviewCommandHarness(t)
	comments := []flow.ReviewComment{{Kind: "conversation", ID: "first"}}
	overflow := flow.ReviewOverflow{Entries: []flow.ReviewComment{{Kind: "thread", ID: "old-thread"}, {Kind: "conversation", ID: "old-comment"}}, Omitted: 12}
	h.ok(h.eng.PRChangesRequestedWith(ctx(), "github", "", sl.ID, "rev", comments, overflow))
	h.ok(h.eng.PROpened(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number+1, "replacement"))
	run := h.claim("example")
	history := h.history(run.RunID)
	if history.ReviewPages != 0 || history.ReviewCommentsUnstored != 0 || len(history.Overflow) != 0 || h.slice(sl.ID).ReviewOverflowPR != nil {
		t.Fatal(history)
	}
	for _, entry := range overflow.Entries {
		res, err := h.eng.Submit(ctx(), "example", "", run.RunID, history.Branch, []flow.ReviewReply{{Comment: entry.ID}})
		wantCode(t, err, flow.CodeInvalid)
		if len(res.Events) != 0 || h.slice(sl.ID).Status != flow.SliceRunning {
			t.Fatal(res)
		}
	}
}

func TestLegacyReworkEventsKeepHistoryJSON(t *testing.T) {
	for _, test := range []struct {
		event, data, trigger, reason, requester string
	}{
		{flow.EvReviewReworkRequested, `{"slice_id":"I1.1","head_sha":"sha-I1.1","trigger":"comments","by":"rev","comments":[{"kind":"thread","id":"T1","text":"Legacy note"}]}`, "comments", "review_comments", ""},
		{flow.EvPRChangesRequested, `{"slice_id":"I1.1","by":"rev","comments":[{"kind":"thread","id":"T1","text":"Legacy note"}]}`, "changes_requested", "changes_requested", "rev"},
	} {
		t.Run(test.event, func(t *testing.T) {
			h, _, _ := reviewCommandHarness(t)
			legacy := flow.Event{ID: "legacy/0", Type: test.event, Data: json.RawMessage(test.data), At: h.clock.Now(), Actor: "github"}
			if _, err := h.store.Append(ctx(), []flow.Event{legacy}); err != nil {
				t.Fatal(err)
			}
			h.eng = h.reload()
			claim := h.claim("example")
			want := fmt.Sprintf(`{"runner_notes":[],"handoff":null,"review_trigger":%q,"rework_by":"rev","review_comments":[{"kind":"thread","id":"T1","author":"","path":"","line":0,"outdated":false,"url":"","created_at":"0001-01-01T00:00:00Z","text":"Legacy note"}],"reason":%q,"rework":true,"rework_reason":%q,"failed_head":"","changes_requested_by":%q,"previous_run":"R1","branch":"metronome/I1.1","pr":{"repo":"acme/app","number":10,"head_sha":"sha-I1.1"},"asks":[],"review_commands":[],"review_commands_omitted":0,"review_comments_omitted":0}`+"\n", test.trigger, test.reason, test.reason, test.requester)
			var before *flow.State
			h.eng.View(func(state *flow.State) { before = state })
			for _, engine := range []*flow.Engine{h.eng, h.reload()} {
				engine.View(func(state *flow.State) {
					if !reflect.DeepEqual(state, before) {
						t.Fatal("legacy rework state changed on replay")
					}
				})
				response := httptest.NewRecorder()
				api.Handler(engine).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/runs/"+claim.RunID+"/history", nil))
				if response.Code != http.StatusOK || response.Body.String() != want {
					t.Fatalf("history changed: %d %s", response.Code, response.Body.String())
				}
			}
		})
	}
}

func TestReviewSettingsMergeAndReplay(t *testing.T) {
	h := newHarness(t, nil)
	trust := "Pat,pat,Sam"
	bots := []string{"Example[bot]", "example"}
	off := false
	quiet := 0
	partial := flow.PartialReviewSettings{Trust: &trust, TrustedBots: &bots, ChangesRequested: &off, QuietSeconds: &quiet}
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", partial))
	if result := h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", partial)); len(result.Events) != 0 {
		t.Fatal(result)
	}
	h.eng = h.reload()
	h.eng.View(func(state *flow.State) {
		settings := state.Workstreams["default"].ReviewSettings()
		if settings.ChangesRequested || settings.QuietSeconds != 0 || settings.Command != "/metronome fix" || settings.Trust != "logins" || !reflect.DeepEqual(settings.Logins, []string{"pat", "sam"}) || !reflect.DeepEqual(settings.TrustedBots, []string{"example"}) {
			t.Fatal(settings)
		}
	})
	invalid := -1
	_, err := h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{QuietSeconds: &invalid})
	wantCode(t, err, flow.CodeInvalid)
	reserved := "logins"
	_, err = h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{Trust: &reserved})
	wantCode(t, err, flow.CodeInvalid)
}

func TestRequiredAIReviewersSettings(t *testing.T) {
	for _, test := range []struct {
		name         string
		values, want []string
	}{
		{"valid", []string{"Acme-Reviewer[bot]"}, []string{"acme-reviewer"}},
		{"whitespace", []string{" acme-reviewer "}, []string{"acme-reviewer"}},
		{"sorted and deduplicated", []string{"b", "a", "A", "a[bot]"}, []string{"a", "b"}},
		{"invalid login", []string{"!bad"}, nil},
		{"empty login", []string{""}, nil},
		{"clear", []string{}, []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings := flow.DefaultReviewSettings()
			settings.RequiredAIReviewers = []string{"previous"}
			got, err := (flow.PartialReviewSettings{RequiredAIReviewers: &test.values}).Merge(settings)
			if test.want == nil {
				wantCode(t, err, flow.CodeInvalid)
			} else if err != nil || !reflect.DeepEqual(got.RequiredAIReviewers, test.want) {
				t.Fatal(got.RequiredAIReviewers, err)
			}
		})
	}
}

func TestFallbackApproversSettings(t *testing.T) {
	for _, test := range []struct {
		name         string
		values, want []string
	}{
		{"sorted identities", []string{"sam@example.com", "pat"}, []string{"pat", "sam@example.com"}},
		{"preserve case and suffix", []string{"pat", "Pat", "example[bot]", "pat"}, []string{"Pat", "example[bot]", "pat"}},
		{"empty identity", []string{""}, nil},
		{"leading whitespace", []string{" pat"}, nil},
		{"trailing whitespace", []string{"pat "}, nil},
		{"control", []string{"pa\tt"}, nil},
		{"actor length limit", []string{strings.Repeat("x", 201)}, nil},
		{"identity length limit", []string{strings.Repeat("x", 257)}, nil},
		{"clear", []string{}, []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings := flow.DefaultReviewSettings()
			settings.FallbackApprovers = []string{"previous"}
			got, err := (flow.PartialReviewSettings{FallbackApprovers: &test.values}).Merge(settings)
			if test.want == nil {
				wantCode(t, err, flow.CodeInvalid)
			} else if err != nil || !reflect.DeepEqual(got.FallbackApprovers, test.want) {
				t.Fatal(got.FallbackApprovers, err)
			}
		})
	}
}

func TestCanApprove(t *testing.T) {
	settings := flow.ReviewSettings{RequiredAIReviewers: []string{"acme-reviewer"}, TrustedBots: []string{"example"}}
	for _, test := range []struct {
		login string
		want  bool
	}{
		{"acme-reviewer", false}, {"Acme-Reviewer", false}, {"acme-reviewer[bot]", false},
		{"EXAMPLE[BOT]", false}, {" example ", false}, {"pat", true}, {"", true},
	} {
		if got := settings.CanApprove(test.login); got != test.want {
			t.Errorf("CanApprove(%q) = %v, want %v", test.login, got, test.want)
		}
		if !flow.DefaultReviewSettings().CanApprove(test.login) {
			t.Errorf("default settings refused %q", test.login)
		}
	}
}

func TestPRApprovedRefusesAIReviewer(t *testing.T) {
	h := newHarness(t, nil)
	reviewers, bots := []string{"acme-reviewer"}, []string{"example"}
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{RequiredAIReviewers: &reviewers, TrustedBots: &bots}))
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("example")
	h.toReview(claim.SliceID)
	head := h.slice(claim.SliceID).PR.HeadSHA
	before, err := h.store.Load(ctx())
	if err != nil {
		t.Fatal(err)
	}
	for _, by := range []string{"acme-reviewer[bot]", "example"} {
		result, err := h.eng.PRApproved(ctx(), "github", "", claim.SliceID, head, by)
		wantCode(t, err, flow.CodeConflict)
		if sl := h.slice(claim.SliceID); len(result.Events) != 0 || sl.Status != flow.SliceInReview || sl.PR.ApprovedSHA != "" {
			t.Fatal(result, sl.Status, sl.PR)
		}
	}
	after, err := h.store.Load(ctx())
	if err != nil || len(after) != len(before) {
		t.Fatalf("event count changed from %d to %d: %v", len(before), len(after), err)
	}
	h.ok(h.eng.PRApproved(ctx(), "github", "", claim.SliceID, head, "rev"))
	if sl := h.slice(claim.SliceID); sl.Status != flow.SliceApproved || sl.PR.ApprovedSHA != head {
		t.Fatal(sl.Status, sl.PR)
	}
}

func TestReviewReplyValidation(t *testing.T) {
	comments := []flow.ReviewComment{{ID: "T1"}}
	for _, replies := range [][]flow.ReviewReply{{{Comment: "T1"}, {Comment: "T1"}}, {{Comment: "unknown"}}, {{}}} {
		wantCode(t, flow.ValidateReplyIDs(replies, comments), flow.CodeInvalid)
	}
	for _, replies := range [][]flow.ReviewReply{
		{{Comment: "T1", Note: strings.Repeat("x", 501)}},
		{{Comment: "T1", Note: "first\nsecond"}},
		{{Comment: "T1", Reason: "first\rsecond"}},
	} {
		wantCode(t, flow.ValidateReplyNotes(replies), flow.CodeInvalid)
	}
}

func TestReplyIDErrorBound(t *testing.T) {
	var replies []flow.ReviewReply
	var tokens []string
	for index := 0; index < 500; index++ {
		prefix := fmt.Sprintf("%03d-", index)
		tail, retained := strings.Repeat("界", 100), strings.Repeat("界", 31)
		if index%2 == 0 {
			tail, retained = strings.Repeat("\"\\", 100), strings.Repeat("\"\\", 23)+"\""
		}
		replies = append(replies, flow.ReviewReply{Comment: prefix + tail})
		tokens = append(tokens, fmt.Sprintf("%q", prefix+retained))
	}
	for _, count := range []int{1, 20, 21, 500} {
		want := "reply does not name a brief comment: " + strings.Join(tokens[:min(count, 20)], ", ")
		if count > 20 {
			want += fmt.Sprintf(" and %d more", count-20)
		}
		err := flow.ValidateReplyIDs(replies[:count])
		wantCode(t, err, flow.CodeInvalid)
		if err.Error() != "invalid: "+want {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if err := flow.ValidateReplyIDs(replies[:1], []flow.ReviewComment{{ID: replies[0].Comment}}); err != nil {
		t.Fatal(err)
	}
}

func TestReplyFooter(t *testing.T) {
	h := newHarness(t, nil)
	set := func(footer string) (flow.Result, error) {
		return h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{ReplyFooter: (*flow.ReplyFooter)(&footer)})
	}
	check := func(want string) {
		t.Helper()
		h.eng.View(func(state *flow.State) {
			if got := state.Workstreams["default"].ReviewSettings().ReplyFooter; got != want {
				t.Fatalf("footer = %q, want %q", got, want)
			}
		})
	}
	check("")
	h.ok(h.eng.CreateWorkstream(ctx(), "pat", "", "example", flow.PartialLimits{}))
	footer := "Written by an agent.\nFor pat."
	h.ok(set(footer))
	if len(h.ok(set(footer)).Events) != 0 {
		t.Fatal("same footer emitted an event")
	}
	h.eng = h.reload()
	check(footer)
	h.eng.View(func(state *flow.State) {
		if state.Workstreams["example"].ReviewSettings().ReplyFooter != "" {
			t.Fatal("footer leaked into another workstream")
		}
	})
	for _, invalid := range []string{
		strings.Repeat("x", 1001), "\xff", "a\rb", "a\tb", "a\x00b", "a\u202eb", "a\u200bb",
		" x", "x ", "\nx", "x\n", "<!--", "-->", "<!-- metronome:reply R1 T1 -->",
		"```", "~~~", "x\n```go", "x\n ~~~", "x\n  ~~~", "a\n   ```", "x\n````\ny",
	} {
		_, err := set(invalid)
		wantCode(t, err, flow.CodeInvalid)
		check(footer)
	}
	for _, valid := range []string{"Inline ```text```", "x\n    ~~~", "x\n``"} {
		h.ok(set(valid))
		check(valid)
	}
	maxFooter := strings.Repeat("é", 500)
	h.ok(set(maxFooter))
	check(maxFooter)
	h.ok(set(""))
	if len(h.ok(set("")).Events) != 0 {
		t.Fatal("clearing empty footer emitted an event")
	}
	h.eng = h.reload()
	check("")
}

func TestPRFooter(t *testing.T) {
	h := newHarness(t, nil)
	footer := flow.ReplyFooter("Written for example.\nBy pat.")
	reply := flow.ReplyFooter("Reply only")
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{PRFooter: &footer, ReplyFooter: &reply}))
	if len(h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{PRFooter: &footer})).Events) != 0 {
		t.Fatal("same footer emitted an event")
	}
	for _, invalid := range []flow.ReplyFooter{"<!--", "\xff", "```", " x", flow.ReplyFooter(strings.Repeat("x", 1001))} {
		_, err := h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{PRFooter: &invalid})
		wantCode(t, err, flow.CodeInvalid)
	}
	h.eng = h.reload()
	h.eng.View(func(state *flow.State) {
		settings := state.Workstreams["default"].ReviewSettings()
		if settings.PRFooter != string(footer) || settings.ReplyFooter != string(reply) {
			t.Fatal(settings)
		}
	})
	cleared := flow.ReplyFooter("")
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{PRFooter: &cleared}))
	h.eng.View(func(state *flow.State) {
		settings := state.Workstreams["default"].ReviewSettings()
		if settings.PRFooter != "" || settings.ReplyFooter != string(reply) {
			t.Fatal(settings)
		}
	})
}

func TestLegacyReviewReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("example")
	h.toReview(claim.SliceID)
	events, err := h.store.Load(ctx())
	if err != nil {
		t.Fatal(err)
	}
	var oldEvent flow.Event
	if err := json.Unmarshal([]byte(`{"id":"legacy-review/0","type":"pr_changes_requested","at":"2026-11-26T09:01:00Z","actor":"github","data":{"slice_id":"I1.1","by":"rev"}}`), &oldEvent); err != nil {
		t.Fatal(err)
	}
	var legacySettings, legacyReplies flow.Event
	if err := json.Unmarshal([]byte(`{"id":"legacy-settings/0","type":"workstream_review_set","at":"2026-11-26T09:01:00Z","actor":"pat","data":{"workstream":"default","settings":{"changes_requested":true,"command":"/metronome fix","quiet_seconds":600,"trust":"auto","trusted_bots":[]}}}`), &legacySettings); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"id":"legacy-replies/0","type":"review_replies_submitted","at":"2026-11-26T09:01:00Z","actor":"pat","data":{"slice_id":"I1.1","run_id":"R1","repo":"acme/app","number":1,"start_head":"old","head":"new","replies":[{"comment":"T1","addressed":true}],"comments":[{"kind":"thread","id":"T1"}]}}`), &legacyReplies); err != nil {
		t.Fatal(err)
	}
	h.store = store.NewMemory()
	if _, err := h.store.Append(ctx(), append(events, legacySettings, legacyReplies, oldEvent)); err != nil {
		t.Fatal(err)
	}
	h.eng = h.reload()
	legacy := h.slice(claim.SliceID)
	if pending := legacy.PendingReplies; len(pending) != 1 || pending[0].Footer != "" {
		t.Fatal(pending)
	}
	if !legacy.ReworkCycle || legacy.CommandTracking != nil || legacy.CommandTrackGen != 0 || len(legacy.ReviewCommands) != 0 {
		t.Fatal(legacy)
	}
	h.eng.View(func(state *flow.State) {
		if !reflect.DeepEqual(state.Workstreams["default"].ReviewSettings(), flow.DefaultReviewSettings()) {
			t.Fatal("legacy workstream defaults changed")
		}
		settings := state.Workstreams["default"].ReviewSettings()
		if settings.TrustedBots == nil || settings.RequiredAIReviewers == nil || settings.FallbackApprovers == nil {
			t.Fatal("legacy review lists must be non-nil")
		}
	})
	enabled := true
	partial := flow.PartialReviewSettings{ChangesRequested: &enabled}
	wantEventTypes(t, h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", partial)), flow.EvWorkstreamReviewSet)
	h.eng.View(func(state *flow.State) {
		ws := state.Workstreams["default"]
		if ws.SourcesForSettings()["review.changes_requested"] != flow.SettingSourceWorkstream || !reflect.DeepEqual(ws.ReviewSettings(), flow.DefaultReviewSettings()) {
			t.Fatal("pin changed the effective review settings or did not become own")
		}
	})
	wantEventTypes(t, h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", partial)))
	rework := h.claim("example")
	history := h.history(rework.RunID)
	if history.ReviewTrigger != "changes_requested" || history.ChangesRequestedBy != "rev" || !history.Rework {
		t.Fatal(history)
	}
	encoded, err := json.Marshal(history)
	if err != nil || !strings.Contains(string(encoded), `"review_comments":[]`) || !strings.Contains(string(encoded), `"review_commands":[]`) || history.ReviewCommandsOmitted != 0 {
		t.Fatal(string(encoded), err)
	}
	_, err = h.eng.Submit(ctx(), "example", "", rework.RunID, "other-branch")
	wantCode(t, err, flow.CodeConflict)
}

func reviewCommandHarness(t *testing.T) (*harness, flow.Slice, flow.RecordedCommand) {
	t.Helper()
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("example")
	h.toReview(claim.SliceID)
	sl := h.slice(claim.SliceID)
	h.clock.advance(time.Minute)
	command := flow.RecordedCommand{Repo: sl.PR.Repo, Number: sl.PR.Number, HistoryCommand: flow.HistoryCommand{
		CommandID: "A", EntryID: "A", Kind: "conversation", Author: "rev", URL: "https://example.com/A", CreatedAt: h.clock.Now(), Text: "Add tests",
	}}
	return h, sl, command
}

func TestReviewCommandRecordValidation(t *testing.T) {
	h, sl, command := reviewCommandHarness(t)
	_, err := h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, command)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ReviewCommandsTracked(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number+1)
	wantCode(t, err, flow.CodeConflict)
	tracked := h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "track", sl.ID, sl.PR.Repo, sl.PR.Number))
	if len(tracked.Events) != 1 || tracked.Events[0].Type != flow.EvReviewCommandsTracked {
		t.Fatal(tracked)
	}
	for _, test := range []struct {
		name string
		edit func(*flow.RecordedCommand)
		code flow.ErrorCode
	}{
		{"wrong PR", func(cmd *flow.RecordedCommand) { cmd.Number++ }, flow.CodeConflict},
		{"floor", func(cmd *flow.RecordedCommand) { cmd.CreatedAt = h.slice(sl.ID).CommandTracking.Since }, flow.CodeConflict},
		{"first seen", func(cmd *flow.RecordedCommand) { cmd.CreatedAt = sl.PR.FirstSeenAt }, flow.CodeConflict},
		{"kind", func(cmd *flow.RecordedCommand) { cmd.Kind = "other" }, flow.CodeInvalid},
		{"oversize", func(cmd *flow.RecordedCommand) { cmd.Text = strings.Repeat("x", 8193) }, flow.CodeInvalid},
		{"bare with text", func(cmd *flow.RecordedCommand) { cmd.Bare = true }, flow.CodeInvalid},
		{"invalid utf8", func(cmd *flow.RecordedCommand) { cmd.Author = "\xff" }, flow.CodeInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			invalid := command
			test.edit(&invalid)
			_, err := h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, invalid)
			wantCode(t, err, test.code)
		})
	}
	recorded := h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "seen", sl.ID, command))
	if len(recorded.Events) != 1 || recorded.Events[0].Type != flow.EvReviewCommandRecorded {
		t.Fatal(recorded)
	}
	_, err = h.eng.ReviewCommandRecorded(ctx(), "github", "other-request", sl.ID, command)
	wantCode(t, err, flow.CodeConflict)
	if duplicate := h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "seen", sl.ID, command)); !duplicate.Duplicate {
		t.Fatal(duplicate)
	}
	after := h.slice(sl.ID)
	if after.Status != sl.Status || after.Rework != sl.Rework || after.RunID != sl.RunID || after.Version != sl.Version ||
		len(after.ReviewCommands) != 1 || after.ReviewCommands[0] != command {
		t.Fatal(after)
	}
	h.eng = h.reload()
	if !reflect.DeepEqual(after, h.slice(sl.ID)) {
		t.Fatal("capture state changed on replay")
	}
	var snapshot flow.Slice
	h.eng.View(func(state *flow.State) { snapshot = state.SliceView(sl.ID) })
	h.ok(h.eng.PRApproved(ctx(), "github", "", sl.ID, sl.PR.HeadSHA, "rev"))
	if snapshot.CommandTracking.Since.IsZero() || snapshot.ReviewCommands[0] != command {
		t.Fatal("approval mutated the board snapshot")
	}
	approved := h.slice(sl.ID)
	if len(approved.ReviewCommands) != 0 || !approved.CommandTracking.Since.IsZero() || !reflect.DeepEqual(approved.CommandTracking.Seen, []string{"A"}) {
		t.Fatal(approved)
	}
	_, err = h.eng.ReviewCommandsTracked(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number)
	wantCode(t, err, flow.CodeConflict)
	h.clock.advance(time.Minute)
	h.newHead(sl.ID, "head-b")
	_, err = h.eng.ReviewCommandsTracked(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number)
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", sl.ID, "head-b", true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "", sl.ID))
	h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "track-again", sl.ID, sl.PR.Repo, sl.PR.Number))
	after = h.slice(sl.ID)
	if !after.CommandTracking.Since.Equal(h.clock.Now()) || after.CommandTrackGen != 2 || !reflect.DeepEqual(after.CommandTracking.Seen, []string{"A"}) {
		t.Fatal(after)
	}
}

func TestRestoredApprovalWithQueuedCommandStartsCommandRework(t *testing.T) {
	for _, scenario := range []string{"queued", "dropped", "parked", "bare"} {
		t.Run(scenario, func(t *testing.T) { testApprovalRecoveryWithCommand(t, scenario) })
	}
}

func testApprovalRecoveryWithCommand(t *testing.T, scenario string) {
	t.Helper()
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claimAndApprove()
	pr := h.slice(id).PR
	reworkEvent := queueApprovalRework(h, id, "after-approval")
	h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", id, pr.Repo, pr.Number))
	if scenario == "dropped" || scenario == "parked" {
		run := h.claim("fixer")
		h.ok(h.eng.ReleaseRun(ctx(), "fixer", "", run.RunID))
		if stalled := h.slice(id); stalled.Status != flow.SliceStalled || !stalled.HoldsExecute || stalled.StalledAt.IsZero() {
			t.Fatal(stalled)
		}
		if scenario == "parked" {
			h.clock.advance(h.cfg.StallTimeout)
			h.ok(h.eng.Tick(ctx()))
			if parked := h.slice(id); parked.Status != flow.SliceQueued || !parked.Front || parked.HoldsReview {
				t.Fatal(parked)
			}
		}
	}
	h.clock.advance(time.Minute)
	command := flow.RecordedCommand{Repo: pr.Repo, Number: pr.Number, HistoryCommand: flow.HistoryCommand{
		CommandID: "A", EntryID: "A", Kind: "conversation", Author: "rev", URL: "https://example.com/A", CreatedAt: h.clock.Now(), Text: "Add tests",
	}}
	if scenario == "bare" {
		command.Bare, command.Text = true, ""
	}
	h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", id, command))
	if queued := h.slice(id); len(queued.ReviewCommands) != 1 || queued.ReviewCommands[0] != command {
		t.Fatalf("queued commands = %+v, want %+v", queued.ReviewCommands, command)
	}
	h.ok(h.eng.ReworkFixedWith(ctx(), "github", "", id, pr.Repo, pr.Number, pr.HeadSHA, "", reworkEvent))
	queued := h.slice(id)
	command.ForRework = true
	if queued.Status != flow.SliceQueued || !queued.Rework || !queued.ReworkCycle || queued.Resume != flow.ResumeReviewCommand || queued.ReworkReason != flow.ResumeReviewCommand ||
		queued.HoldsExecute || !queued.HoldsReview || queued.Front || !queued.StalledAt.IsZero() ||
		queued.ReviewTrigger != "command" || queued.ReworkBy != "rev" || queued.PR.ApprovedSHA != "" || !queued.PR.ChecksGreen || queued.ReworkEvent != "" ||
		!reflect.DeepEqual(queued.ReviewCommands, []flow.RecordedCommand{command}) || !reflect.DeepEqual(queued.CommandTracking.Seen, []string{"A"}) {
		t.Fatalf("queued slice = %+v, PR = %+v, tracking = %+v", queued, queued.PR, queued.CommandTracking)
	}
	_, err := h.eng.ReworkFixedWith(ctx(), "github", "", id, pr.Repo, pr.Number, pr.HeadSHA, "", reworkEvent)
	wantCode(t, err, flow.CodeConflict)
	h.eng = h.reload()
	if !reflect.DeepEqual(queued, h.slice(id)) {
		t.Fatal("command rework after approval recovery did not replay")
	}
	run := h.claim("example")
	wantCommandBrief(t, h, run, command)
	if scenario == "bare" {
		h.ok(h.eng.Submit(ctx(), "example", "", run.RunID, queued.Branch, []flow.ReviewReply{{Comment: command.EntryID, Addressed: true}}))
		if submitted := h.slice(id); len(submitted.PendingReplies) != 1 || len(submitted.ReviewCommands) != 1 {
			t.Fatal(submitted)
		}
	}
}

func wantCommandBrief(t *testing.T, h *harness, claim flow.Claim, command flow.RecordedCommand) {
	t.Helper()
	response := httptest.NewRecorder()
	api.Handler(h.eng).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/runs/"+claim.RunID+"/brief", nil))
	var brief api.Brief
	if err := json.Unmarshal(response.Body.Bytes(), &brief); err != nil || response.Code != http.StatusOK {
		t.Fatalf("brief: %d %s (%v)", response.Code, response.Body, err)
	}
	if !reflect.DeepEqual(brief.History.ReviewCommands, []flow.HistoryCommand{command.HistoryCommand}) || !reflect.DeepEqual(brief.History.ReviewComments, []flow.ReviewComment{command.Entry()}) {
		t.Fatal(brief.History)
	}
}

func TestReviewCommandSurvivesNonCommandRework(t *testing.T) {
	for _, scenario := range []string{"failed checks", "failed checks after run", "base conflict"} {
		t.Run(scenario, func(t *testing.T) {
			h, sl, command := reviewCommandHarness(t)
			h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number))
			head := sl.PR.HeadSHA
			if scenario == "failed checks after run" {
				h.ok(h.eng.PRChangesRequested(ctx(), "github", "", sl.ID, "rev"))
				run := h.claim("example")
				command.CommandID, command.EntryID = "B", "B"
				h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, command))
				h.ok(h.eng.Submit(ctx(), "example", "", run.RunID, sl.Branch))
				head = "head-b"
				h.newHead(sl.ID, head)
				if opened := h.slice(sl.ID); opened.Status != flow.SlicePROpen || !opened.ReworkCycle {
					t.Fatal(opened)
				}
			} else {
				h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, command))
			}
			if scenario == "base conflict" {
				h.ok(h.eng.PRRework(ctx(), "github", "", sl.ID, head, flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
				head = "head-fixed"
			} else {
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", sl.ID, head, false))
			}
			before := h.slice(sl.ID)
			if len(before.ReviewCommands) != 1 || !before.ReviewCommands[0].ForRework {
				t.Fatal(before.ReviewCommands)
			}
			h.ok(h.eng.ReworkFixedWith(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number, head, "", ""))
			after := h.slice(sl.ID)
			if after.Status != flow.SliceInReview || after.ReworkCycle || !reflect.DeepEqual(after.ReviewCommands, []flow.RecordedCommand{command}) {
				t.Fatal(after)
			}
			h.eng = h.reload()
			if !reflect.DeepEqual(after, h.slice(sl.ID)) {
				t.Fatal("surviving command did not replay")
			}
			h.ok(h.eng.ReviewRework(ctx(), "github", "", sl.ID, head, "command", command.Author, []flow.ReviewComment{command.Entry()}))
			wantCommandBrief(t, h, h.claim("example"), command)
		})
	}
}

func TestReviewCommandBriefReservesChangesRequestedBody(t *testing.T) {
	h, sl, command := reviewCommandHarness(t)
	h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number))
	var entries []flow.ReviewComment
	for index := range 99 {
		entries = append(entries, flow.ReviewComment{ID: fmt.Sprintf("N%02d", index), Kind: "conversation", Text: "Review note"})
	}
	body := flow.ReviewComment{ID: "changes/123", Kind: "review", Author: "rev", Text: "Request changes"}
	entries = append(entries, body)
	requestID := fmt.Sprintf("github:%s:%s#%d:review:%s", sl.ID, sl.PR.Repo, sl.PR.Number, body.ID)
	h.ok(h.eng.PRChangesRequested(ctx(), "github", requestID, sl.ID, "rev", entries))
	h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, command))
	history := h.history(h.claim("example").RunID)
	if !reflect.DeepEqual(history.ReviewCommands, []flow.HistoryCommand{command.HistoryCommand}) || history.ReviewCommandsOmitted != 0 ||
		history.ReviewCommentsOmitted != 1 || len(history.ReviewComments) != 100 || history.ReviewComments[0] != command.Entry() || history.ReviewComments[99] != body {
		t.Fatal(history)
	}
}

func TestReviewCommandCarryAndClearing(t *testing.T) {
	for _, closeReason := range []string{flow.CloseReleased, flow.CloseLeaseExpired, flow.CloseFlagged, flow.CloseSubmitted, "merged"} {
		t.Run(closeReason, func(t *testing.T) {
			h, sl, command := reviewCommandHarness(t)
			h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number))
			if closeReason == "merged" {
				h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, command))
				h.ok(h.eng.PRMerged(ctx(), "github", "", sl.ID, "rev"))
				if sl := h.slice(sl.ID); sl.Status != flow.SliceMerged || len(sl.ReviewCommands) != 0 {
					t.Fatal(sl)
				}
				return
			}
			h.ok(h.eng.PRChangesRequested(ctx(), "github", "", sl.ID, "rev"))
			if closeReason == flow.CloseSubmitted {
				command.Bare, command.Text = true, ""
			}
			h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", sl.ID, command))
			claim := h.claim("example")
			if records := h.slice(sl.ID).ReviewCommands; len(records) != 1 || records[0].CarriedBy != claim.RunID {
				t.Fatal(records)
			}
			switch closeReason {
			case flow.CloseReleased:
				h.ok(h.eng.ReleaseRun(ctx(), "example", "", claim.RunID))
			case flow.CloseLeaseExpired:
				h.clock.advance(h.cfg.Lease)
				h.ok(h.eng.Tick(ctx()))
			case flow.CloseFlagged:
				h.ok(h.eng.FlagRun(ctx(), "example", "", claim.RunID, flow.AskAnswer, "Which tests?", ""))
			case flow.CloseSubmitted:
				h.ok(h.eng.Submit(ctx(), "example", "", claim.RunID, sl.Branch))
			}
			after := h.slice(sl.ID)
			if closeReason == flow.CloseSubmitted {
				if len(after.ReviewCommands) != 0 || len(after.PendingReplies) != 0 {
					t.Fatal(after)
				}
			} else if len(after.ReviewCommands) != 1 || after.ReviewCommands[0].CarriedBy != "" {
				t.Fatal(after)
			}
		})
	}
}

func TestApprovalChecksSettings(t *testing.T) {
	tooMany := make([]string, flow.MaxApprovalChecks+1)
	for index := range tooMany {
		tooMany[index] = fmt.Sprintf("gate %d", index)
	}
	for _, test := range []struct {
		name         string
		values, want []string
	}{
		{"exact names in order", []string{"Required review", "Approval count"}, []string{"Required review", "Approval count"}},
		{"case is significant", []string{"Approval count", "approval count"}, []string{"Approval count", "approval count"}},
		{"longest name", []string{strings.Repeat("x", flow.MaxApprovalCheckLength)}, []string{strings.Repeat("x", flow.MaxApprovalCheckLength)}},
		{"empty name", []string{""}, nil},
		{"blank name", []string{"   "}, nil},
		{"surrounding whitespace", []string{" Approval count"}, nil},
		{"control character", []string{"Approval\tcount"}, nil},
		{"duplicate", []string{"Approval count", "Approval count"}, nil},
		{"name too long", []string{strings.Repeat("x", flow.MaxApprovalCheckLength+1)}, nil},
		{"too many", tooMany, nil},
		{"clear", []string{}, []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings := flow.DefaultReviewSettings()
			settings.ApprovalChecks = []string{"previous"}
			got, err := (flow.PartialReviewSettings{ApprovalChecks: &test.values}).Merge(settings)
			if test.want == nil {
				wantCode(t, err, flow.CodeInvalid)
			} else if err != nil || !reflect.DeepEqual(got.ApprovalChecks, test.want) {
				t.Fatal(got.ApprovalChecks, err)
			}
		})
	}
	if checks := flow.DefaultReviewSettings().ApprovalChecks; len(checks) != 0 {
		t.Fatal(checks)
	}
}

func TestApprovalChecksSettingReplays(t *testing.T) {
	h := newHarness(t, nil)
	checks := []string{"Approval count", "Required review"}
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{ApprovalChecks: &checks}))
	h.eng = h.reload()
	h.eng.View(func(state *flow.State) {
		if got := state.Workstreams["default"].ReviewSettings().ApprovalChecks; !slices.Equal(got, checks) {
			t.Fatal(got)
		}
	})
}
