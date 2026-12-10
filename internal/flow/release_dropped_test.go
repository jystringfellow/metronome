package flow_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func (h *harness) mergedWithDroppedSibling() {
	h.t.Helper()
	h.backlog(1)
	h.approvedItemAt("I1", 2, 2)
	merged := h.claimAndApprove()
	h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.2", "Refiled as its own issue"))
	h.ok(h.eng.PRMerged(ctx(), "github", "", merged, ""))
	if it := h.item("I1"); it.Status != flow.ItemReleasing || !it.HoldsRelease {
		h.t.Fatal("item with a merged and a dropped slice did not enter Release", it.Status)
	}
}

// unbuildableRelease puts I1 in Release with a merged slice that carries no PR, the shape a release
// brief cannot be built from, then readies I2 for release normally.
func (h *harness) unbuildableRelease() {
	h.t.Helper()
	h.backlog(2)
	h.ok(h.eng.StartPlan(ctx(), "test", "", "", "I1"))
	h.ok(h.eng.ProposePlan(ctx(), "test", "", "I1", []flow.SliceSpec{{Title: "slice 1", Repo: "acme/app", Approvers: []string{"rev"}}}, ""))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", intp(2)))
	if _, err := h.store.Append(ctx(), []flow.Event{
		{ID: "fixture-release-slot-taken", Type: flow.EvReleaseSlotTaken, At: h.clock.Now(), Data: json.RawMessage(`{"item_id":"I1"}`)},
		{ID: "fixture-merged-without-pr", Type: flow.EvPRMerged, At: h.clock.Now(), Data: json.RawMessage(`{"slice_id":"I1.1"}`)},
	}); err != nil {
		h.t.Fatal(err)
	}
	h.eng = h.reload()
	h.approvedItemAt("I2", 1, 2)
	h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
	for _, id := range []string{"I1", "I2"} {
		if it := h.item(id); it.Status != flow.ItemReleasing || !it.HoldsRelease {
			h.t.Fatal(id, "is not releasing", it.Status)
		}
	}
}

func (h *harness) releaseWait(id string) *flow.ReleaseWait {
	var wait *flow.ReleaseWait
	h.eng.View(func(s *flow.State) { wait = s.ItemView(id).ReleaseWait })
	return wait
}

func TestReleaseClaimSkipsDroppedSlices(t *testing.T) {
	h := newHarness(t, nil)
	h.mergedWithDroppedSibling()
	if wait := h.releaseWait("I1"); wait == nil || wait.Kind != "unclaimed" {
		t.Fatal("a dropped slice blocked the release", wait)
	}
	claim, ok := flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "runner"})))
	if !ok || claim.ItemID != "I1" {
		t.Fatal(claim)
	}
}

func TestReleaseSliceIDsExcludeDroppedUnlessAllDropped(t *testing.T) {
	dropped := map[string]bool{"I1.2": true}
	if got := flow.ReleaseSliceIDs([]string{"I1.1", "I1.2", "I1.3"}, func(id string) bool { return dropped[id] }); !reflect.DeepEqual(got, []string{"I1.1", "I1.3"}) {
		t.Fatal(got)
	}
	all := []string{"I1.1", "I1.2"}
	if got := flow.ReleaseSliceIDs(all, func(string) bool { return true }); !reflect.DeepEqual(got, all) {
		t.Fatal(got)
	}
}

func TestReleaseAllSlicesDroppedDropsItem(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItemAt("I1", 2, 2)
	h.claimAndApprove()
	h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.2", ""))
	if it := h.item("I1"); it.Status != flow.ItemReleasing {
		t.Fatal(it.Status)
	}
	result := h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.1", ""))
	wantEventTypes(t, result, flow.EvSliceDropped, flow.EvItemDropped)
	if it := h.item("I1"); it.Status != flow.ItemDropped || it.HoldsRelease || h.releaseWait("I1") != nil {
		t.Fatal(it.Status, it.HoldsRelease)
	}
	seq := h.eng.LastSeq()
	_, err := h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "runner"})
	wantCode(t, err, flow.CodeNoWork)
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "runner", Item: "I1"})
	wantCode(t, err, flow.CodeConflict)
	if h.eng.LastSeq() != seq {
		t.Fatal("refused release claims appended events")
	}
}

