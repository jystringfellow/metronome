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
)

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
	Task   string   `json:"task"`
	Status []string `json:"status"`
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
	if task.Task == "" || len(task.Task) > 256 || strings.ContainsFunc(task.Task, unicode.IsControl) || len(task.Status) == 0 || slices.Contains(task.Status, "") {
		return remoteTask{}, fmt.Errorf("expected a task reference and non-empty status arguments")
	}
	return task, nil
}

func (a *app) remoteStatus(ctx context.Context, task remoteTask, env []string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, task.Status[0], task.Status[1:]...)
	if a.group {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	cmd.Cancel = func() error { return a.signalCommand(cmd, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	var out remoteOutput
	cmd.Env, cmd.Stdout, cmd.Stderr = env, &out, a.errOut
	var childStderr *prefixedOutput
	if a.group {
		childStderr = &prefixedOutput{writer: cmd.Stderr}
		cmd.Stderr = childStderr
	}
	err := cmd.Run()
	if childStderr != nil {
		err = errors.Join(err, childStderr.flush())
	}
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	if err != nil {
		return "", "", err
	}
	line, err := out.text()
	if err != nil {
		return "", "", err
	}
	state, reason, _ := strings.Cut(line, " ")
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
}

func (a *app) pollRemote(ctx context.Context, task remoteTask, env []string, interval time.Duration) remoteOutcome {
	env = append(env, "METRONOME_TASK="+task.Task)
	failures := 0
	for a.wait(ctx, interval) == nil && ctx.Err() == nil {
		state, reason, err := a.remoteStatus(ctx, task, env)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			failures++
			fmt.Fprintf(a.errOut, "metronome run: remote task %s status error (%d/5): %v\n", task.Task, failures, err)
			if failures == 5 {
				return remoteOutcome{code: 1, reason: fmt.Sprintf("remote task %s status command failed 5 times: %v", task.Task, err), report: true}
			}
			continue
		}
		failures = 0
		switch state {
		case "succeeded":
			return remoteOutcome{reason: "no branch in $METRONOME_BRANCH_FILE", succeeded: true}
		case "failed", "cancelled":
			return remoteOutcome{code: 1, reason: fmt.Sprintf("remote task %s %s: %s", task.Task, state, reason), report: true, platformState: state, platformReason: reason}
		}
	}
	return stoppedRemote(task.Task, syscall.SIGTERM)
}

func stoppedRemote(ref string, sig syscall.Signal) remoteOutcome {
	return remoteOutcome{code: 128 + int(sig), reason: fmt.Sprintf("stopped waiting for remote task %s: %s; cancel it on the platform if needed", ref, sig), report: true}
}

func (a *app) waitRemote(ctx context.Context, task remoteTask, env []string, poll time.Duration, signals <-chan os.Signal, leaseDone <-chan struct{}) remoteOutcome {
	select {
	case <-leaseDone:
		return remoteOutcome{}
	default:
	}
	pollCtx, stop := context.WithCancel(ctx)
	defer stop()
	finished := make(chan remoteOutcome, 1)
	go func() { finished <- a.pollRemote(pollCtx, task, env, poll) }()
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
		outcome = stoppedRemote(task.Task, sig.(syscall.Signal))
	case <-ctx.Done():
		outcome = stoppedRemote(task.Task, syscall.SIGTERM)
	}
	stop()
	<-finished
	return outcome
}

func (a *app) finishRemote(ctx context.Context, b brief, runner, branchPath string, env []string, poll time.Duration, signals <-chan os.Signal, code int, output *remoteOutput, monitor *leaseMonitor, result *runResult) error {
	outcome := remoteOutcome{code: code, reason: exitStatus(code).Error()}
	var task remoteTask
	if code == 0 {
		var err error
		task, err = parseRemoteTask(output)
		if err == nil && b.runToken != "" && (strings.Contains(task.Task, b.runToken) || slices.ContainsFunc(task.Status, func(arg string) bool {
			return strings.Contains(arg, b.runToken)
		})) {
			task = remoteTask{}
			err = fmt.Errorf("adapter response must not contain the run token")
		}
		if err != nil {
			outcome = remoteOutcome{code: 1, reason: "remote submit printed no valid task: " + err.Error()}
		}
	}
	if task.Task != "" {
		var polling string
		select {
		case <-monitor.done:
		default:
			polling = fmt.Sprintf("; polling every %s", poll)
		}
		fmt.Fprintf(a.errOut, "metronome run: remote task %s submitted for run %s%s\n", task.Task, b.Claim.RunID, polling)
		outcome = a.waitRemote(ctx, task, env, poll, signals, monitor.done)
		if a.group && outcome.platformState != "" && (b.runToken == "" || !strings.Contains(outcome.platformReason, b.runToken)) {
			result.remoteState, result.remoteReason = outcome.platformState, outcome.platformReason
		}
	}
	lease := monitor.stop()
	var branch string
	if outcome.succeeded {
		if b.Plan != nil {
			branch = branchPath
			outcome.reason = "no plan in $METRONOME_PLAN_FILE"
		} else {
			var refused bool
			branch, refused = a.readBranch(branchPath, b.runToken)
			if refused {
				outcome.reason = refusedBranchReason
				outcome.code = 1
			}
		}
	}
	if lease.closed || lease.expired {
		if b.Plan != nil {
			branch = branchPath
		}
		if code == 0 && task.Task == "" {
			fmt.Fprintln(a.errOut, "metronome run: "+outcome.reason)
		}
		err := a.remoteAlreadyClosed(ctx, b, runner, task.Task, branch, lease)
		if err == nil && outcome.succeeded && outcome.code != 0 {
			return exitStatus(outcome.code)
		}
		if task.Task == "" && outcome.code != 0 {
			return exitStatus(outcome.code)
		}
		return err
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
		err := a.client.Post(reportCtx, "/v1/runs/"+b.Claim.RunID+"/heartbeat", "", api.ReportRequest{Note: note}, &result)
		cancel()
		if flow.CodeOf(err) == flow.CodeConflict {
			return a.remoteAlreadyClosed(ctx, b, runner, task.Task, branch, lease)
		}
		if err != nil {
			fmt.Fprintf(a.errOut, "metronome run: could not report %s: %v\n", note, err)
		} else {
			lease.until = heartbeatDeadline(result, lease.until)
		}
	}
	if err := a.closeAfterExit(ctx, b, runner, branch, outcome.reason, lease.until, signals, result, filepath.Join(filepath.Dir(branchPath), "replies.json")); err != nil && outcome.code == 0 {
		return exitStatus(1)
	}
	if outcome.code != 0 {
		return exitStatus(outcome.code)
	}
	return nil
}

func (a *app) remoteAlreadyClosed(ctx context.Context, b brief, runner, ref, branch string, lease renewal) error {
	if ref != "" {
		fmt.Fprintf(a.errOut, "metronome run: stopped waiting for remote task %q; cancel it on the platform if needed\n", ref)
	}
	if lease.expired {
		a.reportExpired(b, runner, branch, lease.until)
		return exitStatus(1)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeAttemptTimeout)
	defer cancel()
	var run flow.Run
	if err := a.client.Get(ctx, "/v1/runs/"+b.Claim.RunID, &run); err != nil {
		return err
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
	return nil
}
