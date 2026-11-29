package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

type exitStatus int

func (status exitStatus) Error() string { return fmt.Sprintf("command exited %d", status) }

const (
	closeInitialDelay   = time.Second
	closeMaxDelay       = 30 * time.Second
	closeLeaseGrace     = time.Minute
	closeBound          = 30 * time.Minute
	closeAttemptTimeout = 10 * time.Second
)

func (a *app) run(ctx context.Context, args []string) error {
	separator := slices.Index(args, "--")
	if separator < 0 || separator == len(args)-1 {
		return usagef("give -- CMD [ARGS...]")
	}
	fs := newFlags("run")
	runner := fs.String("runner", "", "")
	slice := fs.String("slice", "", "")
	stage := fs.String("stage", "execute", "")
	item := fs.String("item", "", "")
	ws := fs.String("workstream", "", "")
	every := fs.Duration("every", 5*time.Minute, "")
	remote := fs.Bool("remote", false, "")
	poll := fs.Duration("poll", 30*time.Second, "")
	if err := parse(fs, args[:separator], 0); err != nil {
		return err
	}
	if *runner == "" {
		return usagef("--runner ID is required")
	}
	if *every <= 0 {
		return usagef("--every must be positive")
	}
	pollSet := false
	fs.Visit(func(option *flag.Flag) { pollSet = pollSet || option.Name == "poll" })
	if !*remote && pollSet || *poll <= 0 {
		return usagef("--poll must be positive and requires --remote")
	}
	if !*remote {
		*poll = 0
	}
	b, err := a.claimWork(ctx, *stage, *runner, *slice, *ws, *item)
	if err != nil {
		if b.Claim.RunID != "" {
			a.closeRun(ctx, b.Claim.RunID, "", "brief could not be read")
		}
		return err
	}
	return a.runClaim(ctx, b, *runner, *every, *poll, args[separator+1:])
}

