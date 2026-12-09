package flow

import (
	"context"
	"slices"

	"github.com/jystringfellow/metronome/internal/identity"
)

func (e *Engine) SetOwner(ctx context.Context, actor, requestID, itemID, owner string) (Result, error) {
	return e.SetOwnerIf(ctx, actor, requestID, itemID, owner, nil)
}

func (e *Engine) SetOwnerIf(ctx context.Context, actor, requestID, itemID, owner string, expected *string) (Result, error) {
	ctx = withPermission(ctx, func(st *State, actor string) error {
		if it := st.Items[itemID]; e.cfg.SignIn && it != nil && !canContribute(st, e.cfg, st.Workstreams[it.Workstream], owner) {
			return fail(CodeForbidden, "new item owner requires a workstream collaborator, owner or operator role")
		}
		return nil
	})
	ctx = e.requirePermission(ctx, "set-owner", Subject{Kind: SubjectItem, ID: itemID}, "")
	res, err := e.execute(ctx, actor, requestID, func(d *decider) error {
		it := d.s.Items[itemID]
		if it == nil {
			return errUnknown("item", itemID)
		}
		if expected != nil && it.Owner != *expected {
			return fail(CodeConflict, "the owner of %s changed: now %s, you confirmed %s", it.ID, it.Owner, *expected)
		}
		if it.Status == ItemDone || it.Status == ItemDropped {
			return fail(CodeConflict, "item %s is %s; only open items can change owner", it.ID, it.Status)
		}
		if owner == "" || !ValidIdentity(owner) {
			return fail(CodeInvalid, "owner must be UTF-8, at most 256 bytes, without controls or surrounding whitespace")
		}
		if d.actor == "" || !ValidIdentity(d.actor) {
			return fail(CodeInvalid, "actor must be UTF-8, at most 256 bytes, without controls or surrounding whitespace")
		}
		if !canActAsItemOwner(d.s, d.cfg, it, d.actor) && !d.cfg.isOperator(d.actor) && !(d.cfg.SignIn && !canContribute(d.s, d.cfg, d.s.Workstreams[it.Workstream], it.Owner) && e.canManage(d.s.Workstreams[it.Workstream], d.actor)) {
			return fail(CodeForbidden, "only the item's owner (%s) or an instance operator can change its owner", it.Owner)
		}
		if owner != it.Owner {
			d.changeOwner(it, owner, false, false)
			if it.SourceOwner != "" && it.SourceOwner != owner {
				d.note("%s (%s): owner %s set in Metronome; the source still names %s; intake keeps %s until the source changes owner", it.Ref, it.ID, owner, it.SourceOwner, owner)
			}
		}
		return nil
	})
	if expected == nil {
		return res, err
	}
	return checkConditionReplay(res, err, actor, requestID, []string{EvItemOwnerChanged}, func(payload itemOwnerChanged) bool {
		return payload.ItemID == itemID && payload.Owner == owner && payload.Previous == *expected && !payload.Source && !payload.Driver
	})
}

func (d *decider) changeOwner(it *Item, owner string, source, driver bool) {
	p := itemOwnerChanged{ItemID: it.ID, Owner: owner, Previous: it.Owner, Source: source, Driver: driver}
	if owner != it.Owner {
		p.Approver = it.Approver != "" && it.Approver == it.Owner
		for _, f := range d.s.Flags {
			if it.IsHandAmendApprovalAsk(f.Subject, f.Ask) {
				continue
			}
			if !f.Closed && !d.closedFlags[f.ID] && f.Owner == it.Owner && d.s.subjectOnItem(f.Subject, it.ID) {
				p.Flags = append(p.Flags, f.ID)
			}
		}
		slices.Sort(p.Flags)
	}
	d.emit(EvItemOwnerChanged, p)
	if len(p.Flags) != 0 {
		for _, proposal := range d.s.AllProposals() {
			if proposal.Status == proposalPending && slices.Contains(p.Flags, proposal.FlagID) {
				d.emit(EvActionClosed, actionClosed{proposalRef: proposal.ref(), Status: proposalStale})
			}
		}
	}
}

func (s *State) subjectOnItem(subject Subject, itemID string) bool {
	switch subject.Kind {
	case SubjectItem:
		return subject.ID == itemID
	case SubjectSlice:
		sl := s.Slices[subject.ID]
		return sl != nil && sl.ItemID == itemID
	default:
		return false
	}
}

func (s *State) applyOwnerChange(p itemOwnerChanged, seq int64) error {
	it := s.Items[p.ItemID]
	if it == nil {
		return errUnknown("item", p.ItemID)
	}
	if it.Owner != p.Previous {
		return fail(CodeConflict, "item %s is owned by %s, not %s", it.ID, it.Owner, p.Previous)
	}
	for _, id := range p.Flags {
		f := s.Flags[id]
		if f == nil {
			return errUnknown("flag", id)
		}
		if f.Closed || f.Owner != p.Previous || !s.subjectOnItem(f.Subject, it.ID) {
			return fail(CodeConflict, "flag %s is not an open ask to %s on item %s", id, p.Previous, it.ID)
		}
	}
	if p.Owner != p.Previous {
		it.PreviousOwner, it.Owner = p.Previous, p.Owner
		it.HandoffID = ""
	}
	if p.Source {
		it.SourceOwner = p.Owner
	}
	it.OwnerFromSource = p.Source
	it.OwnerDriven = it.OwnerDriven || p.Driver
	if p.Approver {
		it.Approver = p.Owner
	}
	if amend := it.Amend; amend != nil && amend.Source != proposalHand && amend.Approver == p.Previous {
		amend.Approver = p.Owner
	}
	for _, id := range p.Flags {
		if p.Owner != p.Previous {
			s.slackAskOwners[id] = append(s.slackAskOwners[id], slackAskOwner{person: p.Owner, seq: seq})
		}
		s.Flags[id].Owner = p.Owner
	}
	return nil
}

func (s *State) applySourceOwnerNormalisation(p itemSourceOwnerNormalised) error {
	it := s.Items[p.ItemID]
	if it == nil {
		return errUnknown("item", p.ItemID)
	}
	if it.SourceOwner != p.Previous || !identity.EqualASCIICase(p.Owner, p.Previous) {
		return fail(CodeConflict, "item %s source owner normalization does not match %s", it.ID, it.SourceOwner)
	}
	it.SourceOwner = p.Owner
	return nil
}
