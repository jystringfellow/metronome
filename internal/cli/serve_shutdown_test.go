package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestServeLoopJoinDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	finished, overdue := make(chan struct{}), make(chan struct{})
	close(finished)
	defer close(overdue)
	stopped := false
	done := make(chan error, 1)
	go func() {
		done <- joinServeLoops(ctx, func() { stopped = true }, serveLoopExit{"tick", finished}, serveLoopExit{"configured loops", overdue}, serveLoopExit{"stored loops", overdue})
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) || !stopped || !strings.Contains(err.Error(), "configured loops") || !strings.Contains(err.Error(), "stored loops") {
			t.Fatalf("overdue loops: %v (admission closed=%v)", err, stopped)
		}
	case <-time.After(time.Second):
		t.Fatal("loop join exceeded graceful deadline")
	}
	// The loop remains unfinished: joining it must not prevent release after expiry.
	select {
	case <-overdue:
		t.Fatal("fixture unexpectedly completed")
	default:
	}
}

// Lifecycle probes must assert the readiness HTTP contract, including 503 bodies.
func TestServeReadinessStates(t *testing.T) {
	for _, tc := range []struct {
		state string
		code  int
	}{
		{"standby", http.StatusOK},
		{"taking_over", http.StatusOK},
		{"ready", http.StatusOK},
		{"draining", http.StatusServiceUnavailable},
		{"fenced", http.StatusServiceUnavailable},
		{"stopped", http.StatusServiceUnavailable},
		{"starting", http.StatusServiceUnavailable},
	} {
		t.Run(tc.state, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = fmt.Fprintf(w, `{"status":%q}`, tc.state)
			}))
			defer server.Close()
			cliPostgresState(t, server.URL, tc.state)
		})
	}
}
