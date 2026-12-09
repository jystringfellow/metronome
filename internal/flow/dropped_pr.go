package flow

import (
	"context"
	"encoding/json"
	"fmt"
)

type DroppedPRObservation struct {
	SliceID string `json:"slice_id"`
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
}

func DroppedPRMergedID(req DroppedPRObservation) string {
	return fmt.Sprintf("github:dropped-pr-merged:%s:%s#%d", req.SliceID, req.Repo, req.Number)
}

func (e *Engine) DroppedPRMerged(ctx context.Context, actor, requestID string, req DroppedPRObservation) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped || HoldsRunToken(actor) {
		return Result{}, fail(CodeForbidden, "run tokens cannot observe dropped PR merges")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	originalID := DroppedPRMergedID(req)
	req.Repo = e.state.CanonicalRepo(req.Repo)
	check := commandCheck{
		precheck: func(s *State, who string) error {
			if who == "" || (!e.cfg.isOperator(who) && who != e.cfg.CriteriaSyncActor) {
				return fail(CodeForbidden, "only an operator or configured GitHub poller can observe dropped PR merges")
			}
			if requestID != originalID {
				return fail(CodeInvalid, "request ID does not match dropped PR observation")
			}
			sl := s.Slices[req.SliceID]
			if sl == nil {
				return errUnknown("slice", req.SliceID)
			}
			if err := archivedConflict(s.Workstreams[sl.Workstream]); err != nil {
				return err
			}
			if sl.Status != SliceDropped || sl.PR == nil || sl.PR.Repo != req.Repo || sl.PR.Number != req.Number {
				return fail(CodeConflict, "slice %s no longer retains this dropped PR", req.SliceID)
			}
			return nil
		},
		matchRetry: func(events []Event, who string) bool {
			if who == "" || (!e.cfg.isOperator(who) && who != e.cfg.CriteriaSyncActor) || requestID != originalID {
				return false
			}
			for _, event := range events {
				if event.Type != EvFlagRaised {
					continue
				}
				var p flagRaised
				if json.Unmarshal(event.Data, &p) == nil && p.DroppedPR != nil {
					p.DroppedPR.Repo = e.state.CanonicalRepo(p.DroppedPR.Repo)
					if *p.DroppedPR == req {
						return true
					}
				}
			}
			return false
		},
	}
	duplicate := false
	res, err := e.executeScoped(ctx, actor, requestID, "", false, proposalOp{}, &check, func(d *decider) error {
		sl := d.s.Slices[req.SliceID]
		if sl.DroppedPRMerged != nil && *sl.DroppedPRMerged == req {
			duplicate = true
			return nil
		}
		it := d.s.Items[sl.ItemID]
		if it.Owner == "" {
			return fail(CodeConflict, "item %s has no owner to reconcile dropped PR %s#%d", it.ID, req.Repo, req.Number)
		}
		d.emit(EvFlagRaised, flagRaised{FlagID: d.nextFlagID(), Subject: Subject{Kind: SubjectItem, ID: it.ID}, Ask: AskDecide, Owner: it.Owner,
			Question: fmt.Sprintf("Item %s: dropped slice %s retained PR %s#%d merged on GitHub despite the drop; reconcile shipped code and any replacement work. The slice remains dropped.", it.ID, sl.ID, req.Repo, req.Number), DroppedPR: &req})
		return nil
	})
	if err == nil {
		res.Duplicate = res.Duplicate || duplicate
	}
	return res, err
}
