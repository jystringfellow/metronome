package flow

import (
	"context"
	"fmt"
	"time"
)

const (
	EvWorkstreamPlanAutoStartSet = "workstream_plan_auto_start_set"
	PlanAutoStartSetting         = "plan_auto_start"
)

type planAutoStartSet struct {
	Workstream    string `json:"workstream"`
	PlanAutoStart bool   `json:"plan_auto_start"`
}

func (e *Engine) SetPlanAutoStart(ctx context.Context, actor, requestID, workstream string, on bool) (Result, error) {
	return e.manage(ctx, actor, requestID, workstream, func(d *decider, ws *Workstream) error {
		if ws.PlanAutoStart != on {
			d.emit(EvWorkstreamPlanAutoStartSet, planAutoStartSet{workstream, on})
		}
		return nil
	})
}

func (e *Engine) commitThenAutoStart(ctx context.Context, d *decider) (Result, error) {
	res, err := e.commit(ctx, d)
	if err != nil || len(res.Events) == 0 {
		return res, err
	}
	if _, err := e.autoStartPlansLocked(ctx, d.now); err != nil {
		res.Notes = append(res.Notes, fmt.Sprintf("automatic plan start will retry on the next tick: %v", err))
	}
	return res, nil
}

func (e *Engine) autoStartPlansLocked(ctx context.Context, now time.Time) (Result, error) {
	var out Result
	if !e.state.anyPlanAutoStart() {
		return out, nil
	}
	ctx = context.WithValue(ctx, authContextKey{}, (*EventAuth)(nil))
	for range len(e.state.Items) {
		d := e.newDecider(now, SystemActor, "")
		d.holdRelease = ctx.Value(instanceConfigKey{}) == true
		it := d.nextAutoStart()
		if it == nil {
			break
		}
		if err := d.startPlan(ctx, it, "", PlanPreconditions{}, nil, PlanAutoStartSetting); err != nil {
			return out, err
		}
		result, err := e.commit(ctx, d)
		if err != nil {
			return out, err
		}
		out.Events = append(out.Events, result.Events...)
		out.Notes = append(out.Notes, result.Notes...)
	}
	return out, nil
}

func (d *decider) nextAutoStart() *Item {
	for _, it := range d.s.readyItemsByPriority() {
		ws := d.s.Workstreams[it.Workstream]
		if ws == nil || !ws.PlanAutoStart || ws.Archived || d.s.StageUsage(it.Workstream).Plan >= ws.Limits().Plan {
			continue
		}
		if d.autoStartable(it, ws) {
			return it
		}
	}
	return nil
}

func (d *decider) autoStartable(it *Item, ws *Workstream) bool {
	if !it.backlogAuthored() || len(it.PRs) > 0 || len(it.Proposal) > 0 || it.Assignment != nil {
		return false
	}
	if len(d.s.openFlagsFor(Subject{Kind: SubjectItem, ID: it.ID})) > 0 {
		return false
	}
	return !d.cfg.SignIn || canContribute(d.s, d.cfg, ws, it.Owner)
}

func (s *State) anyPlanAutoStart() bool {
	for _, ws := range s.Workstreams {
		if ws.PlanAutoStart && !ws.Archived {
			return true
		}
	}
	return false
}
