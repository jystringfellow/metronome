package flow_test

import (
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func TestFiledFlakeUsesOrdinaryReadyRefill(t *testing.T) {
	const body = `Suspected flaky check ci / test (macos-latest): a failed attempt passed on rerun of the same commit on 2 commits since 2026-11-24. Failing tests: TestA, TestA/sub.

Evidence:
- Commit 0000000000000000000000000000000000000002, run 2 attempt 1 failed, attempt 2 passed at 2026-12-01T12:00:02Z: https://example.com/acme/app/actions/runs/2/attempts/1 — failing tests unknown (log unavailable)
- Commit 0000000000000000000000000000000000000001, run 1 attempt 1 failed, attempt 2 passed at 2026-12-01T12:00:02Z: https://example.com/acme/app/actions/runs/1/attempts/1 — failing tests: TestA, TestA/sub

<!-- metronome:flake f1b63d4b089f915d -->`
	created := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)
	items, err := github.IssueBacklog("acme/app", "", []github.Issue{
		{Number: 12, Title: "Flaky check: ci / test (macos-latest)", Body: body, Assignees: []string{"pat"}, Labels: []string{"metronome"}, CreatedAt: created},
		{Number: 2, Title: "Older", Assignees: []string{"pat"}, CreatedAt: created.Add(-time.Hour)},
	}, map[int]float64{2: 10}, "", nil)
	if err != nil || len(items) != 2 || items[1].Ref != "acme/app#12" {
		t.Fatal(items, err)
	}
	t.Run("room", func(t *testing.T) {
		h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Ready, cfg.Limits.ReadyRefillBelow = 2, 2 })
		h.intake(items[:1]...)
		wantEventTypes(t, h.intake(items...), flow.EvItemAdded)
		if item := h.item("I2"); item.Ref != "acme/app#12" || item.Status != flow.ItemReady || item.Rank <= h.item("I1").Rank {
			t.Fatal(item)
		}
	})
	t.Run("full", func(t *testing.T) {
		h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Ready, cfg.Limits.ReadyRefillBelow = 1, 1 })
		h.intake(items[:1]...)
		result := h.intake(items...)
		wantEventTypes(t, result)
		wantNote(t, result, "1 source items wait for Ready room")
	})
}
