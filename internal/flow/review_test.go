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
	h.ok(h.eng.PRApproved(ctx(), "github", "", claim.SliceID, head, "pat"))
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
	if err != nil || !strings.Contains(string(encoded), `"review_comments":[]`) {
		t.Fatal(string(encoded), err)
	}
	_, err = h.eng.Submit(ctx(), "example", "", rework.RunID, "other-branch")
	wantCode(t, err, flow.CodeConflict)
}
