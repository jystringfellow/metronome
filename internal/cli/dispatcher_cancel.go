package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
)

var dispatcherCancelTimeout = time.Minute

type cancelAttempt struct {
	done   chan struct{}
	seq    int64
	task   string
	failed bool
}

// dispatcherCancels tracks registered cancel commands so retries and repeated reconciles never cancel a task twice.
type dispatcherCancels struct {
	mu        sync.Mutex
	attempts  map[string]*cancelAttempt
	tasks     map[string]string
	cancelled map[string]bool
}

type remoteTaskObserverKey struct{}

type remoteTaskObserver struct {
	loops            *storedLoops
	workstream, name string
}

func withRemoteTaskObserver(ctx context.Context, observer remoteTaskObserver) context.Context {
	return context.WithValue(ctx, remoteTaskObserverKey{}, observer)
}

func remoteTaskObserverFrom(ctx context.Context) (remoteTaskObserver, bool) {
	observer, ok := ctx.Value(remoteTaskObserverKey{}).(remoteTaskObserver)
	return observer, ok
}

// observe remembers a submitted task reference, which may exist only in memory, and cancels it if an update is pending.
func (o remoteTaskObserver) observe(runID, task string) {
	c := o.loops.cancelState()
	c.mu.Lock()
	c.tasks[runID] = task
	c.mu.Unlock()
	o.loops.startCancels(o.workstream, o.name, 0)
}

func (o remoteTaskObserver) forget(runID string) {
	c := o.loops.cancelState()
	c.mu.Lock()
	delete(c.tasks, runID)
	c.mu.Unlock()
}

// cancelled reports a run whose task this process cancelled or is cancelling, so its end is not a dispatch failure.
func (o remoteTaskObserver) cancelled(runID string) bool {
	c := o.loops.cancelState()
	c.mu.Lock()
	defer c.mu.Unlock()
	attempt := c.attempts[runID]
	if attempt == nil {
		return false
	}
	select {
	case <-attempt.done:
		return c.cancelled[runID]
	default:
		return true
	}
}

func (s *storedLoops) cancelState() *dispatcherCancels {
	s.cancelsOnce.Do(func() {
		s.cancels = &dispatcherCancels{attempts: map[string]*cancelAttempt{}, tasks: map[string]string{}, cancelled: map[string]bool{}}
	})
	return s.cancels
}

type cancelHeld struct {
	open bool
	task string
}

// startCancels launches the old definition's registered cancel command for every open held run with a known task.
// A zero seq uses the staged update's ConfigRevision. It returns the attempts covering held runs.
func (s *storedLoops) startCancels(ws, name string, seq int64) map[string]*cancelAttempt {
	var active flow.DispatcherSpec
	var affected []string
	held := map[string]cancelHeld{}
	s.eng.View(func(st *flow.State) {
		state := st.Workstreams[ws]
		if state == nil || state.Dispatchers[name] == nil || state.Dispatchers[name].Pending == nil {
			return
		}
		stored := state.Dispatchers[name]
		active = stored.DispatcherSpec
		active.Params = maps.Clone(active.Params)
		affected = slices.Clone(stored.Pending.AffectedRuns)
		if seq == 0 {
			seq = stored.ConfigRevision
		}
		for _, id := range affected {
			if run := st.Runs[id]; run != nil {
				held[id] = cancelHeld{open: !run.Closed, task: run.RemoteTask}
			}
		}
	})
	if affected == nil {
		return nil
	}
	cmd, err := s.registry.Resolve(ws, active.Name, "dispatch", active.Command, active.Params)
	if err != nil || len(cmd.Cancel) == 0 {
		return nil
	}
	env, redact := s.loopEnvironment(active.SourceSpec, instance.ResolvedSource{}, cmd, "")
	c := s.cancelState()
	c.mu.Lock()
	defer c.mu.Unlock()
	attempts := map[string]*cancelAttempt{}
	for _, id := range affected {
		run := held[id]
		if prior := c.attempts[id]; prior != nil {
			select {
			case <-prior.done:
				if !prior.failed || prior.seq == seq {
					attempts[id] = prior
					continue
				}
			default:
				attempts[id] = prior
				continue
			}
		}
		task := run.task
		if task == "" {
			task = c.tasks[id]
		}
		if !run.open || task == "" {
			continue
		}
		attempt := &cancelAttempt{done: make(chan struct{}), seq: seq, task: task}
		c.attempts[id] = attempt
		attempts[id] = attempt
		go s.cancelRemoteTask(ws, name, id, attempt, cmd, env, redact)
	}
	return attempts
}

