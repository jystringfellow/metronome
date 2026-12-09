package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/supervise"
)

type serviceLifetimeKey struct{}

func withServiceLifetime(ctx context.Context) context.Context {
	return context.WithValue(ctx, serviceLifetimeKey{}, ctx)
}

func serviceStopping(ctx context.Context) bool {
	lifetime, _ := ctx.Value(serviceLifetimeKey{}).(context.Context)
	return lifetime != nil && lifetime.Err() != nil && context.Cause(ctx) != supervise.ErrLoopStopped
}

type remoteOutput struct {
	data     bytes.Buffer
	overflow bool
}

func (out *remoteOutput) Write(data []byte) (int, error) {
	count := min(len(data), 64*1024-out.data.Len())
	out.data.Write(data[:count])
	out.overflow = out.overflow || count < len(data)
	return len(data), nil
}

func (out *remoteOutput) text() (string, error) {
	if out.overflow || !utf8.Valid(out.data.Bytes()) {
		return "", fmt.Errorf("adapter output must be UTF-8 and at most 64 KiB")
	}
	return strings.TrimSpace(out.data.String()), nil
}

type remoteTask struct {
	Task      string          `json:"task"`
	Status    []string        `json:"status"`
	Resumable json.RawMessage `json:"resumable,omitempty"`
	hideRef   bool
}

func (task remoteTask) displayRef() string {
	if task.hideRef {
		return "[REDACTED]"
	}
	return task.Task
}

func parseRemoteTask(out *remoteOutput) (remoteTask, error) {
	var task remoteTask
	text, err := out.text()
	if err == nil {
		err = json.Unmarshal([]byte(text), &task)
	}
	if err != nil {
		return remoteTask{}, err
	}
	if !flow.ValidRemoteTask(task.Task, task.Status) {
		return remoteTask{}, fmt.Errorf("expected a task reference and non-empty status arguments")
	}
	return task, nil
}

var errRemoteStatusStart = errors.New("status command could not be started")

