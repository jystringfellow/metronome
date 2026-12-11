package api_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestBoardPageSliceReleasePending(t *testing.T) {
	boardBrowserPath(t)
	limits := flow.DefaultConfig().Limits.Stages()
	limits.Release = 5
	snapshot := api.Board{
		Workstreams:  []flow.WorkstreamView{{Name: "example", Limits: limits}},
		LeaseSeconds: 900,
		ReleaseRuns:  []flow.Run{{ID: "R9", ItemID: "I3", ReleaseSlice: "I3.1", RunnerID: "deploy", LeaseUntil: time.Now().Add(10 * time.Minute)}},
	}
	for _, id := range []string{"I1", "I2", "I3"} {
		wait := &flow.ReleaseWait{Kind: "slice", Text: "Waiting on the release of slice " + id + ".1"}
		first := flow.Slice{ID: id + ".1", ItemID: id, Status: flow.SliceMerged, Title: "Publish", Release: true, ReleasePending: true}
		if id == "I2" {
			wait, first.Status, first.ReleasePending = nil, flow.SliceApproved, false
		}
		snapshot.Items = append(snapshot.Items, flow.Item{ID: id, Workstream: "example", Status: flow.ItemExecuting, Title: "Gated item " + id,
			Owner: "pat", HoldsRelease: true, SliceReleaseSlot: true, Slices: []string{id + ".1", id + ".2"}, ReleaseWait: wait})
		snapshot.Slices = append(snapshot.Slices, first, flow.Slice{ID: id + ".2", ItemID: id, Status: flow.SliceQueued, Title: "Consume", WaitsOn: []string{id + ".1"}})
	}
	page := openBoardBrowser(t, boardSnapshotServer(t, nil, snapshot))
	page.open("/?workstream=example")
	page.waitFor(`document.querySelector('[data-stage="release"] [data-card][data-kind="item"][data-id="I1"]')`)
	page.check(`document.querySelector('[data-stage="release"] [data-card][data-kind="item"][data-id="I3"]') &&
		!document.querySelector('[data-stage="release"] [data-card][data-id="I2"]')`)
	for _, step := range []struct{ id, explanation, command string }{
		{"I1", "Claim the release of slice I1.1; its dependents wait on it.", "metronome next --stage release --runner NAME --item I1"},
		{"I3", "Release run R9 of slice I3.1 is claimed by deploy.", ""},
	} {
		section := boardDialogSection("Next step")
		page.open("/items/" + step.id + "?workstream=example")
		page.waitFor(section)
		page.check(fmt.Sprintf(`(%s).querySelector('h3 + p')?.textContent === %q`, section, step.explanation))
		page.check(fmt.Sprintf(`((%s).querySelector('pre code')?.textContent ?? '') === %q`, section, step.command))
		page.check(fmt.Sprintf(`!(%s).innerText.includes('release-done')`, section))
	}
}
