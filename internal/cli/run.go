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
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/oidc"
)

type exitStatus int

func (status exitStatus) Error() string { return fmt.Sprintf("command exited %d", status) }

const refusedBranchReason = "branch file contained a credential"

const (
	closeInitialDelay   = time.Second
	closeMaxDelay       = 30 * time.Second
	closeLeaseGrace     = time.Minute
	closeBound          = 30 * time.Minute
	closeAttemptTimeout = 10 * time.Second
)

type runOptions struct {
	tuning                            *dispatcherTuning
	githubToken                       *instance.GitHubToken
	runner, stage, workstream, prBase string
	githubLogin                       string
	every, poll                       time.Duration
	openPR, draft, remote, assigned   bool
	args                              []string
	env                               []string
}

type runResult struct {
	branch, action                                    string
	stderr, remoteState, remoteReason                 string
	remoteTerminated                                  bool
	leftOpen                                          bool
	stoppedByServer, childExitedZero, supersededClose bool
	closedReason                                      string
	wrapperErr                                        error
}

func (options *runOptions) flags(fs *flag.FlagSet) {
	fs.StringVar(&options.githubLogin, "github-login", os.Getenv("METRONOME_GITHUB_LOGIN"), "GitHub login used by the execution run")
	fs.StringVar(&options.runner, "runner", "", "")
	fs.BoolVar(&options.assigned, "assigned", false, "")
	fs.StringVar(&options.stage, "stage", "execute", "")
	fs.StringVar(&options.workstream, "workstream", "", "")
	fs.DurationVar(&options.every, "every", 5*time.Minute, "")
	fs.DurationVar(&options.poll, "poll", 30*time.Second, "")
	fs.BoolVar(&options.remote, "remote", false, "")
	fs.BoolVar(&options.openPR, "open-pr", false, "")
	fs.StringVar(&options.prBase, "pr-base", "", "")
	fs.BoolVar(&options.draft, "draft", false, "")
}

func (a *app) parseRun(fs *flag.FlagSet, options *runOptions, args []string) error {
	separator := slices.Index(args, "--")
	if separator < 0 || separator == len(args)-1 || args[separator+1] == "" {
		return usagef("give -- CMD [ARGS...]")
	}
	options.flags(fs)
	options.args = args[separator+1:]
	if err := parse(fs, args[:separator], 0); err != nil {
		return err
	}
	if _, err := flow.NormalizeGitHubLogin(options.githubLogin); err != nil {
		return err
	}
	if options.runner == "" {
		return usagef("--runner ID is required")
	}
	if options.every <= 0 {
		return usagef("--every must be positive")
	}
	set := map[string]bool{}
	fs.Visit(func(option *flag.Flag) { set[option.Name] = true })
	if !options.remote && set["poll"] || options.poll <= 0 {
		return usagef("--poll must be positive and requires --remote")
	}
	if !options.remote {
		options.poll = 0
	}
	if options.stage != "execute" && options.stage != "plan" && options.stage != "release" {
		return usagef("--stage must be execute, plan or release")
	}
	if !options.openPR && (set["pr-base"] || set["draft"]) {
		return usagef("--pr-base and --draft require --open-pr")
	}
	if options.openPR {
		if options.stage != "execute" {
			return usagef("--open-pr requires --stage execute")
		}
		return a.loadGitHubApp()
	}
	return nil
}

func (a *app) run(ctx context.Context, args []string) error {
	fs := newFlags("run")
	slice := fs.String("slice", "", "")
	item := fs.String("item", "", "")
	var options runOptions
	if err := a.parseRun(fs, &options, args); err != nil {
		return err
	}
	if err := a.resolveRunnerActor(ctx); err != nil {
		return err
	}
	b, err := a.claimWork(ctx, options.stage, options.runner, *slice, options.workstream, *item, options.assigned, options.githubLogin)
	if err != nil {
		if b.Claim.RunID != "" {
			a.closeRun(ctx, b.Claim.RunID, "", "brief could not be read")
		}
		return err
	}
	_, err = a.runClaim(ctx, b, options)
	return err
}

func (a *app) runClaim(ctx context.Context, b brief, options runOptions) (runResult, error) {
	var result runResult
	err := a.executeClaim(ctx, b, options, &result)
	return result, err
}