func (s *storedLoops) cancelRemoteTask(ws, name, runID string, attempt *cancelAttempt, cmd instance.RegisteredCommand, params []string, redact func(string) string) {
	defer close(attempt.done)
	label := "stored dispatch " + ws + "/" + name
	err := s.app.runCancelCommand(s.ctx, cmd, params, attempt.task, redact)
	if err != nil && s.ctx.Err() != nil {
		attempt.failed = true
		return
	}
	outcome := flow.DispatcherCancelOutcome{RunID: runID, Task: attempt.task}
	if err != nil {
		outcome.Err = redact(err.Error())
		attempt.failed = true
		fmt.Fprintf(s.app.errOut, "%s: cancel for run %s failed: %s; the run stays open\n", label, runID, outcome.Err)
	} else {
		c := s.cancelState()
		c.mu.Lock()
		c.cancelled[runID] = true
		c.mu.Unlock()
		fmt.Fprintf(s.app.errOut, "%s: cancelled remote task %s for run %s\n", label, redact(attempt.task), runID)
	}
	if _, err := s.eng.CompleteDispatcherCancel(s.ctx, ws, name, []flow.DispatcherCancelOutcome{outcome}); err != nil {
		fmt.Fprintf(s.app.errOut, "%s: could not record cancel for run %s: %s\n", label, runID, redact(err.Error()))
	}
}

// CancelPending is the api.DispatcherCanceller: it waits for the staged runs' cancellations until ctx ends.
func (s *storedLoops) CancelPending(ctx context.Context, staged flow.DispatcherChange, pendingSeq int64) *flow.DispatcherChange {
	attempts := s.startCancels(staged.Workstream, staged.Name, pendingSeq)
wait:
	for _, id := range staged.AffectedRuns {
		attempt := attempts[id]
		if attempt == nil {
			continue
		}
		select {
		case <-attempt.done:
		case <-ctx.Done():
			break wait
		}
	}
	return s.cancelChange(staged.Workstream, staged.Name, slices.Clone(staged.AffectedRuns))
}

func (s *storedLoops) cancelChange(ws, name string, affected []string) *flow.DispatcherChange {
	change := &flow.DispatcherChange{Workstream: ws, Name: name, Outcome: "pending", AffectedRuns: affected, CancelledRuns: []string{}, PendingRuns: []string{}}
	c := s.cancelState()
	c.mu.Lock()
	cancelled := maps.Clone(c.cancelled)
	c.mu.Unlock()
	promoted := false
	s.eng.View(func(st *flow.State) {
		stored := st.Workstreams[ws].Dispatchers[name]
		promoted = stored != nil && stored.Pending == nil
		for _, id := range affected {
			run := st.Runs[id]
			if cancelled[id] && run != nil && run.Closed {
				change.CancelledRuns = append(change.CancelledRuns, id)
			}
			if run == nil || !run.Closed {
				change.PendingRuns = append(change.PendingRuns, id)
			}
		}
	})
	switch {
	case len(change.PendingRuns) != 0 || !promoted:
	case len(change.CancelledRuns) == len(affected):
		change.Outcome = "cancelled"
	default:
		change.Outcome = "applied"
	}
	return change
}

func cancelEnvironment(base, params []string, task string) []string {
	env := slices.DeleteFunc(slices.Clone(base), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return key == "METRONOME_TASK" || key == "METRONOME_RUN_TOKEN" || strings.HasPrefix(key, loopEnvPrefix)
	})
	return append(append(env, params...), "METRONOME_TASK="+task)
}

func (a *app) runCancelCommand(ctx context.Context, registered instance.RegisteredCommand, params []string, task string, redact func(string) string) error {
	ctx, stop := context.WithTimeout(ctx, dispatcherCancelTimeout)
	defer stop()
	argv := registered.Cancel
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	startInOwnGroup(cmd)
	cmd.Cancel = func() error { return signalGroup(cmd, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	base := withoutMetronomeCredentials(githubapp.WithoutAppSettings(a.secretFileEnv(a.withAmbientGitHub(a.inheritedEnviron()))))
	cmd.Env = cancelEnvironment(cleanDispatchEnv(a.extendChildEnv(base), registered.GitHubToken), params, task)
	stderr := &redactingOutput{writer: a.errOut, redact: redact}
	cmd.Stdout, cmd.Stderr = io.Discard, stderr
	err := cmd.Run()
	err = errors.Join(err, stderr.flush())
	if err == nil {
		return nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("cancel command timed out after %s", dispatcherCancelTimeout)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Errorf("cancel command exited %d", exit.ExitCode())
	}
	return fmt.Errorf("cancel command failed: %w", err)
}
