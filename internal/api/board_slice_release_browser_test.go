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

func TestBoardPageSliceReleaseLastSlicePending(t *testing.T) {
	boardBrowserPath(t)
	limits := flow.DefaultConfig().Limits.Stages()
	limits.Release = 5
	snapshot := api.Board{
		Workstreams:  []flow.WorkstreamView{{Name: "example", Limits: limits}},
		LeaseSeconds: 900,
		ReleaseRuns:  []flow.Run{{ID: "R8", ItemID: "I6", ReleaseSlice: "I6.2", RunnerID: "deploy", LeaseUntil: time.Now().Add(10 * time.Minute)}},
		Flags: []flow.Flag{{ID: "F7", Subject: flow.Subject{Kind: flow.SubjectSlice, ID: "I7.2"}, Ask: flow.AskDecide, Owner: "pat",
			Question: "The release of I7.2 stopped; how should it continue?"}},
	}
	for id, status := range map[string]flow.ItemStatus{"I4": flow.ItemExecuting, "I5": flow.ItemReleasing, "I6": flow.ItemReleasing, "I7": flow.ItemExecuting} {
		snapshot.Items = append(snapshot.Items, flow.Item{ID: id, Workstream: "example", Status: status, Title: "Gated item " + id,
			Owner: "pat", HoldsRelease: true, SliceReleaseSlot: true, Slices: []string{id + ".1", id + ".2"},
			ReleaseWait: &flow.ReleaseWait{Kind: "slice", Text: "Waiting on the release of slice " + id + ".2"}})
		snapshot.Slices = append(snapshot.Slices,
			flow.Slice{ID: id + ".1", ItemID: id, Status: flow.SliceMerged, Title: "Prepare"},
			flow.Slice{ID: id + ".2", ItemID: id, Status: flow.SliceMerged, Title: "Publish", Release: true, ReleasePending: true, WaitsOn: []string{id + ".1"}})
	}
	page := openBoardBrowser(t, boardSnapshotServer(t, nil, snapshot))
	for _, step := range []struct{ id, explanation, command, refused string }{
		{"I4", "Claim the release of slice I4.2; its dependents wait on it.", "metronome next --stage release --runner NAME --item I4", ""},
		{"I5", "Claim the release of slice I5.2; its dependents wait on it.", "metronome next --stage release --runner NAME --item I5", ""},
		{"I6", "Release run R8 of slice I6.2 is claimed by deploy.", "", ""},
		{"I7", "Waiting for pat to answer F7.", `metronome answer F7 "ANSWER"`, "--stage release"},
	} {
		section := boardDialogSection("Next step")
		page.open("/items/" + step.id + "?workstream=example")
		page.waitFor(section)
		page.check(fmt.Sprintf(`(%s).querySelector('h3 + p')?.textContent === %q`, section, step.explanation))
		page.check(fmt.Sprintf(`((%s).querySelector('pre code')?.textContent ?? '') === %q`, section, step.command))
		page.check(fmt.Sprintf(`!(%s).innerText.includes('release-done')`, section))
		if step.refused != "" {
			page.check(fmt.Sprintf(`!(%s).innerText.includes(%q)`, section, step.refused))
		}
	}
}
