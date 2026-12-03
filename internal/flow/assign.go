package flow

import (
	"context"
	"fmt"
)

func (e *Engine) Assign(ctx context.Context, actor, requestID, itemID, runner string) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot assign work")
	}
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		it := d.s.Items[itemID]
		if it == nil {
			return errUnknown("item", itemID)
		}
		if it.Status == ItemDone || it.Status == ItemDropped {
			return fail(CodeConflict, "item %s is %s; only open items can be assigned", it.ID, it.Status)
		}
		if runner == "" || !ValidIdentity(runner) {
			return fail(CodeInvalid, "runner must be UTF-8, at most 256 bytes, without controls or surrounding whitespace")
		}
		if d.actor == "" || !ValidIdentity(d.actor) {
			return fail(CodeInvalid, "assigner must be UTF-8, at most 256 bytes, without controls or surrounding whitespace")
		}
		if a := it.Assignment; a == nil || a.Runner != runner || a.By != d.actor {
			d.emit(EvItemAssigned, itemAssigned{ItemID: itemID, Runner: runner})
		}
		return nil
	})
}

func (e *Engine) Unassign(ctx context.Context, actor, requestID, itemID string) (Result, error) {
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		it := d.s.Items[itemID]
		if it == nil {
			return errUnknown("item", itemID)
		}
		if it.Assignment != nil {
			d.emit(EvItemUnassigned, itemRef{ItemID: itemID})
		}
		return nil
	})
}

func assignmentBlock(it *Item, runner string, assigned bool) string {
	if a := it.Assignment; a != nil {
		if a.Runner != runner {
			return fmt.Sprintf("item %s is assigned to runner %s", it.ID, a.Runner)
		}
	} else if assigned {
		return fmt.Sprintf("item %s is not assigned to runner %s", it.ID, runner)
	}
	return ""
}

func (s *State) claimIdentity(it *Item) (runAs, assignedTo, assignedBy string) {
	if a := it.Assignment; a != nil {
		return a.By, a.Runner, a.By
	}
	return s.Workstreams[it.Workstream].RunAs, "", ""
}
