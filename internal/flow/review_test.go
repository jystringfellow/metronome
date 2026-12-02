package flow_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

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
	if pending := h.slice(claim.SliceID).PendingReplies; len(pending) != 1 || pending[0].Footer != "" {
		t.Fatal(pending)
	}
	h.eng.View(func(state *flow.State) {
		if !reflect.DeepEqual(state.Workstreams["default"].ReviewSettings(), flow.DefaultReviewSettings()) {
			t.Fatal("legacy workstream defaults changed")
		}
	})
	rework := h.claim("example")
	history := h.history(rework.RunID)
	if history.ReviewTrigger != "changes_requested" || history.ChangesRequestedBy != "rev" || !history.Rework {
		t.Fatal(history)
	}
	encoded, err := json.Marshal(history)
	if err != nil || !strings.Contains(string(encoded), `"review_comments":[]`) {
		t.Fatal(string(encoded), err)
	}
	_, err = h.eng.Submit(ctx(), "example", "", rework.RunID, "other-branch")
	wantCode(t, err, flow.CodeConflict)
}
