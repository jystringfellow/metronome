package ado

import (
	"slices"
	"strconv"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

func (s *publishState) bind(w sliceWork) {
	b := sliceBinding(w)
	if prior, ok := s.Slices[w.key()]; ok {
		b.Predecessors = slices.Clone(prior.Predecessors)
	}
	s.Slices[w.key()] = b
}

func linkWork(w sliceWork) sliceWork {
	l := sliceBinding(w)
	l.Predecessors = nil
	l.After, l.SyncLinks = slices.Clone(w.After), true
	return l
}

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
		if _, deferred := p.resolveAfter(w); deferred || p.unlinkPaused[planScope{w.Ref, w.Gen}] {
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

func (p *slicePublisher) syncLinks(w sliceWork, item WorkItem) error {
	key := w.key()
	work := linkWork(w)
	desired, deferred := p.resolveAfter(work)
	obsolete, rejected := p.obsolete(work, desired)
	missing := func(item WorkItem) ([]int, bool) {
		recorded := p.state.Slices[key].Predecessors
		retained := slices.DeleteFunc(slices.Clone(recorded), func(id int) bool {
			return slices.Contains(desired, id) && !slices.Contains(item.Predecessors, id)
		})
		changed := len(retained) != len(recorded)
		if changed {
			p.setPredecessors(key, retained)
		}
		var ids []int
		for _, id := range desired {
			if p.rejectedLinks[linkKey(key, id)] {
				rejected = true
			} else if !slices.Contains(item.Predecessors, id) {
				ids = append(ids, id)
			}
		}
		return ids, changed
	}
	toAdd, cleared := missing(item)
	if len(obsolete) > 0 || len(toAdd) > 0 {
		if p.state.Round.RateLimited {
			return p.deferWork(work)
		}
		// Fence link work before checkpointing stale ownership or issuing a PATCH.
		p.state.Pending[key] = work
		if err := p.commit(); err != nil {
			return err
		}
	}
	if len(obsolete) > 0 {
		fresh, done, refused, err := p.removeLinks(work, obsolete)
		if !done {
			p.pauseUnlink(work)
		}
		if err != nil || !done {
			return err
		}
		item, rejected = fresh, rejected || refused
		var changed bool
		toAdd, changed = missing(item)
		if changed {
			if err := p.commit(); err != nil {
				return err
			}
		}
	}
	slices.Sort(toAdd)
	for _, id := range toAdd {
		if p.unlinkPaused[planScope{w.Ref, w.Gen}] {
			deferred = true
			continue
		}
		candidate := clonePublishState(p.state)
		binding := candidate.Slices[key]
		if !slices.Contains(binding.Predecessors, id) {
			binding.Predecessors = append(binding.Predecessors, id)
			candidate.Slices[key] = binding
		}
		if code := candidate.check(); code != "" {
			return p.saturated(code)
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
		p.setPredecessors(key, binding.Predecessors)
		if err := p.commit(); err != nil {
			return err
		}
	}
	if deferred {
		p.state.Pending[key] = work
	} else {
		delete(p.state.Pending, key)
		if !rejected {
			p.state.clearIssue(key, "link_failed")
		}
	}
	if cleared {
		return p.commit()
	}
	return nil
}

func (p *slicePublisher) removeLinks(work sliceWork, obsolete []int) (WorkItem, bool, bool, error) {
	key := work.key()
	items, err := p.az.childItems(p.ctx, p.o, work.ID)
	if err != nil {
		return WorkItem{}, false, false, p.childReadError(work, err)
	}
	item := items[0]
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
		p.pauseUnlink(w)
		return p.commit()
	}
	if hadPending {
		p.state.Pending[key] = prior
	} else {
		delete(p.state.Pending, key)
	}
	return p.commit()
}

func (p *slicePublisher) pauseUnlink(w sliceWork) {
	if _, pending := p.state.Pending[w.key()]; pending {
		p.unlinkPaused[planScope{w.Ref, w.Gen}] = true
	}
}

func (p *slicePublisher) unlinkGroup(records []flow.Transition, seq int64, completing map[string]bool) error {
	for _, r := range records {
		if p.state.Round.RateLimited {
			return nil
		}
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
