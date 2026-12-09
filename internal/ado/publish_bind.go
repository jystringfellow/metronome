package ado

import "strings"

// bindSource marks the existing child work item an imported slice was read from, instead of creating a second child.
// This instance's earlier markers on that child, active or retired, are replaced, so a prior generation's child is rebound.
func (p *slicePublisher) bindSource(w sliceWork) error {
	if p.state.Round.RateLimited {
		return p.deferWork(w)
	}
	items, err := p.az.childItems(p.ctx, p.o, w.Source)
	if err != nil {
		if missingChild(err) {
			p.terminal(w, "child_missing")
			return nil
		}
		if p.roundHold(w, err) {
			return p.deferWork(w)
		}
		return p.failedWork(w, "lookup_failed")
	}
	child := items[0]
	if !strings.EqualFold(child.Project, p.o.Project) || !strings.EqualFold(child.Type, p.o.SliceType) || child.Parent != workItemID(w.Ref) {
		p.terminal(w, "marker_elsewhere")
		return nil
	}
	instance := strings.ToLower(p.o.Instance)
	active, _ := w.markers(p.o.Instance)
	var tags []string
	for _, tag := range child.Tags {
		owner, isActive, marker := sliceMarkerOwner(tag)
		if marker && isActive && owner != instance {
			p.terminal(w, "marker_elsewhere")
			return nil
		}
		if marker && owner == instance {
			continue
		}
		tags = append(tags, tag)
	}
	tags = append(tags, active)
	updated, err := p.az.patch(p.ctx, p.o, child, []patchOp{{"add", "/fields/System.Tags", strings.Join(tags, "; ")}}, "")
	if err != nil {
		if missingChild(err) {
			p.terminal(w, "child_missing")
			return nil
		}
		if p.roundHold(w, err) {
			return p.deferWork(w)
		}
		if rejectedMetadata(err) && !conflictStatus(err) {
			p.terminal(w, "child_update_failed")
			return nil
		}
		return p.failedWork(w, "child_update_failed")
	}
	w.ID = child.ID
	w = p.resetFailures(w)
	w.Attempted, w.LookupOnly = false, false
	key := w.key()
	delete(p.state.Ambiguous, key)
	p.state.clearIssue(key, "")
	p.state.bind(w)
	p.state.Pending[key] = w
	if err := p.commit(); err != nil {
		return err
	}
	return p.updateItem(w, updated)
}
