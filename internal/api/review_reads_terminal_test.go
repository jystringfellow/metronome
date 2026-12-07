package api

import (
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestReviewReadViewTerminalWork(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	gen := reviewReadGen{repo: "acme/app", number: 7, headSHA: "head", headSeenAt: at}
	notes := newReviewReadStore()
	notes.apply(ReviewReadRequest{SliceID: "I1.1", Parts: []ReviewReadPart{{Part: "activity.comments", Reason: "not reached", Total: 2, Read: 1, ObservedAt: at}}}, gen)
	for _, test := range []struct {
		name    string
		slice   flow.SliceStatus
		item    flow.ItemStatus
		visible bool
	}{
		{"live", flow.SliceInReview, flow.ItemExecuting, true},
		{"dropped slice", flow.SliceDropped, flow.ItemExecuting, false},
		{"dropped parent", flow.SliceInReview, flow.ItemDropped, false},
		{"merged slice", flow.SliceMerged, flow.ItemExecuting, false},
		{"done parent", flow.SliceInReview, flow.ItemDone, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			sl := &flow.Slice{ID: "I1.1", Status: test.slice, PR: &flow.PR{Repo: gen.repo, Number: gen.number, HeadSHA: gen.headSHA, HeadSeenAt: at}}
			note, visible := notes.view(sl, &flow.Item{Status: test.item})
			if visible != test.visible || visible && len(note.Parts) != 1 {
				t.Fatal(note, visible)
			}
		})
	}
}
