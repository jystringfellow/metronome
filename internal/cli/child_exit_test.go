package cli

import (
	"errors"
	"fmt"
	"syscall"
	"testing"
)

// DescribeChildExit decodes the wrapper's 128+N convention (commandExit) into the signal.
func DescribeChildExit(code int) string {
	if code <= 128 || code >= 128+65 {
		return fmt.Sprintf("exit %d", code)
	}
	sig := syscall.Signal(code - 128)
	text := fmt.Sprintf("exit %d: child killed by signal %d (%v)", code, int(sig), sig)
	if sig == syscall.SIGSEGV {
		// Children of a Go parent on darwin segfault at start with no output.
		text += "; see https://github.com/golang/go/issues/78627"
	}
	return text
}

func describeFinished(result finishedRun) string {
	exit := "no exit status"
	var status exitStatus
	if errors.As(result.err, &status) {
		exit = DescribeChildExit(int(status))
	}
	return fmt.Sprintf("%s; run %s reason %q, err %v, stderr %q", exit, result.id, result.reason, result.err, result.stderr)
}

func TestDescribeChildExit(t *testing.T) {
	for code, want := range map[int]string{
		0:   "exit 0",
		3:   "exit 3",
		128: "exit 128",
		139: "exit 139: child killed by signal 11 (" + syscall.Signal(11).String() + "); see https://github.com/golang/go/issues/78627",
		143: "exit 143: child killed by signal 15 (" + syscall.Signal(15).String() + ")",
		255: "exit 255",
	} {
		if got := DescribeChildExit(code); got != want {
			t.Errorf("DescribeChildExit(%d) = %q, want %q", code, got, want)
		}
	}
	result := finishedRun{id: "R1", reason: "released", err: errors.Join(exitStatus(139), errors.New("read failed")), stderr: ""}
	if got := describeFinished(result); got != `exit 139: child killed by signal 11 (`+syscall.Signal(11).String()+`); see https://github.com/golang/go/issues/78627; run R1 reason "released", err command exited 139
read failed, stderr ""` {
		t.Fatal(got)
	}
}
