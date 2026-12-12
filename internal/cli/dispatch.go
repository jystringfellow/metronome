package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

var errDispatchStopped = errors.New("failure limit reached")

var dispatchStatusRefresh = 30 * time.Second

func (a *app) dispatchCommand(ctx context.Context, args []string) error {
	if a.requestID != "" {
		return usagef("dispatch generates its own request IDs")
	}
	if len(args) > 0 {
		name, _, _ := strings.Cut(args[0], "=")
		if name == "--profile" || name == "-profile" {
			return a.dispatchProfile(ctx, args)
		}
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
	return a.dispatchRuns(ctx, config, options, signals, nil)
}

func dispatcherOptions(d instance.Dispatcher, workstream string) runOptions {
	options := runOptions{
		githubToken: d.GitHubToken,
		githubLogin: os.Getenv("METRONOME_GITHUB_LOGIN"), args: d.Command, runner: d.Runner, assigned: d.Assigned, workstream: workstream,
		stage: d.Stage, every: d.Interval(), remote: d.Remote, openPR: d.OpenPR, prBase: d.PRBase, draft: d.Draft,
	}
	if d.GitHubLogin != nil {
		options.githubLogin = *d.GitHubLogin
	}
	if d.Remote {
		options.poll = 30 * time.Second
		if d.Poll != "" {
			options.poll, _ = time.ParseDuration(d.Poll)
		}
	}
	return options
}

func (a *app) dispatchProfile(ctx context.Context, args []string) error {
	fs := newFlags("dispatch")
	path := fs.String("profile", "", "")
	if slices.Contains(args, "--") {
		return usagef("--profile FILE cannot be combined with other dispatch options or a command")
	}
	if err := fs.Parse(args); err != nil {
		return usagef("%v", err)
	}
	if fs.NArg() != 0 || *path == "" {
		return usagef("give --profile FILE without other dispatch options or a command")
	}
	profile, err := instance.LoadProfile(*path)
	if err != nil {
		return usagef("%v", err)
	}
	// Children and output redaction share the GitHub App source across stages.
	if err := a.loadGitHubApp(); err != nil {
		return err
	}
	if err := a.resolveRunnerActor(ctx); err != nil {
		return err
	}
	dispatchers := profile.Dispatchers()
	if err := a.checkProfileWorkstreams(ctx, profile, dispatchers); err != nil {
		return err
	}

	a.out, a.errOut = synchronizedOutputs(a.out, a.errOut)
	if a.auth.source != nil {
		a.auth.source.Log = a.errOut
	}
	signals := make(chan os.Signal, 3)
	stageSignals := make([]chan os.Signal, len(dispatchers))
	for i := range stageSignals {
		stageSignals[i] = make(chan os.Signal, cap(signals))
	}
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	stop := make(chan struct{})
	var forwarder sync.WaitGroup
	forwarder.Go(func() {
		for {
			select {
			case <-stop:
				return
			case sig := <-signals:
				for _, stage := range stageSignals {
					select {
					case stage <- sig:
					default:
					}
				}
			}
		}
	})
	defer func() {
		signal.Stop(signals)
		close(stop)
		forwarder.Wait()
	}()

	var stages sync.WaitGroup
	gate := profileGate{ch: make(chan struct{})}
	triggers := make([]stopTrigger, len(dispatchers))
	results := make([]error, len(dispatchers))
	for i, d := range dispatchers {
		stages.Go(func() {
			local := *a
			out := &prefixedOutput{writer: a.out, prefix: d.Stage}
			errOut := &prefixedOutput{writer: a.errOut, prefix: d.Stage}
			local.out, local.errOut = out, errOut
			hooks := stageHooks{drain: gate.ch, admit: gate.admit, stopped: func(trigger stopTrigger) {
				triggers[i] = trigger
				if trigger.self() && profile.ExitOnStageStop() {
					gate.broadcast()
				}
			}}
			err := local.dispatchRuns(ctx, d, dispatcherOptions(d, profile.Workstream(d.Stage)), stageSignals[i], &hooks)
			var status exitStatus
			if err != nil && !errors.As(err, &status) {
				fmt.Fprintf(errOut, "metronome dispatch: %s\n", a.redact(err.Error()))
			}
			out.flush()
			errOut.flush()
			results[i] = err
		})
	}
	stages.Wait()
	code := 0
	summary := make([]string, len(dispatchers))
	for i, d := range dispatchers {
		failed := results[i] != nil
		if failed {
			code = 1
		}
		summary[i] = d.Stage + " " + triggers[i].status(failed)
	}
	fmt.Fprintf(a.errOut, "metronome dispatch: profile exiting %d: %s\n", code, strings.Join(summary, "; "))
	if code != 0 {
		return exitStatus(code)
	}
	return nil
}

func (a *app) checkProfileWorkstreams(ctx context.Context, profile instance.Profile, dispatchers []instance.Dispatcher) error {
	var streams []flow.WorkstreamView
	listed := false
	for _, dispatcher := range dispatchers {
		name := profile.Workstream(dispatcher.Stage)
		if name == "" {
			continue
		}
		if !listed {
			lookup, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := a.client.Get(lookup, "/v1/workstreams", &streams)
			cancel()
			if err != nil {
				return fmt.Errorf("list workstreams: %w", err)
			}
			listed = true
		}
		if !slices.ContainsFunc(streams, func(stream flow.WorkstreamView) bool { return stream.Name == name }) {
			return usagef("stage %s: unknown workstream %q", dispatcher.Stage, name)
		}
	}
	return nil
}

type profileGate struct {
	mu     sync.Mutex
	closed bool
	ch     chan struct{}
}

func (g *profileGate) admit() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.closed
}