func (a *app) resumeClaim(ctx context.Context, record flow.RecoverableRun, options runOptions) (result runResult, runErr error) {
	if a.envSecrets == nil {
		a.envSecrets = a.environmentSecrets()
	}
	a.dispatchSecrets = &dispatchSecrets{tracked: record.DispatchTokensTracked}
	if options.githubToken != nil && !record.DispatchTokensTracked {
		return result, fmt.Errorf("cannot resume remote run without dispatch token protection; stop its remote task and reclaim the run")
	}
	for _, fingerprint := range record.DispatchTokenFingerprints {
		if !fingerprint.Valid() {
			return result, fmt.Errorf("invalid recovered dispatch token protection")
		}
		a.dispatchSecrets.addFingerprint(fingerprint)
	}
	if serviceStopping(ctx) {
		return runResult{leftOpen: true}, nil
	}
	path := "/v1/runs/" + escapePathSegment(record.RunID)
	runBrief := brief{resumed: true}
	var plan api.PlanningBrief
	var release api.ReleaseBrief
	var destination any = &runBrief.Brief
	switch record.Stage {
	case "plan":
		destination = &plan
	case "release":
		destination = &release
	}
	if err := a.client.Get(ctx, path+"/brief", destination); err != nil {
		if serviceStopping(ctx) && errors.Is(err, ctx.Err()) {
			return runResult{leftOpen: true}, nil
		}
		return result, err
	}
	switch record.Stage {
	case "plan":
		runBrief.Brief = api.PlanBriefClaim(plan.Claim).WithPlan(plan)
	case "release":
		runBrief.Brief = api.ReleaseBriefClaim(release.Claim).WithRelease(release)
	}
	ctx = context.WithValue(ctx, dispatchInvocationKey{}, dispatchInvocation{brief: runBrief, token: options.githubToken})
	files, env, cleanup, err := a.prepareRun(ctx, runBrief, options)
	if err != nil {
		return result, err
	}
	defer cleanup()
	defer a.finishRunPR(ctx, runBrief, options, files, &result, &runErr)
	note := "resumed polling remote task " + record.Task + " after service restart"
	task := remoteTask{Task: record.Task, Status: record.Status}
	var renewed flow.Result
	if err := a.client.Post(ctx, path+"/heartbeat", "", api.ReportRequest{Note: note}, &renewed); err != nil {
		if serviceStopping(ctx) && errors.Is(err, ctx.Err()) {
			result.leftOpen = true
			return result, nil
		}
		if flow.CodeOf(err) == flow.CodeConflict {
			return result, a.remoteAlreadyClosed(ctx, runBrief, options.runner, task.displayRef(), "", renewal{until: record.LeaseUntil}, err)
		}
		return result, err
	}
	var outputMu sync.Mutex
	a.out, a.errOut = guardedOutput(&outputMu, a.out), guardedOutput(&outputMu, a.errOut)
	fmt.Fprintln(a.errOut, "metronome run: "+note)
	monitor := a.startRenewal(ctx, record.RunID, options.every, heartbeatDeadline(renewed, record.LeaseUntil), true)
	runErr = a.finishRemoteTask(ctx, runBrief, options.runner, files.branch, env, options.poll, nil, task, true, remoteOutcome{}, monitor, &result)
	return result, runErr
}

type runFiles struct {
	dir, branch string
	summary     *os.File
}