func TestReleaseClaimSkipsItemWhoseBriefCannotBeBuilt(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Release = 2 })
	h.unbuildableRelease()
	want := &flow.ReleaseWait{Kind: "blocked", Text: "Release cannot be claimed: release slice I1.1 has no PR"}
	if got := h.releaseWait("I1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("release wait = %+v, want %+v", got, want)
	}
	seq := h.eng.LastSeq()
	_, err := h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "runner", Item: "I1"})
	wantCode(t, err, flow.CodeConflict)
	if !strings.Contains(err.Error(), "item I1 cannot be released: release slice I1.1 has no PR") || h.eng.LastSeq() != seq {
		t.Fatal(err)
	}
	claim, ok := flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "runner"})))
	if !ok || claim.ItemID != "I2" {
		t.Fatal("the unbuildable item blocked the next releasing item", claim)
	}
	if got := h.releaseWait("I1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("release wait after the claim = %+v, want %+v", got, want)
	}
	seq = h.eng.LastSeq()
	for range 3 {
		_, err = h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "runner"})
		wantCode(t, err, flow.CodeNoWork)
	}
	if h.eng.LastSeq() != seq || h.item("I1").ReleaseRunID != "" {
		t.Fatal("retrying an unbuildable release claim recorded a run")
	}
	h.eng.View(func(s *flow.State) {
		for _, run := range s.Runs {
			if run.Stage == "release" && run.ItemID == "I1" {
				t.Fatal("unbuildable release claim created run", run.ID)
			}
		}
	})
}

func TestReleaseDroppedSliceLogReplay(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Release = 2 })
	h.mergedWithDroppedSibling()
	claimData := func(run, item string) json.RawMessage {
		data, err := json.Marshal(map[string]any{"run_id": run, "item_id": item, "runner_id": "runner", "workstream": flow.DefaultWorkstream, "lease_until": h.clock.Now().Add(h.cfg.Lease)})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	// The churn an older build left: each claim of the item opened a release run, and the dispatcher dropped it
	// because the brief could not be read.
	if _, err := h.store.Append(ctx(), []flow.Event{
		{ID: "legacy-release-claimed-1", Type: flow.EvReleaseClaimed, At: h.clock.Now(), Data: claimData("R90", "I1")},
		{ID: "legacy-run-closed-1", Type: flow.EvRunClosed, At: h.clock.Now(), Data: json.RawMessage(`{"run_id":"R90","reason":"released"}`)},
		{ID: "legacy-release-claimed-2", Type: flow.EvReleaseClaimed, At: h.clock.Now(), Data: claimData("R91", "I1")},
		{ID: "legacy-run-closed-2", Type: flow.EvRunClosed, At: h.clock.Now(), Data: json.RawMessage(`{"run_id":"R91","reason":"released"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	snapshot := func(eng *flow.Engine) string {
		var data []byte
		eng.View(func(s *flow.State) {
			view := map[string]any{"items": map[string]flow.Item{}, "slices": map[string]flow.Slice{}, "runs": s.Runs, "usage": s.Usage()}
			for id := range s.Items {
				view["items"].(map[string]flow.Item)[id] = s.ItemView(id)
			}
			for id := range s.Slices {
				view["slices"].(map[string]flow.Slice)[id] = s.SliceView(id)
			}
			var err error
			if data, err = json.Marshal(view); err != nil {
				t.Fatal(err)
			}
		})
		return string(data)
	}
	h.eng = h.reload()
	first := snapshot(h.eng)
	if replayed := snapshot(h.reload()); replayed != first {
		t.Fatalf("replay changed state:\n%s\n%s", first, replayed)
	}
	it := h.item("I1")
	if it.Status != flow.ItemReleasing || !it.HoldsRelease || it.ReleaseRunID != "" || it.ReleaseStalls != 2 {
		t.Fatal(it.Status, it.HoldsRelease, it.ReleaseRunID, it.ReleaseStalls)
	}
	h.eng.View(func(s *flow.State) {
		for _, id := range []string{"R90", "R91"} {
			if run := s.Runs[id]; run == nil || !run.Closed || run.Stage != "release" {
				t.Fatal("legacy release run not replayed", id, run)
			}
		}
	})
	claim, ok := flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "runner", Item: "I1"})))
	if !ok || claim.ItemID != "I1" {
		t.Fatal(claim)
	}
}