func (g *profileGate) broadcast() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.closed {
		g.closed = true
		close(g.ch)
	}
}

type stopKind int

const (
	stopSignal stopKind = iota + 1
	stopCaller
	stopFailureLimit
	stopFatalClaim
	stopDrained
)

type stopTrigger struct {
	kind   stopKind
	detail string
}

func (t stopTrigger) self() bool {
	return t.kind == stopFailureLimit || t.kind == stopFatalClaim
}

func (t stopTrigger) status(failed bool) string {
	var status string
	switch t.kind {
	case stopFailureLimit, stopFatalClaim:
		return "stopped itself (" + t.detail + ")"
	case stopDrained:
		status = "drained (on_stage_stop exit)"
	case stopSignal:
		status = "stopped on signal"
	default:
		status = "stopped (" + t.detail + ")"
	}
	if failed {
		status += " with failures while draining"
	}
	return status
}

type stageHooks struct {
	drain   <-chan struct{}
	admit   func() bool
	stopped func(stopTrigger)
}

func oneLine(text string) string {
	var line strings.Builder
	separator := false
	for _, char := range text {
		switch char {
		case '\r', '\n', '\v', '\f', '\u0085', '\u2028', '\u2029':
			if !separator {
				line.WriteString("; ")
			}
			separator = true
			continue
		}
		separator = false
		if unicode.IsControl(char) {
			char = ' '
		}
		line.WriteRune(char)
	}
	return strings.TrimRight(line.String(), "; ")
}

type finishedRun struct {
	id, reason                           string
	err                                  error
	closed, leftOpen                     bool
	stoppedByServer, supersededCleanExit bool
	stderr, remoteState, remoteReason    string
}