func (a *app) prepareRun(ctx context.Context, b brief, options runOptions) (_ runFiles, _ []string, _ func(), err error) {
	var files runFiles
	if err := b.writeText(a.errOut); err != nil {
		return files, nil, nil, err
	}
	temp, err := os.MkdirTemp("", "metronome-run-")
	if err != nil {
		return files, nil, nil, err
	}
	cleanup := func() {
		if files.summary != nil {
			files.summary.Close()
		}
		_ = skillTreeMode(filepath.Join(temp, "skill"), false)
		os.RemoveAll(temp)
	}
	defer func() {
		if err != nil {
			cleanup()
		}
	}()
	dir, err := filepath.Abs(temp)
	if err != nil {
		return files, nil, nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return files, nil, nil, err
	}
	temp = dir
	briefPath, branchPath := filepath.Join(dir, "brief.json"), filepath.Join(dir, "branch")
	if b.Plan != nil {
		branchPath = filepath.Join(dir, "plan.json")
	} else if b.Release != nil {
		branchPath = filepath.Join(dir, "release.json")
	}
	repliesPath := filepath.Join(dir, "replies.json")
	if b.Plan == nil && b.Release == nil {
		if err := os.WriteFile(repliesPath, nil, 0600); err != nil {
			return files, nil, nil, err
		}
	}
	var data bytes.Buffer
	if err := writeJSON(&data, b); err != nil {
		return files, nil, nil, err
	}
	if err := os.WriteFile(briefPath, data.Bytes(), 0o600); err != nil {
		return files, nil, nil, err
	}
	if err := os.WriteFile(branchPath, nil, 0o600); err != nil {
		return files, nil, nil, err
	}
	files.dir, files.branch = dir, branchPath
	env := append(withoutMetronomeCredentials(githubapp.WithoutAppSettings(a.secretFileEnv(a.withAmbientGitHub(a.inheritedEnviron())))),
		"METRONOME_RUN_ID="+b.Claim.RunID,
		"METRONOME_RUN_AS="+b.Claim.RunAs,
		"METRONOME_SLICE_ID="+b.Claim.SliceID,
		"METRONOME_RUNNER="+options.runner,
		"METRONOME_BRIEF="+briefPath,
		"METRONOME_BRANCH_FILE="+branchPath,
		"METRONOME_REPLIES_FILE="+repliesPath,
		"METRONOME_URL="+a.runnerURL(),
		"METRONOME_ACTOR="+a.client.Actor,
	)
	env = withLoopEnv(env, options.env)
	if b.runToken != "" && oidc.SecureURL(a.runnerURL()) {
		env = append(env, "METRONOME_RUN_TOKEN="+b.runToken)
	}
	env = slices.DeleteFunc(env, func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "METRONOME_SUMMARY_FILE", "METRONOME_STAGE", "METRONOME_ITEM_ID", "METRONOME_PLAN_FILE", "METRONOME_RELEASE_FILE":
			return true
		case "METRONOME_BRANCH_FILE", "METRONOME_REPLIES_FILE", "METRONOME_TASK":
			return b.Plan != nil || b.Release != nil
		default:
			return false
		}
	})
	if b.Plan != nil {
		env = append(env, "METRONOME_STAGE=plan", "METRONOME_ITEM_ID="+b.Claim.ItemID, "METRONOME_PLAN_FILE="+branchPath)
	} else if b.Release != nil {
		env = append(env, "METRONOME_STAGE=release", "METRONOME_ITEM_ID="+b.Claim.ItemID, "METRONOME_RELEASE_FILE="+branchPath)
	} else {
		files.summary, err = os.OpenFile(filepath.Join(dir, "summary"), os.O_CREATE|os.O_EXCL|os.O_RDONLY, 0600)
		if err != nil {
			return files, nil, nil, err
		}
		env = append(env, "METRONOME_SUMMARY_FILE="+files.summary.Name(), "METRONOME_STAGE=execute", "METRONOME_ITEM_ID="+b.Item.ID)
	}
	env = cleanDispatchEnv(a.extendChildEnv(env), options.githubToken)
	env = slices.DeleteFunc(env, func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return strings.HasPrefix(key, "METRONOME_SKILL_")
	})
	skillEnv, err := a.prepareSkill(ctx, b, options, dir)
	if err != nil {
		return files, nil, nil, errSkillDelivery
	}
	env = append(env, skillEnv...)
	return files, env, cleanup, nil
}

func (a *app) finishRunPR(ctx context.Context, b brief, options runOptions, files runFiles, result *runResult, runErr *error) {
	if errors.Is(result.wrapperErr, errArtifactCredential) {
		*runErr = exitStatus(1)
		return
	}

	if !result.stoppedByServer && files.summary != nil && options.openPR && result.branch != "" {
		if err := a.openSubmittedPR(ctx, b, result.branch, files.summary, options); err != nil {
			fmt.Fprintf(a.errOut, "metronome run: submitted %s on %s, but could not open a PR: %s; open one for branch %s in %s\n", b.Claim.RunID, result.branch, a.redact(err.Error()), prHead(b, result.branch), b.Slice.Repo)
			*runErr = exitStatus(1)
		}
	}
}

