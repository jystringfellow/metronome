package cli

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunnerStopsWaitingForOutputHeldByDescendants(t *testing.T) {
	for _, tc := range descendantOutputCases() {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var stderr bytes.Buffer
			a := &app{errOut: guardedOutput(&mu, &stderr)}
			cmd := runnerCommand(tc.args[0], tc.args[1:]...)
			cmd.Stderr = a.errOut
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				time.AfterFunc(2*time.Second, cancel)
			}
			start := time.Now()
			code := a.waitCommand(ctx, cmd, nil, false)
			elapsed := time.Since(start)
			mu.Lock()
			out := stderr.String()
			mu.Unlock()
			if code != tc.code || elapsed > 15*time.Second {
				t.Fatalf("exit %d after %s, want %d: %s", code, elapsed, tc.code, out)
			}
			if tc.code == 0 && !strings.Contains(out, "stopped waiting") {
				t.Fatal(out)
			}
		})
	}
}

type descendantOutputCase struct {
	name   string
	args   []string
	cancel bool
	code   int
}
