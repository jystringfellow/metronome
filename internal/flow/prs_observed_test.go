package flow_test

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func coveredPRItem() flow.BacklogItem {
	item := sourceItems(1)[0]
	item.Takeover = &flow.Takeover{Assignee: "pat@example.com", State: "Active"}
	item.PRs, item.PRsComplete = []string{"acme/app#12"}, true
	return item
}

func observedPR(ref, state string, at time.Time) flow.PRObservation {
	return flow.PRObservation{Ref: ref, State: state, UpdatedAt: at}
}

func observeItem(h *harness, check int64, observations ...flow.PRObservation) flow.Result {
	h.t.Helper()
	return h.ok(h.eng.ObservePRs(flow.WithLocalLoop(ctx()), "github", "", flow.PRObservationRequest{ItemID: "I1", Check: check, Observations: observations}))
}

func earlierItem(h *harness) flow.Item {
	var item flow.Item
	h.eng.View(func(s *flow.State) { item = s.ItemView("I1") })
	return item
}

func TestPRCoverageLifecycle(t *testing.T) {
	h := newHarness(t, nil)
	item := coveredPRItem()
	for _, invalid := range []flow.BacklogItem{{Ref: item.Ref, Title: item.Title, PRs: item.PRs, PRsComplete: true}, {Ref: item.Ref, Title: item.Title, Takeover: item.Takeover, PRsComplete: true}} {
		_, err := h.eng.IntakeBacklog(ctx(), "pat", "", "", []flow.BacklogItem{invalid})
		wantCode(t, err, flow.CodeInvalid)
	}
	verify := func(result flow.Result, event string, check int64, complete bool) {
		t.Helper()
		wantEventTypes(t, result, event)
		var payload flow.BacklogItem
		if err := json.Unmarshal(result.Events[0].Data, &payload); err != nil || payload.PRsComplete != complete {
			t.Fatal(string(result.Events[0].Data), err)
		}
		live := h.item("I1")
		if live.PRCheck != check || live.PRsComplete != complete || len(live.PRObserved) != 0 || live.PRUnknown {
			t.Fatal(live)
		}
		h.reload().View(func(s *flow.State) {
			if !reflect.DeepEqual(*s.Items["I1"], live) {
				t.Fatal("replay changed item", s.Items["I1"])
			}
		})
	}
	verify(h.intake(item), flow.EvItemAdded, 1, true)
	observeItem(h, 1, observedPR(item.PRs[0], "MERGED", h.clock.Now()))
	item.Title += " records"
	wantEventTypes(t, h.intake(item), flow.EvItemUpdated)
	if got := earlierItem(h); got.PRCheck != 1 || !got.EarlierWork {
		t.Fatal(got)
	}
	item.PRsComplete = false
	verify(h.intake(item), flow.EvItemUpdated, 2, false)
	item.PRsComplete = true
	verify(h.intake(item), flow.EvItemUpdated, 3, true)
	observeItem(h, 3, observedPR(item.PRs[0], "CLOSED", h.clock.Now()))
	item.PRs = []string{"acme/app#13"}
	verify(h.intake(item), flow.EvItemUpdated, 4, true)
	observeItem(h, 4, observedPR(item.PRs[0], "MERGED", h.clock.Now()))
	result := h.intake()
	wantEventTypes(t, result, flow.EvItemShelved)
	if got := earlierItem(h); got.PRCheck != 5 || got.EarlierWork || len(got.PRObserved) != 0 {
		t.Fatal(got)
	}
	verify(h.intake(item), flow.EvItemRestored, 6, true)
}

func TestPRCoverageLegacyReplay(t *testing.T) {
	h := newHarness(t, nil)
	_, err := h.store.Append(ctx(), []flow.Event{{ID: "old", Type: flow.EvItemAdded, At: h.clock.Now(), Actor: "pat",
		Data: json.RawMessage(`{"item_id":"I1","ref":"AB#12","title":"Export","owner":"pat","prs":["acme/app#12"],"takeover":{"assignee":"pat","state":"Active"}}`)}})
	if err != nil {
		t.Fatal(err)
	}
	h.eng = h.reload()
	if item := earlierItem(h); item.PRsComplete || item.EarlierWork || item.PRCheck != 1 {
		t.Fatal(item)
	}
}