func (a *app) executeClaim(ctx context.Context, b brief, options runOptions, result *runResult) (runErr error) {
	if a.envSecrets == nil {
		a.envSecrets = a.environmentSecrets()
	}
	a.dispatchSecrets = &dispatchSecrets{}
	ctx = context.WithValue(ctx, dispatchInvocationKey{}, dispatchInvocation{brief: b, token: options.githubToken})
	runner, every, poll, args := options.runner, options.every, options.poll, options.args
	runID := b.Claim.RunID
	started := false
	defer func() {
		if !started {
			a.closeRunWith(ctx, runID, "", "command could not be started", options.remote)
		}
	}()
	var signals <-chan os.Signal
	if !a.group {
		local := make(chan os.Signal, 1)
		signal.Notify(local, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(local)
		signals = local
	}
	prepareCtx := ctx
	stopPreparation := func() {}
	if !a.group && b.Claim.SkillPin != nil && !b.resumed {
		prepareCtx, stopPreparation = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	}
	files, env, cleanup, err := a.prepareRun(prepareCtx, b, options)
	if err == nil && b.Claim.SkillPin != nil && !b.resumed && prepareCtx.Err() != nil {
		cleanup()
		err = errSkillDelivery
	}
	stopPreparation()
	if err != nil {
		if errors.Is(err, errSkillDelivery) && !b.resumed {
			started = true
			releaseErr := a.releaseSkillFailure(ctx, b)
			return errors.Join(err, releaseErr)
		}
		return err
	}
	defer cleanup()
	defer a.finishRunPR(ctx, b, options, files, result, &runErr)
	branchPath := files.branch
	cmd := runnerCommand(args[0], args[1:]...)
	var outputMu sync.Mutex
	a.out, a.errOut = guardedOutput(&outputMu, a.out), guardedOutput(&outputMu, a.errOut)
	var monitor *leaseMonitor
	if options.githubToken != nil {
		monitor = a.startRenewal(ctx, runID, every, b.Claim.LeaseUntil, poll > 0)
		defer monitor.stop()
	}
	cmd.Env = a.invocationEnv(ctx, env)
	passRunToken := b.runToken != "" && oidc.SecureURL(a.runnerURL())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, a.out, a.errOut
	if passRunToken || options.githubToken != nil {
		stdout := &runTokenOutput{out: a.out, token: b.runToken, tokens: a.dispatchSecrets.snapshot(), redact: a.redact, holdback: max(0, a.dispatchSecrets.maxLength()-1), boundary: a.dispatchSecrets.safeBoundary}
		stderr := &runTokenOutput{out: a.errOut, token: b.runToken, tokens: a.dispatchSecrets.snapshot(), redact: a.redact, holdback: max(0, a.dispatchSecrets.maxLength()-1), boundary: a.dispatchSecrets.safeBoundary}
		cmd.Stdout, cmd.Stderr = stdout, stderr
		defer func() {
			if err := errors.Join(stdout.flush(), stderr.flush()); err != nil {
				result.wrapperErr = errors.Join(result.wrapperErr, err)
				if runErr == nil {
					runErr = err
				}
			}
		}()
	}
	remoteErrOut := cmd.Stderr
	var childStderr *prefixedOutput
	var tail *stderrTail
	if a.group {
		// Keep child fragments separate from renewal and close diagnostics.
		childStderr = &prefixedOutput{writer: cmd.Stderr}
		tail = &stderrTail{token: b.runToken, unsafe: a.unsafeArtifact}
		cmd.Stderr = io.MultiWriter(childStderr, tail)
	}
	var submitOutput remoteOutput
	if poll > 0 {
		cmd.Env = slices.DeleteFunc(cmd.Env, func(entry string) bool { return strings.HasPrefix(entry, "METRONOME_TASK=") })
		cmd.Stdout = &submitOutput
	}
	if a.group {
		cmd.Stdin = nil
		startInOwnGroup(cmd)
	}
	terminal := !a.group && a.terminal()
	var output commandOutput
	if poll == 0 {
		if err := output.prepare(cmd); err != nil {
			return err
		}
	}
	if err := cmd.Start(); err != nil {
		output.closeWriters()
		_, _ = output.finish()
		return err
	}
	started = true
	if monitor == nil {
		monitor = a.startRenewal(ctx, runID, every, b.Claim.LeaseUntil, poll > 0)
		defer monitor.stop()
	}
	output.closeWriters()
	var outcome commandOutcome
	if poll > 0 {
		outcome.code = a.waitCommand(ctx, cmd, signals, terminal)
	} else {
		outcome = a.waitLocalCommand(ctx, cmd, signals, terminal, monitor.serverStop)
		forced, outputErr := output.finish()
		result.wrapperErr = errors.Join(outcome.err, outputErr)
		if forced && !outcome.stopped {
			fmt.Fprintf(a.errOut, "metronome run: run %s output drain timed out; closed inherited output pipes\n", runID)
		}
	}
	code := outcome.code
	if childStderr != nil {
		if err := childStderr.flush(); err != nil {
			result.wrapperErr = errors.Join(result.wrapperErr, err)
			defer func() {
				if runErr == nil {
					runErr = err
				}
			}()
		}
	}
	if !outcome.stopped && tail != nil && cmd.ProcessState != nil && cmd.ProcessState.Exited() && cmd.ProcessState.ExitCode() > 0 && ctx.Err() == nil {
		result.stderr = tail.finish()
	}
	if a.group && ctx.Err() != nil && code == 0 {
		code = 128 + int(syscall.SIGTERM)
	}
	if poll > 0 {
		remote := *a
		remote.errOut = remoteErrOut
		return remote.finishRemote(ctx, b, runner, files, env, poll, signals, code, &submitOutput, monitor, result)
	}
	result.childExitedZero = code == 0 && outcome.err == nil
	lease := monitor.stop()
	result.closedReason = lease.reason
	if outcome.stopped {
		result.stoppedByServer = true
		if code != 0 {
			return exitStatus(code)
		}
		return result.wrapperErr
	}
	if outputErr := result.wrapperErr; outputErr != nil {
		defer func() {
			if runErr == nil {
				runErr = outputErr
			}
		}()
	}
	// Artifact and output failures must never qualify as a clean superseded exit.
	if result.childExitedZero {
		result.wrapperErr = errors.Join(result.wrapperErr, validateRunArtifacts(b, branchPath, filepath.Join(files.dir, "replies.json"), a))
	}
	if lease.closed && neutralServerCloseReason(lease.reason) && result.wrapperErr == nil {
		result.supersededClose = true
	}
	if !lease.closed {
		var branch, reason string
		if code == 0 {
			if b.Plan != nil {
				branch = branchPath
				reason = "no plan in $METRONOME_PLAN_FILE"
			} else if b.Release != nil {
				branch = branchPath
				reason = "invalid release report in $METRONOME_RELEASE_FILE"
			} else {
				var refused bool
				branch, refused = a.readBranch(branchPath, b.runToken)
				reason = "no branch in $METRONOME_BRANCH_FILE"
				if refused {
					reason = refusedBranchReason
					code = 1
				}
			}
		} else {
			reason = exitStatus(code).Error()
		}
		if err := a.closeAfterExit(ctx, b, runner, branch, reason, lease.until, signals, result, "", filepath.Join(files.dir, "replies.json")); err != nil && code == 0 {
			code = 1
		}
	} else if (b.Plan != nil || b.Release != nil) && code == 0 {
		if err := a.remoteAlreadyClosed(ctx, b, runner, "", branchPath, lease, nil); err != nil {
			result.wrapperErr = errors.Join(result.wrapperErr, err)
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

func (a *app) runnerURL() string {
	if a.childURL != "" {
		return a.childURL
	}
	return a.client.BaseURL
}

func (a *app) signalCommand(cmd *exec.Cmd, sig os.Signal) error {
	if a.group {
		return signalGroup(cmd, sig)
	}
	return signalProcess(cmd, sig)
}

const childOutputWait = 5 * time.Second

func runnerCommand(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.WaitDelay = childOutputWait
	return cmd
}

func (a *app) waitCommand(ctx context.Context, cmd *exec.Cmd, signals <-chan os.Signal, terminal bool) int {
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	cancelled := ctx.Done()
	for {
		select {
		case sig := <-signals:
			if forwards(sig, terminal) {
				_ = a.signalCommand(cmd, sig)
			}
		case <-cancelled:
			_ = a.signalCommand(cmd, syscall.SIGTERM)
			cancelled = nil
		case err := <-waited:
			if err == nil {
				return 0
			}
			if errors.Is(err, exec.ErrWaitDelay) {
				fmt.Fprintf(a.errOut, "metronome run: command exited; stopped waiting after %s for processes it left holding its output\n", childOutputWait)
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
	reason  string
	expired bool
	until   time.Time
}

type leaseMonitor struct {
	done       chan struct{}
	serverStop chan struct{}
	cancel     context.CancelFunc
	result     renewal
}

func (a *app) startRenewal(ctx context.Context, runID string, every time.Duration, until time.Time, remote bool) *leaseMonitor {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	monitor := &leaseMonitor{done: make(chan struct{}), serverStop: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(monitor.done)
		monitor.result = a.renew(ctx, runID, every, until, remote)
		if !remote && serverStopReason(monitor.result.reason) {
			close(monitor.serverStop)
		}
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
	var lastCriteriaRevision int64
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
			err := a.client.Post(requestCtx, "/v1/runs/"+escapePathSegment(runID)+"/heartbeat", "", api.ReportRequest{}, &result)
			if cancel != nil {
				cancel()
			}
			if flow.CodeOf(err) == flow.CodeConflict {
				fmt.Fprintf(a.errOut, "metronome run: run %s is closed; stopped renewing: %v\n", runID, err)
				return renewal{closed: true, reason: heartbeatCloseReason(err, runID), until: leaseUntil}
			}
			if err != nil && ctx.Err() == nil {
				fmt.Fprintf(a.errOut, "metronome run: renew %s: %v\n", runID, err)
			}
			if err == nil {
				if result.CriteriaRevision != nil && *result.CriteriaRevision > lastCriteriaRevision {
					for _, note := range result.Notes {
						fmt.Fprintln(a.errOut, "metronome run: "+note)
					}
					lastCriteriaRevision = *result.CriteriaRevision
				}
				leaseUntil = heartbeatDeadline(result, leaseUntil)
				if remote {
					deadline.Reset(leaseUntil.Add(closeLeaseGrace).Sub(a.now()))
				}
			}
		}
	}
}

func (a *app) readBranch(path, runToken string) (branch string, refused bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(a.errOut, "metronome run: read branch: %v\n", err)
		}
		return "", false
	}
	branch = strings.TrimSpace(string(data))
	if (runToken != "" && strings.Contains(branch, runToken)) || a.unsafeArtifact(branch) {
		fmt.Fprintln(a.errOut, "metronome run: $METRONOME_BRANCH_FILE contains a credential (a run token or GitHub token); not submitting it")
		return "", true
	}
	if strings.ContainsAny(branch, "\r\n") {
		fmt.Fprintln(a.errOut, "metronome run: branch file contains multiple lines")
		return "", false
	}
	return branch, false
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
	var result flow.Result
	var response any
	if close.action == "propose" || close.action == "submit" {
		response = &result
	}
	err := a.client.Post(ctx, "/v1/runs/"+escapePathSegment(close.runID)+"/"+close.action, requestID, close.body, response)
	if err == nil {
		if close.action == "submit" {
			for _, note := range result.Notes {
				fmt.Fprintln(a.errOut, "metronome run: "+note)
			}
		}
		message := close.message
		if planApprovedAutomatically(result) {
			message += " (approved automatically by the workstream's plan gate)"
		}
		fmt.Fprintln(a.errOut, "metronome run: "+message)
	}
	return err
}

func planApprovedAutomatically(result flow.Result) bool {
	for _, event := range result.Events {
		if event.Type == flow.EvPlanAutoApproved {
			return true
		}
	}
	return false
}

func (a *app) reportCloseError(close runClose, err error) error {
	if err != nil {
		fmt.Fprintf(a.errOut, "metronome run: could not %s run %s: %v\n", close.action, close.target, err)
	}
	return err
}

func (a *app) closeRun(ctx context.Context, runID, branch, reason string) error {
	return a.closeRunWith(ctx, runID, branch, reason, false)
}

func (a *app) closeRunWith(ctx context.Context, runID, branch, reason string, remoteTerminated bool) error {
	close := newRunClose(runID, branch, reason)
	if close.action == "release" {
		close.body = api.ReleaseRequest{RemoteTerminated: remoteTerminated}
	}
	return a.reportCloseError(close, a.closeAttempt(context.WithoutCancel(ctx), close, ""))
}

func readReplies(path string, checks ...func(string) bool) ([]flow.ReviewReply, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err := checkArtifact(data, checks...); err != nil {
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

func (a *app) closeAfterExit(ctx context.Context, b brief, runner, branch, reason string, leaseUntil time.Time, signals <-chan os.Signal, result *runResult, remoteRef string, replyPaths ...string) error {
	if !a.group {
		select {
		case <-signals:
		default:
		}
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		select {
		case <-signals:
			cancel()
		case <-a.abortClose:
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
	if b.Release != nil {
		operation = newRunClose(b.Claim.RunID, "", reason)
		if branch != "" {
			report, err := readReleaseReport(branch, a.unsafeArtifact)
			if err != nil {
				replyErr = err
				const note = "invalid release report in $METRONOME_RELEASE_FILE"
				fmt.Fprintln(a.errOut, "metronome run: invalid release report:", a.redact(err.Error()))
				operation = newRunClose(b.Claim.RunID, "", note)
				if remoteRef != "" {
					noteCtx, stopNote := context.WithTimeout(ctx, closeAttemptTimeout)
					_ = a.client.Post(noteCtx, "/v1/runs/"+escapePathSegment(b.Claim.RunID)+"/heartbeat", "", api.ReportRequest{Note: note}, nil)
					stopNote()
				}
			} else {
				operation = runClose{runID: b.Claim.RunID, action: "release-report", target: b.Claim.RunID, wanted: "report release", message: "reported " + report.Outcome + " for " + b.Claim.ItemID, body: api.ReleaseReportRequest{ReleaseReport: report}}
			}
			branch = ""
		}
	} else if b.Plan != nil {
		operation = newRunClose(b.Claim.RunID, "", reason)
		if branch != "" {
			plan, err := readPlan(branch, a.unsafeArtifact)
			if os.IsNotExist(err) {
				err = nil
			}
			if err != nil {
				replyErr = err
				a.reportPlanFailure(ctx, b.Claim.RunID, err)
			} else if len(plan.Slices) > 0 {
				operation = runClose{runID: b.Claim.RunID, action: "propose", target: b.Claim.ItemID, wanted: "propose plan", message: "proposed plan for " + b.Claim.ItemID, body: api.RunProposeRequest{ItemID: b.Claim.ItemID, Slices: plan.Slices, Decisions: plan.Decisions}}
			} else {
				branch = ""
			}
		}
	} else if branch != "" && len(replyPaths) > 0 {
		var replies []flow.ReviewReply
		replies, replyErr = readReplies(replyPaths[0], a.unsafeArtifact)
		if errors.Is(replyErr, errArtifactCredential) {
			return errors.Join(replyErr, a.closeRun(ctx, b.Claim.RunID, "", "reply artifact contained a credential"))
		}
		if os.IsNotExist(replyErr) {
			replyErr = nil
		}
		if replyErr == nil {
			if err := flow.ValidateReplyShape(replies); err != nil {
				return errors.Join(replyErr, a.reportCloseError(operation, err))
			}
			replyErr = flow.ValidateReplyNotes(replies)
		}
		if replyErr != nil {
			replies = nil
			fmt.Fprintln(a.errOut, replyErr)
		}
		operation.body = api.SubmitRequest{Branch: branch, Replies: replies}
	}
	switch body := operation.body.(type) {
	case api.SubmitRequest:
		body.RemoteTerminated = result.remoteTerminated
		operation.body = body
	case api.RunProposeRequest:
		body.RemoteTerminated = result.remoteTerminated
		operation.body = body
	case api.ReleaseReportRequest:
		body.RemoteTerminated = result.remoteTerminated
		operation.body = body
	}
	if operation.action == "release" {
		operation.body = api.ReleaseRequest{RemoteTerminated: result.remoteTerminated}
	}
	attemptCtx := ctx
	usedRunToken := false
	if operation.action == "propose" && oidc.SecureURL(a.client.BaseURL) {
		if b.runToken == "" && !b.resumed {
			err := fmt.Errorf("planning claim %s did not return a run token; no proposal sent", b.Claim.RunID)
			a.recoverPlan(b, runner, branch, err.Error())
			_ = a.closeRun(ctx, b.Claim.RunID, "", "missing planning run token")
			return err
		}
		if b.runToken != "" {
			attemptCtx = withHeldRunToken(ctx, b.runToken)
			usedRunToken = true
		}
	} else if operation.action == "release-report" && b.runToken != "" && oidc.SecureURL(a.client.BaseURL) {
		attemptCtx = withHeldRunToken(ctx, b.runToken)
		usedRunToken = true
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
		err = a.closeAttempt(attemptCtx, operation, requestID)
		if err == nil {
			if operation.action == "submit" {
				result.branch = branch
			}
			result.action = operation.action
			return replyErr
		}
		var status *api.StatusError
		if errors.As(err, &status) && status.Code < http.StatusInternalServerError {
			if operation.action == "propose" && status.Code == http.StatusUnauthorized {
				return errors.Join(replyErr, a.reconcileProposal(ctx, b, runner, branch, err, usedRunToken, result))
			}
			if operation.action == "release-report" && status.Code == http.StatusUnauthorized && usedRunToken && replyErr == nil {
				a.confirmSuperseded(ctx, b.Claim.RunID, result)
			}
			if operation.action == "release-report" && flow.CodeOf(err) == flow.CodeInvalid {
				_ = a.closeRunWith(ctx, b.Claim.RunID, "", "invalid release report", result.remoteTerminated)
				return err
			}
			if b.Plan != nil && operation.action == "propose" && flow.CodeOf(err) == flow.CodeInvalid {
				a.reportPlanFailure(ctx, b.Claim.RunID, err)
				_ = a.closeRunWith(ctx, b.Claim.RunID, "", "invalid plan", result.remoteTerminated)
				return err
			}
			if flow.CodeOf(err) == flow.CodeConflict {
				readCtx, stopRead := context.WithTimeout(ctx, closeAttemptTimeout)
				var run flow.Run
				readErr := a.client.Get(readCtx, "/v1/runs/"+escapePathSegment(b.Claim.RunID), &run)
				stopRead()
				if readErr == nil && run.ID == b.Claim.RunID && run.Closed && neutralServerCloseReason(run.ClosedReason) && replyErr == nil {
					result.supersededClose = true
					result.closedReason = run.ClosedReason
				}
				if readErr != nil {
					result.wrapperErr = errors.Join(result.wrapperErr, readErr)
				}
				if readErr == nil && remoteRef != "" {
					switch run.ClosedReason {
					case flow.CloseSuperseded, flow.CloseSliceDropped:
						return a.remoteUncollected(remoteRef, run.ClosedReason)
					case flow.CloseFlagged:
						return nil
					}
				}
				if readErr == nil && run.ClosedReason == flow.CloseLeaseExpired {
					a.reportExpired(b, runner, branch, run.LeaseUntil)
					if branch == "" && operation.action != "release-report" {
						return nil
					}
					return err
				}
				if readErr == nil && run.Closed {
					fmt.Fprintf(a.errOut, "metronome run: run %s was already closed (wanted to %s): %v\n", operation.runID, operation.wanted, err)
					return replyErr
				}
				if readErr == nil {
					fmt.Fprintf(a.errOut, "metronome run: run %s remains open until %s; renewal has stopped; retry the corrected request or run metronome drop %s\n", run.ID, run.LeaseUntil.UTC().Format(time.RFC3339), run.ID)
				} else {
					fmt.Fprintf(a.errOut, "metronome run: could not confirm whether run %s is closed: %v\n", operation.runID, readErr)
				}
			}
			return errors.Join(replyErr, a.reportCloseError(operation, err))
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
		if b.Release != nil && operation.action == "release-report" {
			fmt.Fprintf(a.errOut, "metronome run: gave up reporting release for %s after %s (%s); retry release report under run %s before %s\n", b.Claim.ItemID, elapsed, cause, b.Claim.RunID, deadline)
		} else if b.Plan != nil {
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

func (a *app) reconcileProposal(ctx context.Context, b brief, runner, path string, err error, usedRunToken bool, result *runResult) error {
	readCtx, cancel := context.WithTimeout(ctx, closeAttemptTimeout)
	defer cancel()
	var run flow.Run
	if readErr := a.client.Get(readCtx, "/v1/runs/"+escapePathSegment(b.Claim.RunID), &run); readErr == nil {
		if usedRunToken && run.ID == b.Claim.RunID && run.Closed && neutralServerCloseReason(run.ClosedReason) {
			result.supersededClose = true
			result.closedReason = run.ClosedReason
		}
		if run.Closed && (run.ClosedReason == flow.CloseProposed || run.ClosedReason == flow.CloseFlagged) {
			fmt.Fprintf(a.errOut, "metronome run: run %s was already closed (wanted to propose plan)\n", b.Claim.RunID)
			return nil
		}
		if run.ClosedReason == flow.CloseLeaseExpired || (!run.Closed && !a.now().Before(run.LeaseUntil)) {
			a.reportExpired(b, runner, path, run.LeaseUntil)
			return err
		}
	}
	a.recoverPlan(b, runner, path, fmt.Sprintf("the service refused the run token for %s and the proposal could not be confirmed", b.Claim.RunID))
	return err
}

func (a *app) reportExpired(b brief, runner, branch string, leaseUntil time.Time) {
	if b.Release != nil {
		fmt.Fprintf(a.errOut, "metronome run: lease expired on %s; item %s remains in Release and can be claimed again\n", b.Claim.RunID, b.Claim.ItemID)
		return
	}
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
