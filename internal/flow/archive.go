package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

const EvWorkstreamArchived = "workstream_archived"
const EvWorkstreamUnarchived = "workstream_unarchived"

type archiveOperationKey struct{}

type workstreamArchive struct {
	Workstream   string   `json:"workstream"`
	DroppedItems []string `json:"dropped_items,omitempty"`
}

func archivedConflict(ws *Workstream) error {
	if ws != nil && ws.Archived {
		return fail(CodeConflict, "workstream %s is archived", ws.Name)
	}
	return nil
}

func (e *Engine) ArchiveWorkstream(ctx context.Context, actor, requestID, name string) (Result, error) {
	return e.changeArchive(ctx, actor, requestID, name, true)
}

func (e *Engine) UnarchiveWorkstream(ctx context.Context, actor, requestID, name string) (Result, error) {
	return e.changeArchive(ctx, actor, requestID, name, false)
}

func (e *Engine) changeArchive(ctx context.Context, actor, requestID, name string, archive bool) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped || !e.cfg.isOperator(actor) {
		return Result{}, fail(CodeForbidden, "archiving and unarchiving require an instance operator without a run token")
	}
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	ws := e.state.Workstreams[name]
	if ws == nil {
		return Result{}, errUnknown("workstream", name)
	}
	kind := EvWorkstreamUnarchived
	if archive {
		kind = EvWorkstreamArchived
	}
	ctx = context.WithValue(ctx, archiveOperationKey{}, kind)
	res, err := e.executeScoped(ctx, actor, requestID, name, false, proposalOp{}, nil, func(d *decider) error {
		if ws.Archived == archive {
			if archive {
				return fail(CodeConflict, "workstream %s is already archived", name)
			}
			return fail(CodeConflict, "workstream %s is already active", name)
		}
		p := workstreamArchive{Workstream: name}
		if archive {
			var blockers []string
			if name == DefaultWorkstream {
				blockers = append(blockers, "implicit default workstream")
			}
			if e.cfg.DeclaredWorkstreams[name] {
				blockers = append(blockers, "instance-file declaration")
			}
			if len(ws.Sources) > 0 {
				blockers = append(blockers, "stored sources")
			}
			if len(ws.Dispatchers) > 0 {
				blockers = append(blockers, "stored dispatchers")
			}
			if len(ws.Publishers) > 0 {
				blockers = append(blockers, "stored publishers")
			}
			for _, it := range d.s.Items {
				if it.Workstream != name {
					continue
				}
				switch it.Status {
				case ItemReady, ItemShelved:
					p.DroppedItems = append(p.DroppedItems, it.ID)
				case ItemDone, ItemDropped:
				default:
					blockers = append(blockers, fmt.Sprintf("open work %s (%s)", it.ID, it.Status))
				}
			}
			for _, f := range d.s.Flags {
				if stream, _ := d.s.waitSubject(f.Subject); stream == name && !f.Closed {
					blockers = append(blockers, "open ask "+f.ID)
				}
			}
			for _, proposal := range d.s.AllProposals() {
				if status, _ := d.s.ProposalStatus(proposal, d.now); status == proposalPending {
					if it := d.s.Items[proposal.ItemID]; it != nil && it.Workstream == name {
						blockers = append(blockers, "pending proposal "+proposal.ID)
					}
				}
			}
			if len(blockers) > 0 {
				slices.Sort(blockers)
				return fail(CodeConflict, "cannot archive %s: %s", name, strings.Join(blockers, "; "))
			}
			slices.Sort(p.DroppedItems)
		} else if ws.AdoptLabel != "" {
			for otherName, other := range d.s.Workstreams {
				if otherName != name && !other.Archived && strings.EqualFold(other.AdoptLabel, ws.AdoptLabel) {
					return fail(CodeConflict, "adoption label %q already used by %s", ws.AdoptLabel, otherName)
				}
			}
		}
		d.emit(kind, p)
		return nil
	})
	res, err = checkConditionReplay(res, err, actor, requestID, []string{kind}, func(p workstreamArchive) bool { return p.Workstream == name })
	if err != nil {
		return Result{}, err
	}
	for _, ev := range res.Events {
		if ev.Type == EvWorkstreamArchived {
			var p workstreamArchive
			if err := json.Unmarshal(ev.Data, &p); err != nil {
				return Result{}, err
			}
			res.DroppedItems = slices.Clone(p.DroppedItems)
		}
	}
	return res, nil
}

func (s *State) applyArchive(ev Event) error {
	var p workstreamArchive
	if err := json.Unmarshal(ev.Data, &p); err != nil {
		return err
	}
	ws := s.Workstreams[p.Workstream]
	if ws == nil {
		return errUnknown("workstream", p.Workstream)
	}
	if ev.Type == EvWorkstreamUnarchived {
		ws.Archived, ws.ArchivedAt = false, time.Time{}
		return nil
	}
	for _, id := range p.DroppedItems {
		it := s.Items[id]
		if it == nil || it.Workstream != p.Workstream || (it.Status != ItemReady && it.Status != ItemShelved) {
			return fail(CodeConflict, "invalid archive drop %s", id)
		}
	}
	ws.Archived, ws.ArchivedAt = true, ev.At
	for _, id := range p.DroppedItems {
		it := s.Items[id]
		it.Status, it.ShelvedReason, it.ClaimedBy, it.Front = ItemDropped, "", "", false
		it.resetPRCheck()
	}
	for _, it := range s.Items {
		if it.Workstream == p.Workstream && s.byRef[it.Ref] == it.ID {
			delete(s.byRef, it.Ref)
		}
	}
	return nil
}