func TestPRObservationOrdering(t *testing.T) {
	h := newHarness(t, nil)
	item := coveredPRItem()
	h.intake(item)
	ref := item.PRs[0]
	latest := time.Now()
	old := latest.Add(-time.Minute)
	open := observedPR(ref, "open", latest)
	wantEventTypes(t, observeItem(h, 1, open), flow.EvItemPRsObserved)
	wantEventTypes(t, observeItem(h, 1, open))
	h.eng = h.reload()
	wantEventTypes(t, observeItem(h, 1, open))
	for _, at := range []time.Time{old, latest} {
		wantEventTypes(t, observeItem(h, 1, observedPR(ref, "MERGED", at)))
		if got := earlierItem(h); got.EarlierWork || got.PRObserved[0].State != "OPEN" || got.PRCheck != 1 {
			t.Fatal(got)
		}
	}
	latest = latest.Add(time.Minute)
	terminal := observedPR(ref, "CLOSED", latest)
	wantEventTypes(t, observeItem(h, 1, terminal), flow.EvItemPRsObserved)
	wantEventTypes(t, observeItem(h, 1, terminal))
	if got := earlierItem(h); !got.EarlierWork {
		t.Fatal(got)
	}
	wantEventTypes(t, observeItem(h, 1, observedPR(ref, "DRAFT", latest)), flow.EvItemPRsObserved)
	if got := earlierItem(h); got.EarlierWork || got.PRObserved[0].State != "DRAFT" {
		t.Fatal(got)
	}
	unknown := flow.PRObservationRequest{ItemID: "I1", Check: 1, Unknown: true}
	wantEventTypes(t, h.ok(h.eng.ObservePRs(ctx(), "github", "", unknown)), flow.EvItemPRsObserved)
	unknown.Check++
	wantEventTypes(t, h.ok(h.eng.ObservePRs(ctx(), "github", "", unknown)))
	_, err := h.eng.ObservePRs(ctx(), "github", "", flow.PRObservationRequest{ItemID: "I1", Check: 1, Observations: []flow.PRObservation{terminal}})
	wantCode(t, err, flow.CodeConflict)
	if got := earlierItem(h); got.PRCheck != 2 || !got.PRUnknown || len(got.PRObserved) != 0 || got.EarlierWork {
		t.Fatal(got)
	}
	for _, observations := range [][]flow.PRObservation{nil, {observedPR("acme/app#13", "OPEN", latest)}, {observedPR(ref, "", latest)}, {observedPR(ref, "OPEN", time.Time{})}} {
		_, err := h.eng.ObservePRs(ctx(), "github", "", flow.PRObservationRequest{ItemID: "I1", Check: 2, Observations: observations})
		wantCode(t, err, flow.CodeInvalid)
	}
	replay := func() {
		t.Helper()
		live := earlierItem(h)
		h.eng = h.reload()
		if got := earlierItem(h); !reflect.DeepEqual(live, got) {
			t.Fatal(got, live)
		}
	}
	replay()
	wantEventTypes(t, observeItem(h, 2, terminal), flow.EvItemPRsObserved)
	replay()
}

func TestParkedEarlierWorkNeedsFreshObservation(t *testing.T) {
	h := newHarness(t, nil)
	item := coveredPRItem()
	h.intake(item)
	terminal := observedPR(item.PRs[0], "MERGED", h.clock.Now())
	observeItem(h, 1, terminal)
	wantEventTypes(t, h.ok(h.eng.StartPlan(ctx(), "agent", "", "", "")), flow.EvPlanStarted)
	_, err := h.eng.ObservePRs(ctx(), "github", "", flow.PRObservationRequest{ItemID: "I1", Check: 1, Unknown: true})
	wantCode(t, err, flow.CodeConflict)
	claim := h.ok(h.eng.ClaimPlan(ctx(), "agent", "", "laptop", "", "I1"))
	grant, err := h.eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.eng.ObservePRs(flow.WithRunGrant(ctx(), grant), "agent", "", flow.PRObservationRequest{ItemID: "I1", Check: 1, Unknown: true})
	wantCode(t, err, flow.CodeForbidden)
	h.ok(h.eng.FlagRun(ctx(), "agent", "", grant.RunID, flow.AskAnswer, "Which format?", ""))
	h.clock.advance(h.cfg.AskTimeout)
	h.ok(h.eng.Tick(ctx()))
	if got := earlierItem(h); got.Status != flow.ItemReady || got.PRCheck != 2 || len(got.PRObserved) != 0 || got.EarlierWork {
		t.Fatal(got)
	}
	_, err = h.eng.StartPlan(ctx(), "agent", "", "", "I1")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ClaimPlan(ctx(), "agent", "", "laptop", "", "I1")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ObservePRs(ctx(), "github", "", flow.PRObservationRequest{ItemID: "I1", Check: 1, Observations: []flow.PRObservation{terminal}})
	wantCode(t, err, flow.CodeConflict)
	observeItem(h, 2, terminal)
	wantEventTypes(t, h.ok(h.eng.StartPlan(ctx(), "agent", "", "", "I1")), flow.EvPlanStarted)
}
