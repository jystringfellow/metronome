package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

var errDispatchStopped = errors.New("failure limit reached")

func (a *app) dispatchCommand(ctx context.Context, args []string) error {
	if a.requestID != "" {
		return usagef("dispatch generates its own request IDs")
	}
	config := instance.DefaultDispatcher()
	fs := newFlags("dispatch")
	fs.IntVar(&config.Concurrency, "concurrency", config.Concurrency, "")
	fs.IntVar(&config.MaxFailures, "max-failures", config.MaxFailures, "")
	fs.StringVar(&config.Idle, "idle", config.Idle, "")
	fs.StringVar(&config.MaxIdle, "max-idle", config.MaxIdle, "")
	var options runOptions
	if err := a.parseRun(fs, &options, args); err != nil {
		return err
	}
	config.Stage, config.Runner, config.Command = options.stage, options.runner, options.args
	config.Assigned = options.assigned
	if err := config.Validate(); err != nil {
		return usagef("%v", err)
	}
	if err := a.resolveRunnerActor(ctx); err != nil {
		return err
	}
	a.out, a.errOut = synchronizedOutputs(a.out, a.errOut)
	if a.auth.source != nil {
		a.auth.source.Log = a.errOut
	}
	signals := make(chan os.Signal, 3)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	return a.dispatchRuns(ctx, config, options, signals)
}

type finishedRun struct {
	id, reason string
	err        error
	closed     bool
}

func (a app) dispatchChild(ctx context.Context, b brief, options runOptions) finishedRun {
	id := b.Claim.RunID
	out := &prefixedOutput{writer: a.out, prefix: id}
	errOut := &prefixedOutput{writer: a.errOut, prefix: id}
	a.out, a.errOut = out, errOut
	a.requestID = ""
	a.group = true
	result, err := a.runClaim(ctx, b, options)
	out.flush()
	errOut.flush()
	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeAttemptTimeout)
	defer cancel()
	var run flow.Run
	if readErr := a.client.Get(read, "/v1/runs/"+id, &run); readErr != nil {
		err = errors.Join(err, readErr)
	}
	reason := run.ClosedReason
	if reason == "" {
		reason = "not known to be closed"
	}
	return finishedRun{id: id, reason: reason, err: err, closed: run.Closed || result.action != ""}
}

