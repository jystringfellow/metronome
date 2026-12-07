package flow_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func ruleAuth(actor string) context.Context {
	return flow.WithAuth(ctx(), "https://example.com", actor+"-subject")
}

func ruleBatch(t *testing.T, eng *flow.Engine) []flow.RulePair {
	t.Helper()
	batch, err := eng.RuleBatch("default", nil, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return batch
}

func TestRuleRequestIDRefusedByBoardSession(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	const actor, issuer, subject, requestID = "acme", "https://issuer.example.com", "acme-subject", "rule-request"
	h.ok(h.eng.AddOwner(ctx(), "operator", "", "default", actor))
	bearer := flow.WithAuth(ctx(), issuer, subject)
	h.ok(h.eng.AddRule(bearer, actor, requestID, "default", flow.RuleSpec{Trigger: flow.EvItemDone}))
	h.ok(h.eng.ShareRule(bearer, actor, "share", "default", "N1"))
	h.ok(h.eng.CopyRule(ruleAuth("sam"), "sam", "copy", "default", "N1"))
	h.ok(h.eng.UnshareRule(bearer, actor, "unshare", "default", "N1"))
	before := h.eng.LastSeq()
	session := flow.WithSessionAuth(ctx(), issuer, subject, "assign-laptop")
	for _, id := range []string{requestID, "share", "copy", "unshare"} {
		_, err := h.eng.Assign(session, actor, id, "I1", "laptop")
		wantCode(t, err, flow.CodeForbidden)
	}
	if h.eng.LastSeq() != before {
		t.Fatal("rule request replay wrote events")
	}
}

func TestRuleCopyMatchesAfterOwnAdd(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	eng := h.eng
	pat, sam := ruleAuth("pat"), ruleAuth("sam")
	raise := func() int64 {
		return h.ok(eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Example question", "pat")).Events[0].Seq
	}
	source := h.ok(eng.AddRule(pat, "pat", "", "default", flow.RuleSpec{Trigger: flow.EvFlagRaised})).Events[0]
	if strings.Contains(string(source.Data), `"copied_from"`) {
		t.Fatal(string(source.Data))
	}
	h.ok(eng.ShareRule(pat, "pat", "", "default", "N1"))
	before := raise()
	copied := h.ok(eng.CopyRule(sam, "sam", "copy", "default", "N1")).Events[0]
	var payload struct {
		Owner      string              `json:"owner"`
		CopiedFrom flow.RuleProvenance `json:"copied_from"`
	}
	wantProvenance := flow.RuleProvenance{RuleID: "N1", Owner: "pat", Seq: source.Seq}
	if err := json.Unmarshal(copied.Data, &payload); err != nil || payload.Owner != "sam" || payload.CopiedFrom != wantProvenance {
		t.Fatal(string(copied.Data), err)
	}
	checkMatches := func(want ...string) {
		t.Helper()
		var got []string
		for _, pair := range ruleBatch(t, eng) {
			got = append(got, pair.Match+":"+pair.Person)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("matches: got %v, want %v", got, want)
		}
	}
	checkMatches(fmt.Sprintf("rule:N1@%d:pat", before))
	h.ok(eng.UnshareRule(pat, "pat", "", "default", "N1"))
	afterUnshare := raise()
	if before >= copied.Seq || copied.Seq >= afterUnshare {
		t.Fatal("incorrect match sequence boundary")
	}
	checkMatches(fmt.Sprintf("rule:N1@%d:pat", before), fmt.Sprintf("rule:N1@%d:pat", afterUnshare), fmt.Sprintf("rule:N2@%d:sam", afterUnshare))
	h.ok(eng.RemoveRule(pat, "pat", "", "default", "N1"))
	afterRemove := raise()
	checkMatches(fmt.Sprintf("rule:N2@%d:sam", afterUnshare), fmt.Sprintf("rule:N2@%d:sam", afterRemove))
	seq := eng.LastSeq()
	retry := h.ok(eng.CopyRule(sam, "sam", "copy", "default", "N1"))
	if !retry.Duplicate || !reflect.DeepEqual(retry.Events, []flow.Event{copied}) || eng.LastSeq() != seq {
		t.Fatal(retry)
	}
}

func TestRuleTriggersAndApprovers(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(2)
	h.approvedItem("I1", 1)
	h.claim("runner")
	h.toReview("I1.1")
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I2"))
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I2", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, "sam"))
	h.ok(h.eng.ApprovePlan(ctx(), "sam", "", "I2", nil))
	for _, trigger := range []string{flow.EvItemDone, flow.EvPRReadyForReview, flow.EvPRChangesRequested, flow.EvFlagRaised} {
		for _, person := range []string{"pat", "rev", "sam"} {
			h.ok(h.eng.AddRule(ruleAuth(person), person, "", "default", flow.RuleSpec{Trigger: trigger, ApproverOnly: true}))
		}
	}
	var events []flow.Event
	add := func(kind, data string) {
		events = append(events, flow.Event{Type: kind, Data: json.RawMessage(data), At: h.clock.Now(), Actor: "example", ID: fmt.Sprintf("example-%d", len(events))})
	}
	add(flow.EvItemDone, `{"item_id":"I1"}`)
	add(flow.EvReleaseDone, `{"item_id":"I2"}`)
	add(flow.EvPRReadyForReview, `{"slice_id":"I1.1"}`)
	add(flow.EvReworkFixed, `{"slice_id":"I1.1"}`)
	add(flow.EvReworkMerged, `{"slice_id":"I1.1"}`)
	add(flow.EvPRChangesRequested, `{"slice_id":"I1.1"}`)
	add(flow.EvReviewReworkRequested, `{"slice_id":"I1.1"}`)
	add(flow.EvFlagRaised, `{"flag_id":"F101","subject":{"kind":"slice","id":"I1.1"}}`)
	add(flow.EvFlagRaised, `{"flag_id":"F102","subject":{"kind":"slice","id":"I2.1"}}`)
	add(flow.EvFlagRaised, `{"flag_id":"F103","subject":{"kind":"item","id":"I2"}}`)
	add(flow.EvFlagRaised, `{"flag_id":"F104","subject":{"kind":"item","id":"I1"}}`)
	add(flow.EvFlagRaised, `{"flag_id":"F105","subject":{"kind":"item","id":"missing"}}`)
	if _, err := h.store.Append(ctx(), events); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, pair := range ruleBatch(t, h.reload()) {
		got = append(got, pair.Event+":"+pair.Trigger+":"+pair.Person+":"+pair.FlagID)
	}
	want := []string{"item_done:item_done:pat:", "release_done:item_done:sam:", "pr_ready_for_review:pr_ready_for_review:rev:",
		"rework_fixed:pr_ready_for_review:rev:", "pr_changes_requested:pr_changes_requested:rev:", "flag_raised:flag_raised:rev:F101",
		"flag_raised:flag_raised:sam:F102", "flag_raised:flag_raised:sam:F103", "flag_raised:flag_raised:pat:F104"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	_, err := h.eng.AddRule(ruleAuth("pat"), "pat", "", "default", flow.RuleSpec{Trigger: "example"})
	wantCode(t, err, flow.CodeInvalid)
}

func TestRuleEventTimeMetadataAfterSendBack(t *testing.T) {
	h := planGateHarness(t, flow.PlanGate{Approval: "never"}, intp(1))
	proposeWithToken(h, claimGatePlan(h))
	open := ruleSQLite(t, h.clock.Now, h.eng.EventsAfter(0, 0)...)
	h.eng = open()
	h.ok(h.eng.AddRule(ruleAuth("pat"), "pat", "", "default", flow.RuleSpec{Trigger: flow.EvFlagRaised, ApproverOnly: true}))
	raised := h.ok(h.eng.RaiseFlag(ctx(), "sam", "", flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, flow.AskAnswer, "Example question", "sam"))
	batch := ruleBatch(t, h.eng)
	if len(batch) != 1 || batch[0].ItemID != "I1" || batch[0].Ref != "ACME-1" || batch[0].SliceID != "I1.1" ||
		batch[0].FlagID == "" || batch[0].Trigger != flow.EvFlagRaised || batch[0].Person != "pat" ||
		!batch[0].Since.Equal(raised.Events[0].At) {
		t.Fatal(batch)
	}
	h.clock.advance(time.Second)
	h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "Split the export"))
	for _, eng := range []*flow.Engine{h.eng, open()} {
		eng.View(func(s *flow.State) {
			if s.Slices["I1.1"] != nil {
				t.Fatal("slice still exists")
			}
		})
		if got := ruleBatch(t, eng); !reflect.DeepEqual(batch, got) {
			t.Fatalf("event-time batch changed: %+v", got)
		}
	}
}

func ruleSQLite(t *testing.T, now func() time.Time, seed ...flow.Event) func() *flow.Engine {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rules.db")
	var db *store.SQLite
	t.Cleanup(func() { _ = db.Close() })
	return func() *flow.Engine {
		t.Helper()
		if db != nil {
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
		var err error
		db, err = store.OpenSQLite(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		if len(seed) > 0 {
			if _, err := db.Append(t.Context(), seed); err != nil {
				t.Fatal(err)
			}
			seed = nil
		}
		eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, now)
		if err != nil {
			t.Fatal(err)
		}
		return eng
	}
}

func TestRuleShareReplaySQLite(t *testing.T) {
	now := newClock().Now
	pat, sam := ruleAuth("pat"), ruleAuth("sam")
	open := ruleSQLite(t, now,
		flow.Event{ID: "legacy-add/0", Type: flow.EvRuleAdded, At: now(), Actor: "pat", Auth: flow.AuthFrom(pat),
			Data: json.RawMessage(`{"workstream":"default","rule_id":"N1","owner":"pat","trigger":"flag_raised","approver_only":true}`)},
		flow.Event{ID: "legacy-copy/0", Type: flow.EvRuleAdded, At: now(), Actor: "sam", Auth: flow.AuthFrom(sam),
			Data: json.RawMessage(`{"workstream":"default","rule_id":"N2","owner":"sam","trigger":"flag_raised","approver_only":true,"copied_from":"N1"}`)},
	)
	eng := open()
	must := (&harness{t: t}).ok
	sourceSeq := eng.EventsAfter(0, 1)[0].Seq
	must(eng.ShareRule(pat, "pat", "share", "default", "N1"))
	must(eng.CopyRule(ruleAuth("lee"), "lee", "copy", "default", "N1"))
	must(eng.ShareRule(sam, "sam", "", "default", "N2"))
	must(eng.UnshareRule(pat, "pat", "unshare", "default", "N1"))
	if result := must(eng.TickRequest(pat, "tick")); len(result.Events) != 0 {
		t.Fatal(result)
	}
	replayed := open()
	assertSameRuleState(t, eng, replayed)
	_, err := replayed.ShareRule(pat, "pat", "tick", "default", "N1")
	wantCode(t, err, flow.CodeForbidden)
	want := flow.RuleProvenance{RuleID: "N1", Owner: "pat", Seq: sourceSeq}
	for _, actor := range []string{"pat", "sam", "lee"} {
		rules, err := replayed.Rules("default", actor, false)
		if err != nil || len(rules) != 1 || rules[0].Shared != (actor == "sam") || !rules[0].ApproverOnly {
			t.Fatal(actor, rules, err)
		}
		if actor == "pat" {
			if rules[0].CopiedFrom != nil || rules[0].CopyCount != 2 {
				t.Fatal(rules)
			}
		} else if rules[0].CopiedFrom == nil || *rules[0].CopiedFrom != want || rules[0].CopyCount != 0 {
			t.Fatal(rules)
		}
	}
	retry := must(replayed.CopyRule(sam, "sam", "legacy-copy", "default", "N1"))
	if !retry.Duplicate || len(retry.Events) != 1 || retry.Events[0].ID != "legacy-copy/0" {
		t.Fatal(retry)
	}
	_, err = replayed.AddRule(sam, "sam", "legacy-copy", "default", flow.RuleSpec{Trigger: flow.EvItemDone})
	wantCode(t, err, flow.CodeForbidden)
}

func TestRuleSQLiteRemovalRetentionAndRecord(t *testing.T) {
	open := ruleSQLite(t, newClock().Now)
	eng := open()
	must := (&harness{t: t}).ok
	must(eng.SyncBacklog(ctx(), "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
	raise := func() flow.Event {
		return must(eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Example question", "pat")).Events[0]
	}
	add := func() {
		must(eng.AddRule(ruleAuth("pat"), "pat", "", "default", flow.RuleSpec{Trigger: flow.EvFlagRaised}))
	}
	remove := func(id string) { must(eng.RemoveRule(ruleAuth("pat"), "pat", "", "default", id)) }
	raise()
	add()
	var second flow.Event
	for index := 0; index < 101; index++ {
		ev := raise()
		if index == 1 {
			second = ev
		}
	}
	firstBatch := ruleBatch(t, eng)
	list, err := eng.Rules("default", "pat", false)
	if err != nil || len(list) != 1 || list[0].Dropped != 1 || list[0].Pending != 100 || len(firstBatch) != 100 ||
		firstBatch[0].Match != fmt.Sprintf("rule:N1@%d", second.Seq) {
		t.Fatal(list, len(firstBatch), err)
	}
	beforeRemove := eng
	eng = open()
	assertSameRuleState(t, beforeRemove, eng)
	carried, err := eng.RuleBatch("default", []string{firstBatch[99].ID, firstBatch[98].ID, firstBatch[99].ID}, 3)
	if err != nil || !slices.Equal(carried, []flow.RulePair{firstBatch[99], firstBatch[98], firstBatch[0]}) {
		t.Fatal(carried, err)
	}
	remove("N1")
	raise()
	if len(ruleBatch(t, eng)) != 0 {
		t.Fatal("removed rule still matches")
	}
	add()
	raise()
	retained := ruleBatch(t, eng)[0]
	remove("N2")
	for index := 3; index <= 21; index++ {
		add()
		remove(fmt.Sprintf("N%d", index))
	}
	afterRemove := eng
	eng = open()
	assertSameRuleState(t, afterRemove, eng)
	pruned := flow.RuleMatchRecord{Match: firstBatch[0].Match, Person: firstBatch[0].Person}
	delivered := flow.RuleMatchRecord{Match: retained.Match, Person: retained.Person}
	request := []flow.RuleMatchRecord{pruned, delivered, pruned, delivered}
	result, err := eng.RecordRuleMatchesNotified(ctx(), "instance", "default", request)
	if err != nil || result.Recorded != 1 || result.Skipped != 1 || len(result.Events) != 1 || result.Events[0].Type != flow.EvRuleMatchesNotified {
		t.Fatal(result, err)
	}
	expected := fmt.Sprintf(`{"matches":[{"match":%q,"person":"pat"}]}`, retained.Match)
	if string(result.Events[0].Data) != expected {
		t.Fatal(string(result.Events[0].Data))
	}
	seq := eng.LastSeq()
	if result, err := eng.RecordRuleMatchesNotified(ctx(), "instance", "default", request); err != nil || len(result.Events) != 0 || result.Skipped != 2 || eng.LastSeq() != seq {
		t.Fatal(result, err)
	}
	if history := eng.EventsAfter(0, 0); slices.ContainsFunc(history, func(event flow.Event) bool { return event.Type == flow.EvWaitsNotified }) {
		t.Fatal("rules recorded a wait")
	}
	live, err := eng.Rules("default", "pat", false)
	if err != nil || len(live) != 0 || len(ruleBatch(t, eng)) != 0 {
		t.Fatal(live, err)
	}
	beforeReload := eng
	eng = open()
	assertSameRuleState(t, beforeReload, eng)
}

func assertSameRuleState(t *testing.T, before, after *flow.Engine) {
	t.Helper()
	before.View(func(left *flow.State) {
		after.View(func(right *flow.State) {
			if !reflect.DeepEqual(left, right) {
				t.Fatal("replayed state differs")
			}
		})
	})
}

func TestRuleBatchBudget(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	for index := 0; index < 12; index++ {
		actor := fmt.Sprintf("%02d%s", index, strings.Repeat("<", 198))
		h.ok(h.eng.AddRule(ruleAuth(actor), actor, "", "default", flow.RuleSpec{Trigger: flow.EvFlagRaised}))
	}
	for range 100 {
		h.ok(h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Example question", "pat"))
	}
	batch := ruleBatch(t, h.eng)
	pairs := make([]flow.RuleMatchRecord, 0, len(batch))
	for _, pair := range batch {
		pairs = append(pairs, flow.RuleMatchRecord{Match: pair.Match, Person: pair.Person})
	}
	body, err := json.Marshal(map[string]any{"matches": pairs})
	if err != nil || len(pairs) < 600 || len(pairs) >= 1000 || len(body) > flow.NotifyRecordBudget || len(body) < flow.NotifyRecordBudget-2000 {
		t.Fatal(len(pairs), len(body), err)
	}
}

func TestRuleWorkstreamRetentionAndPairLimit(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	const workstream = "default"
	for index := 1; index <= 201; index++ {
		actor := fmt.Sprintf("example-%d", index)
		h.ok(h.eng.AddRule(ruleAuth(actor), actor, "", workstream, flow.RuleSpec{Trigger: flow.EvFlagRaised}))
	}
	for range 5 {
		h.ok(h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Example question", "pat"))
	}
	batch := ruleBatch(t, h.eng)
	if len(batch) != 1000 {
		t.Fatal(len(batch))
	}
	for index := 1; index <= 201; index++ {
		actor := fmt.Sprintf("example-%d", index)
		h.ok(h.eng.RemoveRule(ruleAuth(actor), actor, "", workstream, fmt.Sprintf("N%d", index)))
	}
	var pairs []flow.RuleMatchRecord
	for _, pair := range batch {
		if pair.Person == "example-1" || pair.Person == "example-2" {
			pairs = append(pairs, flow.RuleMatchRecord{Match: pair.Match, Person: pair.Person})
		}
	}
	result, err := h.eng.RecordRuleMatchesNotified(ctx(), "instance", workstream, pairs)
	if err != nil || result.Recorded == 0 || result.Skipped == 0 || result.Recorded+result.Skipped != len(pairs) {
		t.Fatal(result, err)
	}
}