func (a *app) remoteStatus(ctx context.Context, task remoteTask, env []string, recorded bool) (state, reason string, statusErr error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, task.Status[0], task.Status[1:]...)
	if a.group {
		startInOwnGroup(cmd)
	}
	cmd.Cancel = func() error { return a.signalCommand(cmd, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	var out remoteOutput
	cmd.Env, cmd.Stdout, cmd.Stderr = env, &out, a.errOut
	if tokens := a.dispatchSecrets.snapshot(); len(tokens) > 0 || a.dispatchSecrets.maxLength() > 0 {
		stderr := &runTokenOutput{out: cmd.Stderr, tokens: tokens, redact: a.redact, holdback: max(0, a.dispatchSecrets.maxLength()-1), boundary: a.dispatchSecrets.safeBoundary}
		cmd.Stderr = stderr
		defer func() {
			if err := stderr.flush(); err != nil {
				statusErr = errors.Join(statusErr, err)
			}
		}()
	}
	var childStderr *prefixedOutput
	if a.group {
		childStderr = &prefixedOutput{writer: cmd.Stderr}
		cmd.Stderr = childStderr
	}
	err := cmd.Start()
	if err != nil && recorded && ctx.Err() == nil {
		return "", "", errRemoteStatusStart
	}
	if err == nil {
		err = cmd.Wait()
	}
	if childStderr != nil {
		err = errors.Join(err, childStderr.flush())
	}
	if ctx.Err() != nil && (!recorded || cmd.ProcessState == nil || !cmd.ProcessState.Success()) {
		return "", "", ctx.Err()
	}
	if err != nil && !(recorded && ctx.Err() != nil && errors.Is(err, ctx.Err())) {
		return "", "", err
	}
	line, err := out.text()
	if err != nil {
		return "", "", err
	}
	line = a.redact(line)
	state, reason, _ = strings.Cut(line, " ")
	reason = strings.TrimSpace(reason)
	if !strings.ContainsFunc(line, unicode.IsControl) {
		switch state {
		case "running":
			return state, "", nil
		case "succeeded":
			if reason == "" {
				return state, "", nil
			}
		case "failed", "cancelled":
			if reason != "" {
				return state, reason, nil
			}
		}
	}
	return "", "", fmt.Errorf("expected running, succeeded, failed REASON or cancelled REASON")
}

type remoteOutcome struct {
	code                          int
	reason                        string
	report, succeeded             bool
	platformState, platformReason string
	stopped, startFailed          bool
}

func (a *app) pollRemote(ctx context.Context, task remoteTask, env []string, interval time.Duration, recorded bool) remoteOutcome {
	env = append(env, "METRONOME_TASK="+task.Task)
	failures := 0
	for a.wait(ctx, interval) == nil && ctx.Err() == nil {
		state, reason, err := a.remoteStatus(ctx, task, a.invocationEnv(ctx, env), recorded)
		if ctx.Err() != nil && (!recorded || state == "" || state == "running") {
			break
		}
		if err != nil {
			failures++
			fmt.Fprintf(a.errOut, "metronome run: remote task %s status error (%d/5): %v\n", task.displayRef(), failures, err)
			if failures == 5 {
				return remoteOutcome{code: 1, reason: fmt.Sprintf("remote task %s status command failed 5 times: %v", task.displayRef(), err), report: true, startFailed: errors.Is(err, errRemoteStatusStart)}
			}
			continue
		}
		failures = 0
		switch state {
		case "succeeded":
			return remoteOutcome{reason: "no branch in $METRONOME_BRANCH_FILE", succeeded: true}
		case "failed", "cancelled":
			return remoteOutcome{code: 1, reason: fmt.Sprintf("remote task %s %s: %s", task.displayRef(), state, reason), report: true, platformState: state, platformReason: reason}
		}
	}
	return stoppedRemote(task.displayRef(), syscall.SIGTERM)
}

func stoppedRemote(ref string, sig syscall.Signal) remoteOutcome {
	return remoteOutcome{code: 128 + int(sig), reason: fmt.Sprintf("stopped waiting for remote task %s: %s; cancel it on the platform if needed", ref, sig), report: true, stopped: true}
}

func (a *app) waitRemote(ctx context.Context, task remoteTask, env []string, poll time.Duration, signals <-chan os.Signal, leaseDone <-chan struct{}, recorded bool) remoteOutcome {
	select {
	case <-leaseDone:
		return remoteOutcome{}
	default:
	}
	pollCtx, stop := context.WithCancel(ctx)
	defer stop()
	finished := make(chan remoteOutcome, 1)
	go func() { finished <- a.pollRemote(pollCtx, task, env, poll, recorded) }()
	var outcome remoteOutcome
	select {
	case outcome = <-finished:
		return outcome
	case <-leaseDone:
		stop()
		if polled := <-finished; polled.succeeded {
			return polled
		}
		return remoteOutcome{}
	case sig := <-signals:
		outcome = stoppedRemote(task.displayRef(), sig.(syscall.Signal))
	case <-ctx.Done():
		outcome = stoppedRemote(task.displayRef(), syscall.SIGTERM)
	}
	stop()
	if polled := <-finished; recorded && (polled.succeeded || polled.platformState != "") {
		return polled
	}
	return outcome
}

func (a *app) recordRemoteTask(ctx context.Context, b brief, task *remoteTask, dir string) bool {
	if !bytes.Equal(bytes.TrimSpace(task.Resumable), []byte("true")) || !a.group || flow.DispatcherFrom(ctx) == nil {
		return false
	}
	unsafe := func(value string) bool {
		return strings.Contains(value, dir) || strings.Contains(value, filepath.Join(filepath.Clean(os.TempDir()), "metronome-run-")) ||
			strings.Contains(value, "/tmp/metronome-run-") || (b.runToken != "" && strings.Contains(value, b.runToken)) || a.unsafeArtifact(value)
	}
	task.hideRef = unsafe(task.Task)
	if task.hideRef || slices.ContainsFunc(task.Status, unsafe) {
		fmt.Fprintln(a.errOut, "metronome run: remote task is not resumable: task or status command contains a credential or run directory")
		return false
	}
	if invocation, ok := ctx.Value(dispatchInvocationKey{}).(dispatchInvocation); ok && invocation.token != nil && !a.dispatchSecrets.isTracked() {
		fmt.Fprintln(a.errOut, "metronome run: remote task is not resumable: dispatch token protection could not be retained")
		return false
	}
	var result flow.Result
	err := a.client.Post(ctx, "/v1/runs/"+escapePathSegment(b.Claim.RunID)+"/remote-task", "", taskRecordRequest{Task: task.Task, Status: task.Status}, &result)
	if err != nil || !slices.ContainsFunc(result.Events, func(event flow.Event) bool { return event.Type == flow.EvRemoteTaskRecorded }) {
		fmt.Fprintln(a.errOut, "metronome run: remote task is not resumable: could not record task")
		return false
	}
	return true
}

type taskRecordRequest struct {
	Task   string   `json:"task"`
	Status []string `json:"status"`
}

func (a *app) finishRemote(ctx context.Context, b brief, runner string, files runFiles, env []string, poll time.Duration, signals <-chan os.Signal, code int, output *remoteOutput, monitor *leaseMonitor, result *runResult) error {
	outcome := remoteOutcome{code: code, reason: exitStatus(code).Error()}
	var task remoteTask
	if code == 0 {
		var err error
		task, err = parseRemoteTask(output)
		unsafe := func(value string) bool {
			return a.unsafeArtifact(value) || (b.runToken != "" && strings.Contains(value, b.runToken))
		}
		if err == nil && (unsafe(task.Task) || slices.ContainsFunc(task.Status, unsafe)) {
			task = remoteTask{}
			err = fmt.Errorf("adapter response must not contain credentials")
		}
		if err != nil {
			outcome = remoteOutcome{code: 1, reason: "remote submit printed no valid task: " + oneLine(a.redact(err.Error()))}
		}
	}
	recorded := false
	if task.Task != "" {
		recorded = a.recordRemoteTask(ctx, b, &task, files.dir)
		if observer, ok := remoteTaskObserverFrom(ctx); ok && !task.hideRef {
			observer.observe(b.Claim.RunID, task.Task)
		}
		var polling string
		select {
		case <-monitor.done:
		default:
			polling = fmt.Sprintf("; polling every %s", poll)
		}
		fmt.Fprintf(a.errOut, "metronome run: remote task %s submitted for run %s%s\n", a.redact(task.displayRef()), b.Claim.RunID, polling)
	}
	return a.finishRemoteTask(ctx, b, runner, files.branch, env, poll, signals, task, recorded, outcome, monitor, result)
}

func (a *app) finishRemoteTask(ctx context.Context, b brief, runner, branchPath string, env []string, poll time.Duration, signals <-chan os.Signal, task remoteTask, recorded bool, outcome remoteOutcome, monitor *leaseMonitor, result *runResult) error {
	if task.Task != "" {
		outcome = a.waitRemote(ctx, task, env, poll, signals, monitor.done, recorded)
		if a.group && outcome.platformState != "" && !strings.Contains(outcome.platformReason, "[redacted]") && (b.runToken == "" || !strings.Contains(outcome.platformReason, b.runToken)) {
			result.remoteState, result.remoteReason = outcome.platformState, outcome.platformReason
		}
		if outcome.startFailed {
			result.stderr = errRemoteStatusStart.Error()
		}
	}
	result.remoteTerminated = outcome.succeeded || outcome.platformState == "failed" || outcome.platformState == "cancelled"
	lease := monitor.stop()
	var branch string
	if outcome.succeeded {
		switch {
		case b.Plan != nil:
			branch = branchPath
			outcome.reason = "no plan in $METRONOME_PLAN_FILE"
		case b.Release != nil:
			branch = branchPath
			outcome.reason = "no report in $METRONOME_RELEASE_FILE"
		default:
			var refused bool
			branch, refused = a.readBranch(branchPath, b.runToken)
			if refused {
				outcome.reason = refusedBranchReason
				outcome.code = 1
			}
		}
	}
	if outcome.succeeded {
		result.wrapperErr = errors.Join(result.wrapperErr, validateRunArtifacts(b, branchPath, filepath.Join(filepath.Dir(branchPath), "replies.json"), a))
	}
	if lease.closed || lease.expired {
		if b.Plan != nil || b.Release != nil {
			branch = branchPath
		}
		if task.Task == "" && strings.HasPrefix(outcome.reason, "remote submit printed no valid task:") {
			fmt.Fprintln(a.errOut, "metronome run: "+outcome.reason)
		}
		err := a.remoteAlreadyClosed(ctx, b, runner, task.displayRef(), branch, lease, nil)
		if err == nil && outcome.succeeded && outcome.code != 0 {
			return exitStatus(outcome.code)
		}
		if task.Task == "" && outcome.code != 0 {
			return exitStatus(outcome.code)
		}
		return err
	}
	if recorded && outcome.stopped && serviceStopping(ctx) {
		result.leftOpen = true
		fmt.Fprintf(a.errOut, "metronome run: left run %s open for remote task %s; it will resume after the service restarts\n", b.Claim.RunID, task.displayRef())
		return nil
	}
	if outcome.report {
		note := a.redact(outcome.reason)
		if b.runToken != "" {
			note = strings.ReplaceAll(note, b.runToken, "[REDACTED]")
		}
		if len(note) > 500 {
			note = strings.ToValidUTF8(note[:500], "")
		}
		reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeAttemptTimeout)
		var result flow.Result
		err := a.client.Post(reportCtx, "/v1/runs/"+escapePathSegment(b.Claim.RunID)+"/heartbeat", "", api.ReportRequest{Note: note}, &result)
		cancel()
		if flow.CodeOf(err) == flow.CodeConflict {
			return a.remoteAlreadyClosed(ctx, b, runner, task.displayRef(), branch, lease, nil)
		}
		if err != nil {
			fmt.Fprintf(a.errOut, "metronome run: could not report %s: %v\n", note, err)
		} else {
			lease.until = heartbeatDeadline(result, lease.until)
		}
	}
	if err := a.closeAfterExit(ctx, b, runner, branch, outcome.reason, lease.until, signals, result, task.displayRef(), filepath.Join(filepath.Dir(branchPath), "replies.json")); err != nil && outcome.code == 0 {
		return exitStatus(1)
	}
	if outcome.code != 0 {
		return exitStatus(outcome.code)
	}
	return nil
}

