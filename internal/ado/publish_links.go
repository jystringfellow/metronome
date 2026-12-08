package ado

import (
	"slices"
	"strconv"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

// bind records w's binding, keeping the predecessor IDs the existing binding owns, so a pending copy never
// overwrites the recorded list.
func (s *publishState) bind(w sliceWork) {
	b := sliceBinding(w)
	if prior, ok := s.Slices[w.key()]; ok {
		b.Predecessors = slices.Clone(prior.Predecessors)
	}
	s.Slices[w.key()] = b
}

// linkWork is the link-only pending work for w: its binding with the desired predecessors and no payload.
func linkWork(w sliceWork) sliceWork {
	l := sliceBinding(w)
	l.Predecessors = nil
	l.After, l.SyncLinks = slices.Clone(w.After), true
	return l
}

// resolveAfter maps w's desired predecessor slices to bound child IDs. A predecessor still queued for creation
// or lookup, or created later in this batch, is deferred; any other unbound predecessor is gone and dropped.
func (p *slicePublisher) resolveAfter(w sliceWork) ([]int, bool) {
	var desired []int
	deferred := false
	for _, id := range w.After {
		key := sliceWork{Ref: w.Ref, SliceID: id, Gen: w.Gen}.key()
		if b, ok := p.state.Slices[key]; ok && b.ID > 0 && b.ID != placeholderChild {
			if b.ID != w.ID && !slices.Contains(desired, b.ID) {
				desired = append(desired, b.ID)
			}
			continue
		}
		_, pending := p.state.Pending[key]
		_, ambiguous := p.state.Ambiguous[key]
		deferred = deferred || pending || ambiguous || p.upcoming[key]
	}
	return desired, deferred
}

// obsolete returns the recorded predecessor IDs that are no longer desired and may still be removed, and reports
// whether any other obsolete ID's removal ADO already refused in this run. A refused ID stays recorded, so
// Metronome keeps owning that link and its link_failed issue stands.
func (p *slicePublisher) obsolete(w sliceWork, desired []int) ([]int, bool) {
	var ids []int
	refused := false
	for _, id := range p.state.Slices[w.key()].Predecessors {
		if slices.Contains(desired, id) {
			continue
		}
		if p.rejectedLinks[linkKey(w.key(), -id)] {
			refused = true
		} else {
			ids = append(ids, id)
		}
	}
	return ids, refused
}

func (p *slicePublisher) setPredecessors(key string, ids []int) {
	b := p.state.Slices[key]
	b.Predecessors = ids
	p.state.Slices[key] = b
}

// linkReady applies link-only pending work whose predecessors all bound during this run, so a link deferred
// behind a predecessor created later in the batch lands in the same run instead of waiting for the next drain.
func (p *slicePublisher) linkReady(completing map[string]bool) error {
	keys := make([]string, 0, len(p.state.Pending))
	for key := range p.state.Pending {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		w, ok := p.state.Pending[key]
		if p.state.Round.RateLimited {
			return nil
		}
		if !ok || !w.SyncLinks || w.ID <= 0 || w.ID == placeholderChild || w.Title != "" || w.State != "" || len(w.Links) > 0 || w.Retire || w.Finalize || completing[w.Ref] || p.failed[key] {
			continue
		}
		if _, deferred := p.resolveAfter(w); deferred {
			continue
		}
		if err := p.apply(w); err != nil {
			return err
		}
		if err := p.commit(); err != nil {
			return err
		}
	}
	return nil
}

func linkKey(key string, id int) string { return key + "/" + strconv.Itoa(id) }

// syncLinks brings the bound child's Metronome-owned Dependency-Reverse links in line with w.After: it removes
// obsolete recorded links first, then adds missing ones, one PATCH per link. Links a person added are never
// removed or recorded. A predecessor that is not bound yet leaves link-only work pending.
func (p *slicePublisher) syncLinks(w sliceWork, item WorkItem) error {
	key := w.key()
	work := linkWork(w)
	desired, deferred := p.resolveAfter(work)
	obsolete, rejected := p.obsolete(work, desired)
	present := slices.Clone(item.Predecessors)
	var toAdd []int
	for _, id := range desired {
		if p.rejectedLinks[linkKey(key, id)] {
			rejected = true
		} else if !slices.Contains(present, id) {
			toAdd = append(toAdd, id)
		}
	}
	if len(obsolete) > 0 || len(toAdd) > 0 {
		if p.state.Round.RateLimited {
			return p.deferWork(work)
		}
		// Fence: keep the link work pending before any PATCH, so a crash leaves it to the next drain.
		p.state.Pending[key] = work
		if err := p.commit(); err != nil {
			return err
		}
	}
	if len(obsolete) > 0 {
		fresh, done, refused, err := p.removeLinks(work, obsolete)
		if err != nil || !done {
			return err
		}
		item, rejected = fresh, rejected || refused
		toAdd = slices.DeleteFunc(toAdd, func(id int) bool { return slices.Contains(item.Predecessors, id) })
	}
	slices.Sort(toAdd)
	for _, id := range toAdd {
		if p.unlinkFailed {
			deferred = true
			continue
		}
		if recorded := p.state.Slices[key].Predecessors; !slices.Contains(recorded, id) {
			p.setPredecessors(key, append(slices.Clone(recorded), id))
			if err := p.commit(); err != nil {
				return err
			}
		}
		updated, err := p.az.patch(p.ctx, p.o, item, []patchOp{{"add", "/relations/-", map[string]string{"rel": dependencyReverse, "url": workItemURL(p.o, id)}}}, "")
		if err != nil {
			stop, runErr := p.linkError(work, err)
			if stop {
				return runErr
			}
			p.rejectedLinks[linkKey(key, id)] = true
			p.setPredecessors(key, slices.DeleteFunc(slices.Clone(p.state.Slices[key].Predecessors), func(v int) bool { return v == id }))
			rejected = true
			continue
		}
		item = updated
	}
	if deferred {
		p.state.Pending[key] = work
	} else {
		delete(p.state.Pending, key)
		if !rejected {
			p.state.clearIssue(key, "link_failed")
		}
	}
	return nil
}

// removeLinks removes the Dependency-Reverse relations to obsolete recorded predecessors after a fresh read, in
// descending relation index order, and forgets the obsolete IDs. It reports done=false when the failure was
// handled by deferring, failing or ending the work, and refused when ADO rejected the removal.
func (p *slicePublisher) removeLinks(work sliceWork, obsolete []int) (WorkItem, bool, bool, error) {
	key := work.key()
	items, err := p.az.childItems(p.ctx, p.o, work.ID)
	if err != nil {
		return WorkItem{}, false, false, p.childReadError(work, err)
	}
	item := items[0]
	// A child moved to another project, retyped or reparented is no longer Metronome's to change.
	if !strings.EqualFold(item.Project, p.o.Project) || !strings.EqualFold(item.Type, p.o.SliceType) || item.Parent != workItemID(work.Ref) {
		p.terminal(work, "marker_elsewhere")
		return WorkItem{}, false, false, nil
	}
	recorded := p.state.Slices[key].Predecessors
	var indexes []int
	for _, rel := range item.Relations {
		if rel.Rel != dependencyReverse {
			continue
		}
		if id, ok := relationTargetID(rel.URL); ok && slices.Contains(obsolete, id) && slices.Contains(recorded, id) && !p.rejectedLinks[linkKey(key, -id)] {
			indexes = append(indexes, rel.Index)
		}
	}
	slices.Sort(indexes)
	slices.Reverse(indexes)
	refused := false
	if len(indexes) > 0 {
		ops := make([]patchOp, 0, len(indexes))
		for _, index := range indexes {
			ops = append(ops, patchOp{"remove", "/relations/" + strconv.Itoa(index), nil})
		}
		updated, err := p.az.patch(p.ctx, p.o, item, ops, "")
		if err != nil {
			stop, runErr := p.linkError(work, err)
			if stop {
				return item, false, false, runErr
			}
			refused = true
			for _, id := range obsolete {
				p.rejectedLinks[linkKey(key, -id)] = true
			}
		} else {
			item = updated
		}
	}
	if !refused {
		p.setPredecessors(key, slices.DeleteFunc(slices.Clone(recorded), func(id int) bool { return slices.Contains(obsolete, id) }))
	}
	return item, true, refused, p.commit()
}

// unlink runs only the removal phase of syncLinks for bound work w, restoring any pending entry afterwards.
func (p *slicePublisher) unlink(w sliceWork) error {
	key := w.key()
	b, ok := p.state.Slices[key]
	if !ok || b.ID <= 0 || b.ID == placeholderChild || len(b.Predecessors) == 0 {
		return nil
	}
	work := linkWork(w)
	work.ID = b.ID
	desired, _ := p.resolveAfter(work)
	obsolete, _ := p.obsolete(work, desired)
	if len(obsolete) == 0 {
		return nil
	}
	prior, hadPending := p.state.Pending[key]
	if hadPending && (prior.Retire || prior.Finalize || prior.ID != b.ID) {
		return nil
	}
	if _, ambiguous := p.state.Ambiguous[key]; ambiguous {
		return nil
	}
	fence := work
	if hadPending {
		fence = prior
		fence.After, fence.SyncLinks = slices.Clone(w.After), true
	}
	p.state.Pending[key] = fence
	if err := p.commit(); err != nil {
		return err
	}
	_, done, _, err := p.removeLinks(fence, obsolete)
	if err != nil {
		return err
	}
	if !done {
		// Persist an ended key at once, so the drain and later records see it gone.
		p.unlinkFailed = true
		return p.commit()
	}
	if hadPending {
		p.state.Pending[key] = prior
	} else {
		delete(p.state.Pending, key)
	}
	return p.commit()
}

// unlinkGroup removes obsolete predecessor links for every bound slice updated at seq before any record of that
// seq adds links, so an amend that reverses an edge never adds the new edge beside the old one.
func (p *slicePublisher) unlinkGroup(records []flow.Transition, seq int64, completing map[string]bool) error {
	for _, r := range records {
		if p.state.Round.RateLimited {
			return nil
		}
		// A superseded record still updates a bound slice, so its removals also run first.
		if r.Seq != seq || r.Transition != flow.TransitionSliceUpdated || p.state.completed(r) || !p.o.mirrored(r) || p.o.AdoptedAway[r.Ref] > r.AdoptedSeq || completing[r.Ref] {
			continue
		}
		w := workFor(r)
		w.After, w.SyncLinks = p.o.predecessors(r), true
		if err := p.unlink(w); err != nil {
			return err
		}
	}
	return nil
}

// linkError handles a failed predecessor link PATCH. It reports stop when the work was deferred, failed for
// retry or ended, and otherwise records link_failed for a non-transient rejection, which neither fails the
// batch nor holds the cursor.
func (p *slicePublisher) linkError(work sliceWork, err error) (bool, error) {
	if missingChild(err) {
		p.terminal(work, "child_missing")
		return true, nil
	}
	if p.roundHold(work, err) {
		return true, p.deferWork(work)
	}
	if transientLinkError(err) {
		return true, p.failedWork(work, "child_update_failed")
	}
	p.state.issue(work, "link_failed", p.notes)
	return false, nil
}

func (p *slicePublisher) childReadError(work sliceWork, err error) error {
	if missingChild(err) {
		p.terminal(work, "child_missing")
		return nil
	}
	if p.roundHold(work, err) {
		return p.deferWork(work)
	}
	if rejectedMetadata(err) {
		p.terminal(work, "child_update_failed")
		return nil
	}
	return p.failedWork(work, "child_update_failed")
}
