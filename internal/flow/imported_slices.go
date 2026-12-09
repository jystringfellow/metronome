package flow

import (
	"fmt"
	"slices"
	"strings"
)

// holdTrackedChildren keeps a new item out while one of its imported child work items is a live item, so that work cannot run twice.
func (d *decider) holdTrackedChildren(items []BacklogItem, known map[string]*Item) map[string]string {
	held := map[string]string{}
	for index, bi := range items {
		if it := known[bi.Ref]; (it != nil && it.Status != ItemShelved) || bi.ClaimedBy != "" || !importedSpecs(bi.Slices) {
			continue
		}
		for _, spec := range bi.Slices {
			child := d.s.itemByRef(spec.SourceRef)
			if child == nil || child.Status == ItemDone || child.Status == ItemDropped {
				continue
			}
			held[bi.Ref] = fmt.Sprintf("child work item %s is already tracked as item %s (%s); finish or drop %s before %s's children are imported as its plan", spec.SourceRef, child.ID, child.Status, child.ID, bi.Ref)
			items[index].ClaimedBy = "tracked child " + spec.SourceRef
			break
		}
	}
	return held
}

// importRefresh reports whether a Ready item's imported plan follows its source children; authored plans keep today's rule.
func importRefresh(it *Item, bi BacklogItem) bool {
	if it.Started != "" || slices.EqualFunc(it.PlannedSlices, bi.Slices, equalSliceSpec) {
		return false
	}
	if importedSpecs(bi.Slices) {
		return len(it.PlannedSlices) == 0 || importedSpecs(it.PlannedSlices)
	}
	return len(bi.Slices) == 0 && importedSpecs(it.PlannedSlices)
}

func sliceStarted(sl *Slice) bool {
	return sl.LastRunID != "" || sl.Status != SliceQueued || sl.PR != nil || sl.Adopted != nil
}

// noteChildEdits reports source child edits for an item whose plan is in flight; they are never applied.
func (d *decider) noteChildEdits(it *Item, bi BacklogItem) {
	bound := map[string]*Slice{}
	for _, id := range it.Slices {
		if sl := d.s.Slices[id]; sl != nil && sl.SourceRef != "" {
			bound[sl.SourceRef] = sl
		}
	}
	if len(bound) == 0 {
		return
	}
	for _, spec := range bi.Slices {
		if spec.SourceRef == "" {
			continue
		}
		sl := bound[spec.SourceRef]
		if sl == nil {
			d.note("%s (%s, %s): child work item %s is not in the plan; intake does not add slices to a plan in flight; amend the plan to add it", it.Ref, it.ID, it.Status, spec.SourceRef)
			continue
		}
		delete(bound, spec.SourceRef)
		if sl.Title == spec.Title && strings.EqualFold(sl.Repo, spec.Repo) && slices.Equal(sl.Criteria, spec.Criteria) && slices.Equal(sl.SourcePRs, spec.PRs) {
			continue
		}
		state := "has not started"
		if sliceStarted(sl) {
			state = "has started"
		}
		d.note("%s (%s, %s): child work item %s changed in the source, but slice %s %s; the edit is reported, not applied; amend the plan to apply it", it.Ref, it.ID, it.Status, spec.SourceRef, sl.ID, state)
	}
	for _, id := range it.Slices {
		if sl := d.s.Slices[id]; sl != nil && sl.SourceRef != "" && bound[sl.SourceRef] == sl {
			d.note("%s (%s, %s): child work item %s of slice %s is no longer an open child in the source; the slice is kept; a person must decide", it.Ref, it.ID, it.Status, sl.SourceRef, sl.ID)
		}
	}
}