func failureMessages(reporter *supervise.Reporter, redact func(string) string, result finishedRun, failures, maxFailures int) (failing, stopped string) {
	detail := result.reason
	if result.err != nil {
		detail += ", " + redact(result.err.Error())
	}
	baseDetail, lead, prefix, raw := detail, "", "", ""
	if result.remoteState != "" && (result.err == nil || result.err == exitStatus(1)) {
		prefix = "remote task " + result.remoteState + ": "
		baseDetail, lead, raw = result.reason, ", "+prefix, result.remoteReason
	} else if status, ok := result.err.(exitStatus); ok && status > 0 {
		lead, raw = ": ", result.stderr
	}
	withDiagnostic := func(format func(string) string) string {
		budget := min(160-utf8.RuneCountInString(prefix), 300-utf8.RuneCountInString(format(baseDetail))-utf8.RuneCountInString(lead))
		if diagnostic, ok := reporter.Diagnostic(raw, budget); ok {
			message := format(baseDetail + lead + diagnostic)
			if reporter.Shows(message, ": "+diagnostic+")") {
				return message
			}
		}
		return format(detail)
	}
	return withDiagnostic(func(detail string) string {
			return fmt.Sprintf("run %s failed (%s); %d/%d consecutive failures", result.id, detail, failures, maxFailures)
		}), withDiagnostic(func(detail string) string {
			return fmt.Sprintf("stopped after %d consecutive failed runs; last: %s (%s); fix the command and restart", failures, result.id, detail)
		})
}

func (a app) dispatchChild(ctx context.Context, b brief, options runOptions) finishedRun {
	return a.dispatchRun(ctx, b.Claim.RunID, func(local *app) (runResult, error) {
		return local.runClaim(ctx, b, options)
	})
}

func (a app) dispatchRun(ctx context.Context, id string, runChild func(*app) (runResult, error)) finishedRun {
	out := &prefixedOutput{writer: a.out, prefix: id, redact: a.redact}
	errOut := &prefixedOutput{writer: a.errOut, prefix: id, redact: a.redact}
	a.out, a.errOut = out, errOut
	a.requestID = ""
	a.group = true
	result, err := runChild(&a)
	observer, observed := remoteTaskObserverFrom(ctx)
	if observed {
		observer.forget(id)
	}
	flushErr := errors.Join(out.flush(), errOut.flush())
	if flushErr != nil {
		err = errors.Join(err, flushErr)
	}
	if result.stoppedByServer && result.closedReason != "" {
		return finishedRun{id: id, closed: true, reason: result.closedReason, err: err, stoppedByServer: result.wrapperErr == nil && flushErr == nil}
	}
	if result.leftOpen {
		return finishedRun{id: id, leftOpen: true}
	}
	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeAttemptTimeout)
	defer cancel()
	var run flow.Run
	readErr := a.client.Get(read, "/v1/runs/"+escapePathSegment(id), &run)
	if readErr != nil {
		err = errors.Join(err, readErr)
	}
	reason := run.ClosedReason
	if reason == "" {
		reason = "not known to be closed"
	}
	return finishedRun{id: id, reason: reason, err: err, closed: run.Closed || result.action != "",
		supersededCleanExit: result.childExitedZero && result.supersededClose && result.wrapperErr == nil && flushErr == nil && readErr == nil && run.ID == id && run.Closed,
		stderr:              result.stderr, remoteState: result.remoteState, remoteReason: result.remoteReason}
}