func (a *app) runClaim(ctx context.Context, b brief, runner string, every, poll time.Duration, args []string) error {
	runID := b.Claim.RunID
	started := false
	defer func() {
		if !started {
			a.closeRun(ctx, runID, "", "command could not be started")
		}
	}()
	if err := b.writeText(a.errOut); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "metronome-run-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	briefPath, branchPath := filepath.Join(dir, "brief.json"), filepath.Join(dir, "branch")
	if b.Plan != nil {
		branchPath = filepath.Join(dir, "plan.json")
	}
	repliesPath := filepath.Join(dir, "replies.json")
	if err := os.WriteFile(repliesPath, nil, 0600); err != nil {
		return err
	}
	var data bytes.Buffer
	if err := writeJSON(&data, b); err != nil {
		return err
	}
	if err := os.WriteFile(briefPath, data.Bytes(), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(branchPath, nil, 0o600); err != nil {
		return err
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(githubapp.WithoutAppSettings(os.Environ()),
		"METRONOME_RUN_ID="+runID,
		"METRONOME_RUN_AS="+b.Claim.RunAs,
		"METRONOME_SLICE_ID="+b.Claim.SliceID,
		"METRONOME_RUNNER="+runner,
		"METRONOME_BRIEF="+briefPath,
		"METRONOME_BRANCH_FILE="+branchPath,
		"METRONOME_REPLIES_FILE="+repliesPath,
		"METRONOME_URL="+a.client.BaseURL,
		"METRONOME_ACTOR="+a.client.Actor,
	)
	cmd.Env = slices.DeleteFunc(cmd.Env, func(entry string) bool {
		return strings.HasPrefix(entry, "METRONOME_STAGE=") || strings.HasPrefix(entry, "METRONOME_ITEM_ID=") || strings.HasPrefix(entry, "METRONOME_PLAN_FILE=") || (b.Plan != nil && (strings.HasPrefix(entry, "METRONOME_BRANCH_FILE=") || strings.HasPrefix(entry, "METRONOME_REPLIES_FILE=") || strings.HasPrefix(entry, "METRONOME_TASK=")))
	})
	if b.Plan != nil {
		cmd.Env = append(cmd.Env, "METRONOME_STAGE=plan", "METRONOME_ITEM_ID="+b.Claim.ItemID, "METRONOME_PLAN_FILE="+branchPath)
	} else {
		cmd.Env = append(cmd.Env, "METRONOME_STAGE=execute", "METRONOME_ITEM_ID="+b.Item.ID)
	}
	var outputMu sync.Mutex
	a.out, a.errOut = guardedOutput(&outputMu, a.out), guardedOutput(&outputMu, a.errOut)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, a.out, a.errOut
	var submitOutput remoteOutput
	if poll > 0 {
		cmd.Env = slices.DeleteFunc(cmd.Env, func(entry string) bool { return strings.HasPrefix(entry, "METRONOME_TASK=") })
		cmd.Stdout = &submitOutput
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	terminal := a.terminal()
	if err := cmd.Start(); err != nil {
		return err
	}
	started = true
	monitor := a.startRenewal(ctx, runID, every, b.Claim.LeaseUntil, poll > 0)
	code := a.waitCommand(ctx, cmd, signals, terminal)
	if poll > 0 {
		return a.finishRemote(ctx, b, runner, branchPath, cmd.Env, poll, signals, code, &submitOutput, monitor)
	}
	lease := monitor.stop()
	if !lease.closed {
		var branch, reason string
		if code == 0 {
			if b.Plan != nil {
				branch = branchPath
				reason = "no plan in $METRONOME_PLAN_FILE"
			} else {
				branch = a.readBranch(branchPath)
				reason = "no branch in $METRONOME_BRANCH_FILE"
			}
		} else {
			reason = exitStatus(code).Error()
		}
		if err := a.closeAfterExit(ctx, b, runner, branch, reason, lease.until, signals, repliesPath); err != nil && code == 0 {
			code = 1
		}
	} else if b.Plan != nil && code == 0 {
		if err := a.remoteAlreadyClosed(ctx, b, runner, "", branchPath, lease); err != nil {
			code = 1
		}
	}
	if code != 0 {
		return exitStatus(code)
	}
	return nil
}

type lockedOutput struct {
	mu *sync.Mutex
	w  io.Writer
}

func (out lockedOutput) Write(data []byte) (int, error) {
	out.mu.Lock()
	defer out.mu.Unlock()
	return out.w.Write(data)
}

func guardedOutput(mu *sync.Mutex, out io.Writer) io.Writer {
	if _, ok := out.(*os.File); ok {
		return out
	}
	return &lockedOutput{mu: mu, w: out}
}

func forwards(sig os.Signal, terminal bool) bool {
	return sig != os.Interrupt || !terminal
}

func (a *app) waitCommand(ctx context.Context, cmd *exec.Cmd, signals <-chan os.Signal, terminal bool) int {
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	cancelled := ctx.Done()
	for {
		select {
		case sig := <-signals:
			if forwards(sig, terminal) {
				_ = cmd.Process.Signal(sig)
			}
		case <-cancelled:
			_ = cmd.Process.Signal(syscall.SIGTERM)
			cancelled = nil
		case err := <-waited:
			if err == nil {
				return 0
			}
			if cmd.ProcessState != nil {
				if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
					return 128 + int(status.Signal())
				}
				if code := cmd.ProcessState.ExitCode(); code > 0 {
					return code
				}
			}
			fmt.Fprintf(a.errOut, "metronome run: %v\n", err)
			return 1
		}
	}
}

type renewal struct {
	closed  bool
	expired bool
	until   time.Time
}

type leaseMonitor struct {
	done   chan struct{}
	cancel context.CancelFunc
	result renewal
}

func (a *app) startRenewal(ctx context.Context, runID string, every time.Duration, until time.Time, remote bool) *leaseMonitor {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	monitor := &leaseMonitor{done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(monitor.done)
		monitor.result = a.renew(ctx, runID, every, until, remote)
	}()
	return monitor
}

func (monitor *leaseMonitor) stop() renewal {
	monitor.cancel()
	<-monitor.done
	return monitor.result
}

func heartbeatDeadline(result flow.Result, previous time.Time) time.Time {
	for _, event := range result.Events {
		if event.Type != flow.EvHeartbeat {
			continue
		}
		var heartbeat struct {
			LeaseUntil time.Time `json:"lease_until"`
		}
		if json.Unmarshal(event.Data, &heartbeat) == nil && !heartbeat.LeaseUntil.IsZero() {
			return heartbeat.LeaseUntil
		}
	}
	return previous
}

func (a *app) renew(ctx context.Context, runID string, every time.Duration, leaseUntil time.Time, remote bool) renewal {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	var expiry <-chan time.Time
	var deadline *time.Timer
	if remote {
		deadline = time.NewTimer(leaseUntil.Add(closeLeaseGrace).Sub(a.now()))
		defer deadline.Stop()
		expiry = deadline.C
	}
	for {
		select {
		case <-ctx.Done():
			return renewal{until: leaseUntil}
		case <-expiry:
			return renewal{expired: true, until: leaseUntil}
		case <-ticker.C:
			var result flow.Result
			requestCtx := ctx
			var cancel context.CancelFunc
			if remote {
				remaining := leaseUntil.Add(closeLeaseGrace).Sub(a.now())
				if remaining <= 0 {
					return renewal{expired: true, until: leaseUntil}
				}
				requestCtx, cancel = context.WithTimeout(ctx, remaining)
			}
			err := a.client.Post(requestCtx, "/v1/runs/"+runID+"/heartbeat", "", api.ReportRequest{}, &result)
			if cancel != nil {
				cancel()
			}
			if flow.CodeOf(err) == flow.CodeConflict {
				fmt.Fprintf(a.errOut, "metronome run: run %s is closed; stopped renewing: %v\n", runID, err)
				return renewal{closed: true, until: leaseUntil}
			}
			if err != nil && ctx.Err() == nil {
				fmt.Fprintf(a.errOut, "metronome run: renew %s: %v\n", runID, err)
			}
			if err == nil {
				leaseUntil = heartbeatDeadline(result, leaseUntil)
				if remote {
					deadline.Reset(leaseUntil.Add(closeLeaseGrace).Sub(a.now()))
				}
			}
		}
	}
}

func (a *app) readBranch(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(a.errOut, "metronome run: read branch: %v\n", err)
		}
		return ""
	}
	branch := strings.TrimSpace(string(data))
	if strings.ContainsAny(branch, "\r\n") {
		fmt.Fprintln(a.errOut, "metronome run: branch file contains multiple lines")
		return ""
	}
	return branch
}

