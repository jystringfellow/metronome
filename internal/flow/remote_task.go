package flow

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode"
)

type DispatcherRef struct {
	Workstream string `json:"workstream"`
	Name       string `json:"name"`
	Origin     string `json:"origin"`
	Revision   int64  `json:"revision"`
}

type dispatcherKey struct{}

func WithDispatcher(ctx context.Context, ref DispatcherRef) context.Context {
	return context.WithValue(ctx, dispatcherKey{}, ref)
}

func DispatcherFrom(ctx context.Context) *DispatcherRef {
	if ref, ok := ctx.Value(dispatcherKey{}).(DispatcherRef); ok {
		return &ref
	}
	return nil
}

type remoteTaskRecorded struct {
	RunID  string   `json:"run_id"`
	Task   string   `json:"task"`
	Status []string `json:"status"`
}

type RecoverableRun struct {
	DispatchTokensTracked     bool                       `json:"dispatch_tokens_tracked,omitempty"`
	DispatchTokenFingerprints []DispatchTokenFingerprint `json:"dispatch_token_fingerprints,omitempty"`
	RunID                     string                     `json:"run_id"`
	SliceID                   string                     `json:"slice_id"`
	Stage                     string                     `json:"stage,omitempty"`
	Task                      string                     `json:"task"`
	Status                    []string                   `json:"status"`
	LeaseUntil                time.Time                  `json:"lease_until"`
}

func ValidRemoteTask(task string, status []string) bool {
	return task != "" && len(task) <= 256 && !strings.ContainsFunc(task, unicode.IsControl) && len(status) != 0 && !slices.Contains(status, "")
}

func (e *Engine) RecordRemoteTask(ctx context.Context, actor, requestID, runID, task string, status []string) (Result, error) {
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		run := d.s.Runs[runID]
		if run == nil || run.Closed || (run.Stage != "" && run.Stage != "plan" && run.Stage != "release") || run.Claimant != actor || run.RemoteTask != "" || !d.now.Before(run.LeaseUntil) {
			return fail(CodeConflict, "run cannot record a remote task")
		}
		ref := DispatcherFrom(ctx)
		if ref == nil || run.Dispatcher == nil || *ref != *run.Dispatcher || !d.s.currentDispatcher(*ref) {
			return fail(CodeConflict, "dispatcher definition is no longer current")
		}
		if !ValidRemoteTask(task, status) || HoldsRunToken(task) || slices.ContainsFunc(status, HoldsRunToken) {
			return fail(CodeInvalid, "invalid remote task or status command")
		}
		d.emit(EvRemoteTaskRecorded, remoteTaskRecorded{RunID: runID, Task: task, Status: status})
		return nil
	})
}

func (s *State) currentDispatcher(ref DispatcherRef) bool {
	switch ref.Origin {
	case "config":
		return ref.Revision == 0
	case "stored":
		ws := s.Workstreams[ref.Workstream]
		return ws != nil && ws.Dispatchers[ref.Name] != nil && ws.Dispatchers[ref.Name].Revision == ref.Revision
	default:
		return false
	}
}

func (e *Engine) RecoverableRuns(ref DispatcherRef, actor, stage string, now time.Time) []RecoverableRun {
	out := []RecoverableRun{}
	e.View(func(s *State) {
		if !s.currentDispatcher(ref) {
			return
		}
		for _, run := range sortedRuns(s) {
			runStage := run.Stage
			if runStage == "" {
				runStage = "execute"
			}
			if !run.Closed && runStage == stage && run.RemoteTask != "" && run.Dispatcher != nil && *run.Dispatcher == ref && run.Claimant == actor && now.Before(run.LeaseUntil) {
				out = append(out, RecoverableRun{RunID: run.ID, SliceID: run.SliceID, Stage: run.Stage, Task: run.RemoteTask, Status: slices.Clone(run.RemoteStatus), LeaseUntil: run.LeaseUntil, DispatchTokensTracked: run.DispatchTokensTracked, DispatchTokenFingerprints: slices.Clone(run.DispatchTokenFingerprints)})
			}
		}
	})
	return out
}

func (run *Run) remoteTaskNote(reason string) string {
	if run.RemoteTask == "" {
		return ""
	}
	return reason + "; remote task " + run.RemoteTask + " may still be running on the platform"
}

func (d *decider) releaseDispatcherRuns(ws, name string, revision int64, reason string) {
	ref := DispatcherRef{Workstream: ws, Name: name, Origin: "stored", Revision: revision}
	for _, run := range sortedRuns(d.s) {
		if !run.Closed && run.RemoteTask != "" && run.Dispatcher != nil && *run.Dispatcher == ref {
			d.releaseRun(run, "", "", "", run.remoteTaskNote(reason))
		}
	}
}

func confirmedDispatcherTermination(ctx context.Context, run *Run, requested, allowRunGrant bool) bool {
	if !requested {
		return false
	}
	ref := DispatcherFrom(ctx)
	if ref == nil || run.Dispatcher == nil || *ref != *run.Dispatcher {
		return false
	}
	if grant, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped && (!allowRunGrant || grant.RunID != run.ID) {
		return false
	}
	return true
}
