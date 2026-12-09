package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

var serverStopGrace = 30 * time.Second

// localCommandLifecycle is a test barrier at the wait/stop boundary.
var localCommandLifecycle func(string)

// Own the copy pipes so Wait observes leader exit independently of inherited
// descriptors held by descendants. Direct file output keeps its usual behavior.
type commandPipe struct {
	reader, writer *os.File
	done           chan error
}

type commandOutput struct{ pipes []commandPipe }

// Distinguish our forced reader close from a genuine destination-write error.
// Both can otherwise surface as os.ErrClosed from io.Copy.
type commandReadError struct{ error }

func (err commandReadError) Unwrap() error { return err.error }

type commandReader struct{ io.Reader }

func (reader commandReader) Read(data []byte) (int, error) {
	n, err := reader.Reader.Read(data)
	if err != nil && err != io.EOF {
		err = commandReadError{err}
	}
	return n, err
}

func (output *commandOutput) prepare(cmd *exec.Cmd) error {
	for _, destination := range []*io.Writer{&cmd.Stdout, &cmd.Stderr} {
		if *destination == nil {
			continue
		}
		if _, direct := (*destination).(*os.File); direct {
			continue
		}
		reader, writer, err := os.Pipe()
		if err != nil {
			output.closeWriters()
			_, _ = output.finish()
			return err
		}
		done := make(chan error, 1)
		target := *destination
		go func() { _, err := io.Copy(target, commandReader{reader}); done <- err }()
		output.pipes = append(output.pipes, commandPipe{reader, writer, done})
		*destination = writer
	}
	return nil
}

func (output *commandOutput) closeWriters() {
	for _, pipe := range output.pipes {
		_ = pipe.writer.Close()
	}
}

func (output *commandOutput) finish() (forced bool, result error) {
	timer := time.NewTimer(min(serverStopGrace, 5*time.Second))
	defer timer.Stop()
	forcedClose := make([]bool, len(output.pipes))
	for index, pipe := range output.pipes {
		var err error
		select {
		case err = <-pipe.done:
		case <-timer.C:
			forced = true
			for pendingIndex, pending := range output.pipes {
				// A reader closed before the deadline can already have a genuine
				// error queued. Suppress only errors from readers we close here.
				forcedClose[pendingIndex] = pending.reader.Close() == nil
			}
			err = <-pipe.done
		}
		var readErr commandReadError
		if !(forcedClose[index] && errors.As(err, &readErr) && errors.Is(readErr.error, os.ErrClosed)) {
			result = errors.Join(result, err)
		}
		_ = pipe.reader.Close()
	}
	return forced, result
}

type commandOutcome struct {
	code    int
	stopped bool
	err     error
}

func commandExit(cmd *exec.Cmd, err error) commandOutcome {
	outcome := commandOutcome{}
	if err == nil {
		return outcome
	}
	if cmd.ProcessState != nil {
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			outcome.code = 128 + int(status.Signal())
			return outcome
		}
		if code := cmd.ProcessState.ExitCode(); code > 0 {
			outcome.code = code
			return outcome
		}
	}
	outcome.code, outcome.err = 1, err
	return outcome
}