func (a app) dispatchRuns(ctx context.Context, config instance.Dispatcher, options runOptions, signals <-chan os.Signal) error {
	a.out, a.errOut = synchronizedOutputs(a.out, a.errOut)
	children, stopChildren := context.WithCancel(ctx)
	defer stopChildren()
	abortClose := make(chan struct{})
	a.abortClose = abortClose
	idle, _ := time.ParseDuration(config.Idle)
	maximum, _ := time.ParseDuration(config.MaxIdle)
	step := idle
	backoff := func() time.Duration {
		delay := max(time.Nanosecond, step/2+time.Duration(a.random()*float64(step-step/2)))
		step += min(step, maximum-step)
		return delay
	}
	finished := make(chan finishedRun, config.Concurrency)
	unconfirmed := map[string]bool{}
	running, failures, interrupts := 0, 0, 0
	reporter := supervise.ReporterFrom(ctx)
	claimHealth := func(summary string) {
		if failures == 0 {
			reporter.Succeeded(summary)
		} else {
			reporter.Ran(summary)
		}
	}
	stopping := false
	var stopErr error
	var delay time.Duration
	complete := func(result finishedRun) {
		running--
		if !result.closed {
			unconfirmed[result.id] = true
		}
		success := result.err == nil && (result.reason == flow.CloseSubmitted || result.reason == flow.CloseProposed || result.reason == flow.CloseFlagged || result.reason == flow.CloseReported)
		if success {
			failures = 0
			reporter.Succeeded(fmt.Sprintf("run %s %s", result.id, result.reason))
			fmt.Fprintf(a.errOut, "metronome dispatch: run %s %s\n", result.id, result.reason)
			return
		}
		failures++
		detail := result.reason
		if result.err != nil {
			detail += ", " + a.redact(result.err.Error())
		}
		failure := fmt.Errorf("run %s failed (%s); %d/%d consecutive failures", result.id, detail, failures, config.MaxFailures)
		reporter.Failed(failure)
		fmt.Fprintf(a.errOut, "metronome dispatch: %v\n", failure)
		if stopping {
			if stopErr == nil {
				stopErr = exitStatus(1)
			}
			return
		}
		if failures >= config.MaxFailures {
			stopping = true
			reporter.Stopped(fmt.Errorf("stopped after %d consecutive failed runs; last: %s (%s); fix the command and restart", failures, result.id, detail))
			fmt.Fprintf(a.errOut, "metronome dispatch: stopped dispatching for runner %s (%s) after %d consecutive failed runs; last: %s (%s); fix the command and start dispatch again\n", options.runner, options.stage, failures, result.id, detail)
			stopErr = errors.Join(errDispatchStopped, exitStatus(1))
			return
		}
		delay = backoff()
	}
	interrupt := func() {
		interrupts++
		stopping = true
		switch interrupts {
		case 1:
			fmt.Fprintf(a.errOut, "metronome dispatch: stopping; waiting for %d running runs; interrupt again to stop them\n", running)
		case 2:
			stopChildren()
		case 3:
			close(abortClose)
		}
	}
	callerDone := ctx.Done()
	requestID := ""
	for {
		if ctx.Err() != nil {
			stopping = true
			callerDone = nil
		}
		select {
		case <-signals:
			interrupt()
			continue
		case result := <-finished:
			complete(result)
			continue
		default:
		}
		if stopping && running == 0 {
			return stopErr
		}
		if stopping || running == config.Concurrency || delay > 0 {
			var waited chan error
			var cancel context.CancelFunc
			if !stopping && delay > 0 {
				var waitCtx context.Context
				waitCtx, cancel = context.WithCancel(ctx)
				waited = make(chan error, 1)
				go func(d time.Duration) { waited <- a.wait(waitCtx, d) }(delay)
				delay = 0
			}
			select {
			case <-callerDone:
				stopping = true
				callerDone = nil
			case <-signals:
				interrupt()
			case result := <-finished:
				complete(result)
			case err := <-waited:
				if err != nil {
					stopping = true
				}
				waited = nil
			}
			if cancel != nil {
				cancel()
				if waited != nil {
					<-waited
				}
			}
			continue
		}
		if requestID == "" {
			if running+len(unconfirmed) >= config.Concurrency {
				for id := range unconfirmed {
					var run flow.Run
					read, cancel := context.WithTimeout(ctx, closeAttemptTimeout)
					err := a.client.Get(read, "/v1/runs/"+id, &run)
					cancel()
					if err == nil && run.Closed {
						delete(unconfirmed, id)
						break
					}
				}
				if running+len(unconfirmed) >= config.Concurrency {
					delay = backoff()
					fmt.Fprintf(a.errOut, "metronome dispatch: waiting %s for tracker confirmation before reusing a slot\n", delay)
				}
				continue
			}
			requestID = "metronome-dispatch-" + rand.Text()
		}
		a.requestID = requestID
		claimCtx, end := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		b, err := a.claimWork(claimCtx, options.stage, options.runner, "", options.workstream, "", options.assigned)
		end()
		if err != nil {
			label := "claim error"
			noWork := false
			var status *api.StatusError
			if b.Claim.RunID != "" {
				if dropErr := a.closeRun(ctx, b.Claim.RunID, "", "brief could not be read"); dropErr != nil {
					unconfirmed[b.Claim.RunID] = true
					err = errors.Join(err, dropErr)
				}
				requestID = ""
			} else {
				switch code := flow.CodeOf(err); code {
				case flow.CodeConflict, flow.CodeNoWork, flow.CodeNoCapacity:
					label = strings.ReplaceAll(string(code), "_", " ")
					requestID = ""
					noWork = true
				default:
					if errors.As(err, &status) && status.Code < 500 {
						reporter.Failed(err)
						stopping = true
						stopErr = err
						continue
					}
				}
			}
			if noWork {
				claimHealth("no work to claim")
			} else {
				reporter.Failed(err)
			}
			delay = backoff()
			fmt.Fprintf(a.errOut, "metronome dispatch: %s (%s); waiting %s\n", label, a.redact(err.Error()), delay)
			continue
		}
		requestID = ""
		step = idle
		running++
		subject := "slice " + b.Claim.SliceID
		if b.Claim.ItemID != "" {
			subject = "item " + b.Claim.ItemID
		}
		claimHealth(fmt.Sprintf("claimed %s as run %s", subject, b.Claim.RunID))
		fmt.Fprintf(a.errOut, "metronome dispatch: run %s claimed %s (%d/%d running)\n", b.Claim.RunID, subject, running, config.Concurrency)
		go func(local app) { finished <- local.dispatchChild(children, b, options) }(a)
	}
}