func (a *app) remoteAlreadyClosed(ctx context.Context, b brief, runner, ref, branch string, lease renewal, fallback error) error {
	if ref != "" {
		fmt.Fprintf(a.errOut, "metronome run: stopped waiting for remote task %q; cancel it on the platform if needed\n", a.redact(ref))
	}
	if lease.expired {
		a.reportExpired(b, runner, branch, lease.until)
		return exitStatus(1)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeAttemptTimeout)
	defer cancel()
	var run flow.Run
	if err := a.client.Get(ctx, "/v1/runs/"+escapePathSegment(b.Claim.RunID), &run); err != nil {
		return err
	}
	if run.ID == b.Claim.RunID && run.Closed && neutralServerCloseReason(run.ClosedReason) && ref != "" {
		return a.remoteUncollected(ref, run.ClosedReason)
	}
	if run.ClosedReason == flow.CloseFlagged {
		return nil
	}
	if run.ClosedReason == flow.CloseLeaseExpired {
		if b.Plan != nil || b.Release != nil {
			a.reportExpired(b, runner, branch, run.LeaseUntil)
			return exitStatus(1)
		}
		if branch != "" {
			a.reportExpired(b, runner, branch, run.LeaseUntil)
		} else {
			fmt.Fprintf(a.errOut, "metronome run: lease expired on %s; slice %s is stalled\n", run.ID, run.SliceID)
		}
		return exitStatus(1)
	}
	return fallback
}

func (a *app) remoteUncollected(ref, reason string) error {
	fmt.Fprintf(a.errOut, "metronome run: result from remote task %q was not collected: run %s\n", a.redact(ref), a.redact(reason))
	return exitStatus(1)
}