// Cancellation is deliberately separate from server closure: shutdown alone
// sends TERM, with no force-kill deadline.
func (a *app) waitLocalCommand(ctx context.Context, cmd *exec.Cmd, signals <-chan os.Signal, terminal bool, stop <-chan struct{}) commandOutcome {
	hook := localCommandLifecycle
	waited := make(chan commandOutcome, 1)
	go func() {
		if hook != nil {
			hook("before wait")
		}
		waited <- commandExit(cmd, cmd.Wait())
		if hook != nil {
			hook("waited")
		}
	}()
	cancelled := ctx.Done()
	var deadline *time.Timer
	var expired <-chan time.Time
	stopped := false
	var signalErr error
	defer func() {
		if deadline != nil {
			deadline.Stop()
		}
	}()
	finish := func(outcome commandOutcome) commandOutcome {
		outcome.stopped = stopped
		outcome.err = errors.Join(outcome.err, signalErr)
		if stopped && a.group {
			// The leader can exit before a TERM-ignoring descendant, even when
			// every output descriptor has already closed.
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for groupAlive(cmd) {
				select {
				case <-expired:
					err := killGroup(cmd)
					if err != nil && err != syscall.ESRCH {
						outcome.err = errors.Join(outcome.err, err)
					}
					return outcome
				case <-tick.C:
				}
			}
		}
		return outcome
	}
	for {
		select {
		case outcome := <-waited:
			return finish(outcome)
		case <-stop:
			stop = nil
			if hook != nil {
				hook("stop")
			}
			// Observe exited leaders without reaping them; Cmd.Wait remains the
			// sole owner of the exit status, even while its goroutine is delayed.
			select {
			case outcome := <-waited:
				return finish(outcome)
			default:
			}
			if err := probeProcess(cmd); err != nil {
				if !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
					signalErr = fmt.Errorf("check command: %w", err)
					fmt.Fprintf(a.errOut, "metronome run: %v\n", signalErr)
				}
				continue
			}
			exited, err := commandExited(cmd.Process.Pid)
			if hook != nil {
				hook("probed")
			}
			if err != nil {
				signalErr = fmt.Errorf("check command exit: %w", err)
				fmt.Fprintf(a.errOut, "metronome run: %v\n", signalErr)
				continue
			}
			if exited {
				continue
			}
			if err := a.signalCommand(cmd, syscall.SIGTERM); err != nil {
				if !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
					signalErr = fmt.Errorf("stop command: %w", err)
				}
				continue
			}
			stopped = true
			deadline = time.NewTimer(serverStopGrace)
			expired = deadline.C
		case <-expired:
			// Kill the saved group even if the leader exits concurrently.
			err := a.signalCommand(cmd, syscall.SIGKILL)
			outcome := <-waited
			outcome.stopped = stopped
			if err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
				outcome.err = errors.Join(outcome.err, err)
			}
			return outcome
		case sig := <-signals:
			if forwards(sig, terminal) {
				_ = a.signalCommand(cmd, sig)
			}
		case <-cancelled:
			_ = a.signalCommand(cmd, syscall.SIGTERM)
			cancelled = nil
		}
	}
}

func serverStopReason(reason string) bool {
	return neutralServerCloseReason(reason) || reason == flow.CloseReleased || reason == flow.CloseLeaseExpired
}

func heartbeatCloseReason(err error, runID string) string {
	var failure *flow.Error
	if !errors.As(err, &failure) {
		return ""
	}
	prefix := "run " + runID + " is closed ("
	if !strings.HasPrefix(failure.Message, prefix) || !strings.HasSuffix(failure.Message, ")") {
		return ""
	}
	reason := strings.TrimSuffix(strings.TrimPrefix(failure.Message, prefix), ")")
	if strings.ContainsAny(reason, "() \n\r\t") {
		return ""
	}
	return reason
}

func (a *app) confirmSuperseded(ctx context.Context, id string, result *runResult) {
	read, cancel := context.WithTimeout(ctx, closeAttemptTimeout)
	defer cancel()
	var run flow.Run
	if err := a.client.Get(read, "/v1/runs/"+escapePathSegment(id), &run); err != nil {
		result.wrapperErr = errors.Join(result.wrapperErr, err)
	} else if run.ID == id && run.Closed && neutralServerCloseReason(run.ClosedReason) {
		result.supersededClose, result.closedReason = true, run.ClosedReason
	}
}

// Classification is stricter than the historical standalone exit convention
// for empty/malformed artifacts. Keep that convention while retaining evidence
// that an incomplete artifact cannot qualify as a clean superseded completion.
func validateRunArtifacts(b brief, path, replies string, a *app) error {
	summary, err := os.ReadFile(filepath.Join(filepath.Dir(path), "summary"))
	if err == nil {
		if err = checkArtifact(summary, a.unsafeArtifact); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	if b.Plan != nil {
		_, err := readPlan(path, a.unsafeArtifact)
		return err
	}
	if b.Release != nil {
		_, err := readReleaseReport(path, a.unsafeArtifact)
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	branch := strings.TrimSpace(string(data))
	if strings.ContainsAny(branch, "\r\n") || (b.runToken != "" && strings.Contains(branch, b.runToken)) || flow.HoldsRunToken(branch) || a.redact(branch) != branch {
		return errors.New("invalid branch file")
	}
	if branch != "" {
		values, err := readReplies(replies, a.unsafeArtifact)
		if os.IsNotExist(err) {
			err = nil
		}
		return errors.Join(err, flow.ValidateReplyShape(values), flow.ValidateReplyNotes(values))
	}
	return nil
}

// Only these server decisions can be neutral for a confirmed local completion.
func neutralServerCloseReason(reason string) bool {
	return reason == flow.CloseSuperseded || reason == flow.CloseSliceDropped
}
