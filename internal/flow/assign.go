package flow

import (
	"context"
	"fmt"
	"slices"
)

func (e *Engine) Assign(ctx context.Context, actor, requestID, itemID, runner string) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot assign work")
	}
	return e.executeChecked(ctx, actor, requestID, e.assignmentCheck(itemID, EvItemAssigned, runner), func(d *decider) error {
		it := d.s.Items[itemID]
		if it.Status == ItemDone || it.Status == ItemDropped {
			return fail(CodeConflict, "item %s is %s; only open items can be assigned", it.ID, it.Status)
		}
		if a := it.Assignment; a == nil || a.Runner != runner || a.By != d.actor {
			d.emit(EvItemAssigned, itemAssigned{ItemID: itemID, Runner: runner})
		}
		return nil
	})
}

func (e *Engine) Unassign(ctx context.Context, actor, requestID, itemID string) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot unassign work")
	}
	return e.executeChecked(ctx, actor, requestID, e.assignmentCheck(itemID, EvItemUnassigned, ""), func(d *decider) error {
		it := d.s.Items[itemID]
		if it.Assignment != nil {
			d.emit(EvItemUnassigned, itemRef{ItemID: itemID})
		}
		return nil
	})
}

func (e *Engine) assignmentCheck(itemID, eventType, runner string) commandCheck {
	return commandCheck{
		precheck: func(s *State, actor string) error {
			it := s.Items[itemID]
			if it == nil {
				return errUnknown("item", itemID)
			}
			if eventType == EvItemAssigned && (runner == "" || !ValidIdentity(runner)) {
				return fail(CodeInvalid, "runner must be UTF-8, at most 256 bytes, without controls or surrounding whitespace")
			}
			if actor == "" || !ValidIdentity(actor) {
				return fail(CodeInvalid, "assigner must be UTF-8, at most 256 bytes, without controls or surrounding whitespace")
			}
			if !e.canAssign(s, it, actor) {
				return fail(CodeForbidden, "only the item owner, a workstream owner or an instance operator can change assignment of %s", itemID)
			}
			if err := archivedConflict(s.Workstreams[it.Workstream]); err != nil {
				return err
			}
			return nil
		},
		matchRetry: func(events []Event, actor string) bool {
			return matchesCommandEvent(events, actor, []string{eventType}, func(payload itemRef) bool {
				return payload.ItemID == itemID
			})
		},
	}
}

func (e *Engine) canAssign(s *State, it *Item, actor string) bool {
	if e.cfg.SignIn {
		return canContribute(s, e.cfg, s.Workstreams[it.Workstream], actor)
	}
	if e.cfg.isOperator(actor) || (it.Owner != "" && actor == it.Owner) {
		return true
	}
	ws := s.Workstreams[it.Workstream]
	return ws != nil && slices.Contains(ws.Owners, actor)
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