func (a app) dispatchRuns(ctx context.Context, config instance.Dispatcher, options runOptions, signals <-chan os.Signal, hooks *stageHooks) error {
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
	ref := flow.DispatcherFrom(ctx)
	var adopted []flow.RecoverableRun
	if ref != nil && config.Remote {
		path := dispatcherPath(ref.Workstream, ref.Name) + "/recoverable-runs?stage=" + url.QueryEscape(config.Stage)
		if err := a.client.Get(ctx, path, &adopted); err != nil && ctx.Err() == nil {
			fmt.Fprintf(a.errOut, "metronome dispatch: could not list recoverable runs: %s\n", a.redact(err.Error()))
		}
	}
	finished := make(chan finishedRun, max(64, len(adopted)))
	unconfirmed := map[string]bool{}
	running, failures, interrupts := len(adopted), 0, 0
	for _, record := range adopted {
		go func(local app, childOptions runOptions) {
			finished <- local.dispatchRun(children, record.RunID, func(local *app) (runResult, error) {
				return local.resumeClaim(children, record, childOptions)
			})
		}(a, options)
	}
	reporter := supervise.ReporterFrom(ctx)
	reportedPaused := false
	claimHealth := func(summary string) {
		reportedPaused = false
		if failures == 0 {
			reporter.Succeeded(summary)
		} else {
			reporter.Ran(summary)
		}
	}
	checkPaused := func() bool {
		read, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var status flow.DispatcherStatus
		if err := a.client.Get(read, dispatcherPath(ref.Workstream, ref.Name)+"/status", &status); err != nil {
			return false
		}
		if status.Paused || status.PendingUpdate != nil {
			state := "paused"
			if status.PendingUpdate != nil {
				state = "pending update"
			}
			claimHealth(fmt.Sprintf("%s; %d open runs", state, status.OpenRuns))
		} else if reportedPaused {
			reporter.Ran(fmt.Sprintf("running %d/%d", running, config.Concurrency))
		}
		reportedPaused = status.Paused || status.PendingUpdate != nil
		return reportedPaused
	}
	stopping := false
	var stopErr error
	var delay time.Duration
	var trigger stopTrigger
	var drain <-chan struct{}
	if hooks != nil {
		drain = hooks.drain
	}
	stop := func(kind stopKind, detail, record string) {
		stopping = true
		if trigger.kind != 0 {
			return
		}
		trigger = stopTrigger{kind: kind}
		if hooks == nil {
			return
		}
		trigger.detail = oneLine(a.redact(detail))
		if trigger.self() {
			fmt.Fprintf(a.errOut, "metronome dispatch: stage %s stopped itself: %s\n", options.stage, oneLine(a.redact(record)))
		}
		hooks.stopped(trigger)
	}
	drainStage := func() {
		stop(stopDrained, "", "")
		drain = nil
	}
	complete := func(result finishedRun) {
		select {
		case <-drain:
			drainStage()
		default:
		}
		running--
		if result.leftOpen {
			return
		}
		if !result.closed {
			unconfirmed[result.id] = true
		}
		if observer, ok := remoteTaskObserverFrom(ctx); ok && observer.cancelled(result.id) {
			message := fmt.Sprintf("run %s closed after its remote task was cancelled for a pending dispatcher update", result.id)
			claimHealth(message)
			fmt.Fprintln(a.errOut, "metronome dispatch: "+message)
			return
		}
		if !config.Remote && neutralServerCloseReason(result.reason) && (result.stoppedByServer || result.supersededCleanExit) {
			message := fmt.Sprintf("run %s closed by the server (%s)", result.id, result.reason)
			if result.stoppedByServer {
				message += "; stopped its command"
			}
			claimHealth(message)
			fmt.Fprintln(a.errOut, "metronome dispatch: "+message)
			return
		}
		success := result.err == nil && (result.reason == flow.CloseSubmitted || result.reason == flow.CloseProposed || result.reason == flow.CloseFlagged || result.reason == flow.CloseReported)
		if success {
			failures = 0
			claimHealth(fmt.Sprintf("run %s %s", result.id, result.reason))
			fmt.Fprintf(a.errOut, "metronome dispatch: run %s %s\n", result.id, result.reason)
			return
		}
		failures++
		detail := result.reason
		if result.err != nil {
			detail += ", " + a.redact(result.err.Error())
		}
		failure := fmt.Errorf("run %s failed (%s); %d/%d consecutive failures", result.id, detail, failures, config.MaxFailures)
		failing, stopped := failureMessages(reporter, a.redact, result, failures, config.MaxFailures)
		reporter.Failed(errors.New(failing))
		fmt.Fprintf(a.errOut, "metronome dispatch: %v\n", failure)
		if stopping {
			if stopErr == nil {
				stopErr = exitStatus(1)
			}
			return
		}
		if failures >= config.MaxFailures {
			reason := "failure limit reached by run " + result.id
			stop(stopFailureLimit, reason, fmt.Sprintf("%s (%d/%d consecutive failures; last: %s); %d runs still running", reason, failures, config.MaxFailures, detail, running))
			reporter.Stopped(errors.New(stopped))
			fmt.Fprintf(a.errOut, "metronome dispatch: stopped dispatching for runner %s (%s) after %d consecutive failed runs; last: %s (%s); fix the command and start dispatch again\n", options.runner, options.stage, failures, result.id, detail)
			stopErr = errors.Join(errDispatchStopped, exitStatus(1))
			return
		}
		delay = backoff()
	}
	interrupt := func() {
		interrupts++
		stop(stopSignal, "", "")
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
	var tuned <-chan struct{}
	if options.tuning != nil {
		tuned = options.tuning.wake
	}
	refreshConfig := func() {
		if options.tuning == nil {
			return
		}
		spec := options.tuning.load()
		config.Concurrency, config.MaxFailures = spec.Concurrency, spec.MaxFailures
		if requestID == "" {
			options.assigned = spec.Assigned
		}
		nextIdle, _ := time.ParseDuration(spec.Idle)
		nextMax, _ := time.ParseDuration(spec.MaxIdle)
		if idle != nextIdle || maximum != nextMax {
			idle, maximum, step = nextIdle, nextMax, nextIdle
		}
		options.every, _ = time.ParseDuration(spec.Every)
		options.poll = 0
		if spec.Remote {
			options.poll = 30 * time.Second
		}
		if spec.Poll != "" {
			options.poll, _ = time.ParseDuration(spec.Poll)
		}
	}
	for {
		refreshConfig()
		if err := ctx.Err(); err != nil {
			stop(stopCaller, err.Error(), "")
			callerDone = nil
		}
		select {
		case <-drain:
			drainStage()
			continue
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
		if stopping || running >= config.Concurrency || delay > 0 {
			var waited chan error
			var cancel context.CancelFunc
			if !stopping && delay > 0 {
				var waitCtx context.Context
				waitCtx, cancel = context.WithCancel(ctx)
				waited = make(chan error, 1)
				go func(d time.Duration) { waited <- a.wait(waitCtx, d) }(delay)
				delay = 0
			}
			var refresh *time.Ticker
			var refreshTick <-chan time.Time
			if !stopping && ref != nil {
				refresh = time.NewTicker(dispatchStatusRefresh)
				refreshTick = refresh.C
			}
			for {
				select {
				case <-tuned:
					refreshConfig()
				case <-drain:
					drainStage()
				case <-callerDone:
					stop(stopCaller, ctx.Err().Error(), "")
					callerDone = nil
				case <-signals:
					interrupt()
				case result := <-finished:
					complete(result)
				case err := <-waited:
					if err != nil {
						stop(stopCaller, err.Error(), "")
					}
					waited = nil
				case <-refreshTick:
					checkPaused()
					continue
				}
				break
			}
			if refresh != nil {
				refresh.Stop()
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
			if ref != nil && checkPaused() {
				delay = backoff()
				fmt.Fprintf(a.errOut, "metronome dispatch: dispatcher paused; waiting %s\n", delay)
				continue
			}
			if running+len(unconfirmed) >= config.Concurrency {
				for id := range unconfirmed {
					var run flow.Run
					read, cancel := context.WithTimeout(ctx, closeAttemptTimeout)
					err := a.client.Get(read, "/v1/runs/"+escapePathSegment(id), &run)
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
		if hooks != nil && !hooks.admit() {
			drainStage()
			continue
		}
		a.requestID = requestID
		claimCtx, end := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		b, err := a.claimWork(claimCtx, options.stage, options.runner, "", options.workstream, "", options.assigned, options.githubLogin)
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
						stop(stopFatalClaim, "claim refused: "+err.Error(), fmt.Sprintf("claim refused (%s); this claim returned no run; %d runs still running", err, running))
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
		go func(local app, childOptions runOptions) { finished <- local.dispatchChild(children, b, childOptions) }(a, options)
	}
}
