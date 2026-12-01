//go:build unix

package cli_test

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func dispatchSignal(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
}

func TestDispatchFirstSignalDrains(t *testing.T) {
	e := newBriefEnv(t)
	cmd := startRun(e, append(dispatchArgs("--"), helper(t, "wait", filepath.Join(e.dir, "ready"), filepath.Join(e.dir, "go"), "branch", "example")...)...)
	waitFor(t, func() bool { return fileExists(filepath.Join(e.dir, "ready")) })
	dispatchSignal(t)
	waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "waiting for 1 running") })
	writeRemote(e, "go", "")
	cmd.expectExit(t, 0)
	assertRunClosed(e, flow.CloseSubmitted, "example")
	if strings.Count(cmd.errOut.String(), "metronome dispatch: run R2") != 0 {
		t.Fatal(cmd.errOut.String())
	}
}

func TestDispatchSignalsReachGrandchildAndClose(t *testing.T) {
	for _, abort := range []bool{false, true} {
		e := newBriefEnv(t)
		if abort {
			transport := e.http.Transport
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if isCloseRequest(req) {
					return nil, errors.New("unavailable")
				}
				return transport.RoundTrip(req)
			})
		}
		cmd := startRun(e, dispatchArgs("--", "sh", "-c", `trap ':' TERM; "$1" trap "$2/ready" "$2/signal"; exit 7`, "sh", helper(t)[0], e.dir)...)
		waitFor(t, func() bool { return fileExists(filepath.Join(e.dir, "ready")) })
		dispatchSignal(t)
		waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "waiting for 1 running") })
		dispatchSignal(t)
		waitFor(t, func() bool { return fileExists(filepath.Join(e.dir, "signal")) })
		if abort {
			waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "retrying in") })
			dispatchSignal(t)
		}
		cmd.expectExit(t, 1)
		if !abort {
			assertRunClosed(e, flow.CloseReleased, "")
		}
	}
}