func waitDelay(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type runClose struct {
	runID, action, target, wanted, message string
	body                                   any
}

func newRunClose(runID, branch, reason string) runClose {
	if branch != "" {
		return runClose{runID: runID, action: "submit", target: runID + " on " + branch, wanted: "submit on " + branch,
			message: fmt.Sprintf("submitted %s on %s", runID, branch), body: api.SubmitRequest{Branch: branch}}
	}
	return runClose{runID: runID, action: "release", target: runID, wanted: "drop", message: fmt.Sprintf("dropped %s (%s)", runID, reason)}
}

func (a *app) closeAttempt(ctx context.Context, close runClose, requestID string) error {
	ctx, cancel := context.WithTimeout(ctx, closeAttemptTimeout)
	defer cancel()
	err := a.client.Post(ctx, "/v1/runs/"+close.runID+"/"+close.action, requestID, close.body, nil)
	if err == nil {
		fmt.Fprintln(a.errOut, "metronome run: "+close.message)
	}
	return err
}

func (a *app) reportCloseError(close runClose, err error) error {
	if flow.CodeOf(err) == flow.CodeConflict {
		fmt.Fprintf(a.errOut, "metronome run: run %s was already closed (wanted to %s): %v\n", close.runID, close.wanted, err)
		return nil
	}
	if err != nil {
		fmt.Fprintf(a.errOut, "metronome run: could not %s run %s: %v\n", close.action, close.target, err)
	}
	return err
}

func (a *app) closeRun(ctx context.Context, runID, branch, reason string) error {
	close := newRunClose(runID, branch, reason)
	return a.reportCloseError(close, a.closeAttempt(context.WithoutCancel(ctx), close, ""))
}

func readReplies(path string) ([]flow.ReviewReply, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var replies []flow.ReviewReply
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&replies); err != nil {
		return nil, fmt.Errorf("invalid replies file: %w", err)
	}
	if replies == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("replies file must contain one JSON array")
	}
	return replies, nil
}

func (a *app) closeAfterExit(ctx context.Context, b brief, runner, branch, reason string, leaseUntil time.Time, signals <-chan os.Signal, replyPaths ...string) error {
	select {
	case <-signals:
	default:
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		select {
		case <-signals:
			cancel()
		case <-ctx.Done():
		}
	}()
	defer func() {
		cancel()
		<-watching
	}()
	operation := newRunClose(b.Claim.RunID, branch, reason)
	var replyErr error
	if b.Plan != nil {
		operation = newRunClose(b.Claim.RunID, "", reason)
		if branch != "" {
			specs, err := readPlan(branch)
			if os.IsNotExist(err) {
				err = nil
			}
			if err != nil {
				replyErr = err
				a.reportPlanFailure(ctx, b.Claim.RunID, err)
			} else if len(specs) > 0 {
				operation = runClose{runID: b.Claim.RunID, action: "propose", target: b.Claim.ItemID, wanted: "propose plan", message: "proposed plan for " + b.Claim.ItemID, body: api.RunProposeRequest{ItemID: b.Claim.ItemID, Slices: specs}}
			} else {
				branch = ""
			}
		}
	} else if branch != "" && len(replyPaths) > 0 {
		var replies []flow.ReviewReply
		replies, replyErr = readReplies(replyPaths[0])
		if os.IsNotExist(replyErr) {
			replyErr = nil
		}
		if replyErr == nil {
			if err := flow.ValidateReplyIDs(replies, b.History.ReviewComments); err != nil {
				return a.reportCloseError(operation, err)
			}
			replyErr = flow.ValidateReplyNotes(replies)
		}
		if replyErr != nil {
			replies = nil
			fmt.Fprintln(a.errOut, replyErr)
		}
		operation.body = api.SubmitRequest{Branch: branch, Replies: replies}
	}
	requestID := "metronome-run-" + b.Claim.RunID + "-close"
	started := a.now()
	leaseStop := leaseUntil.Add(closeLeaseGrace)
	stop := started.Add(closeBound)
	if leaseStop.Before(stop) {
		stop = leaseStop
	}
	var err error
	for delay := closeInitialDelay; ; delay = min(delay*2, closeMaxDelay) {
		if ctx.Err() != nil {
			err = ctx.Err()
			break
		}
		err = a.closeAttempt(ctx, operation, requestID)
		if err == nil {
			return replyErr
		}
		var status *api.StatusError
		if errors.As(err, &status) && status.Code < http.StatusInternalServerError {
			if b.Plan != nil && operation.action == "propose" && flow.CodeOf(err) == flow.CodeInvalid {
				a.reportPlanFailure(ctx, b.Claim.RunID, err)
				_ = a.closeRun(ctx, b.Claim.RunID, "", "invalid plan")
				return err
			}
			if flow.CodeOf(err) == flow.CodeConflict {
				readCtx, stopRead := context.WithTimeout(ctx, closeAttemptTimeout)
				var run flow.Run
				readErr := a.client.Get(readCtx, "/v1/runs/"+b.Claim.RunID, &run)
				stopRead()
				if readErr == nil && run.ClosedReason == flow.CloseLeaseExpired {
					a.reportExpired(b, runner, branch, run.LeaseUntil)
					if branch == "" {
						return nil
					}
					return err
				}
			}
			return a.reportCloseError(operation, err)
		}
		remaining := stop.Sub(a.now())
		if remaining <= 0 || ctx.Err() != nil {
			fmt.Fprintf(a.errOut, "metronome run: could not %s run %s: %v\n", operation.action, operation.target, err)
			break
		}
		wait := min(delay, remaining)
		fmt.Fprintf(a.errOut, "metronome run: could not %s run %s: %v; retrying in %s\n", operation.action, operation.target, err, wait)
		if waitErr := a.wait(ctx, wait); waitErr != nil {
			err = waitErr
			break
		}
	}
	if !a.now().Before(leaseStop) {
		a.reportExpired(b, runner, branch, leaseUntil)
	} else {
		cause := "service unreachable"
		if ctx.Err() != nil {
			cause = "signal"
		}
		elapsed := a.now().Sub(started).Round(time.Second)
		deadline := leaseUntil.UTC().Format(time.RFC3339)
		if b.Plan != nil {
			if kept := a.copyPlan(branch); kept != "" {
				fmt.Fprintf(a.errOut, "metronome run: gave up proposing plan for item %s under run %s after %s (%s); preserved plan at %s; until %s run metronome plan propose %s --run %s --slices %s; after that metronome next --stage plan --runner %s --item %s and metronome plan propose %s --run NEW --slices %s\n", b.Claim.ItemID, b.Claim.RunID, elapsed, cause, kept, deadline, b.Claim.ItemID, b.Claim.RunID, kept, runner, b.Claim.ItemID, b.Claim.ItemID, kept)
			} else {
				fmt.Fprintf(a.errOut, "metronome run: gave up %s for planning run %s after %s (%s); run metronome drop %s, or let its lease expire at %s\n", operation.wanted, b.Claim.RunID, elapsed, cause, b.Claim.RunID, deadline)
			}
		} else if branch != "" {
			fmt.Fprintf(a.errOut, "metronome run: gave up submitting run %s on branch %s after %s (%s); until %s run metronome submit %s --branch %s, after that claim slice %s again and submit branch %s\n", b.Claim.RunID, branch, elapsed, cause, deadline, b.Claim.RunID, branch, b.Claim.SliceID, branch)
		} else {
			fmt.Fprintf(a.errOut, "metronome run: gave up dropping run %s after %s (%s); run metronome drop %s, or let its lease expire at %s\n", b.Claim.RunID, elapsed, cause, b.Claim.RunID, deadline)
		}
	}
	return err
}

func (a *app) reportExpired(b brief, runner, branch string, leaseUntil time.Time) {
	if b.Plan != nil {
		a.preservePlan(b, runner, branch)
		return
	}
	deadline := leaseUntil.UTC().Format(time.RFC3339)
	if branch != "" {
		fmt.Fprintf(a.errOut, "metronome run: the lease on run %s expired at %s before the service answered, so branch %s was not submitted; claim slice %s again (metronome next --runner %s --slice %s) and submit branch %s under the new run\n", b.Claim.RunID, deadline, branch, b.Claim.SliceID, runner, b.Claim.SliceID, branch)
	} else {
		fmt.Fprintf(a.errOut, "metronome run: the lease on run %s expired at %s before the service answered; the service will close it as lease_expired, which stalls the slice as a drop would\n", b.Claim.RunID, deadline)
	}
}
