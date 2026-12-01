package cli

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

type flushSink struct {
	attempts *[]string
	err      error
}

func (sink flushSink) Write(data []byte) (int, error) {
	*sink.attempts = append(*sink.attempts, string(data))
	if strings.HasPrefix(string(data), "example: partial ") {
		return 0, sink.err
	}
	return len(data), nil
}

func TestBuildLoopIgnoresDeferredFlushErrors(t *testing.T) {
	roundFailure := errors.New("private-value round failed")
	for _, tc := range []struct {
		name     string
		redact   func(string) string
		roundErr error
		wantLine string
		wantErr  string
	}{
		{name: "successful round", wantLine: "[redacted]"},
		{name: "app-redacted error", roundErr: roundFailure, wantLine: "[redacted]", wantErr: "[redacted] round failed"},
		{name: "loop-specific redaction", roundErr: roundFailure, wantLine: "[hidden]", wantErr: roundFailure.Error(),
			redact: func(text string) string { return strings.ReplaceAll(text, "private-value", "[hidden]") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts []string
			stdoutErr, stderrErr := errors.New("stdout sink failed"), errors.New("stderr sink failed")
			service := app{
				client: &api.Client{}, envSecrets: []string{"private-value"},
				out: flushSink{&attempts, stdoutErr}, errOut: flushSink{&attempts, stderrErr},
			}
			loop := service.buildLoop(supervise.Loop{Name: "example", Redact: tc.redact}, instance.Schedule{}, func(_ context.Context, local *app) error {
				if _, err := io.WriteString(local.out, "partial stdout private-value"); err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(local.errOut, "partial stderr private-value"); err != nil {
					t.Fatal(err)
				}
				if len(attempts) != 0 {
					t.Fatalf("partial lines reached the sinks before flush: %q", attempts)
				}
				return tc.roundErr
			})
			err := loop.Round(t.Context())
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
				t.Fatalf("round error = %v, want %q", err, tc.wantErr)
			}
			if tc.redact != nil && err != roundFailure {
				t.Fatalf("loop-specific round error lost its identity: %v", err)
			}
			if want := []string{"example: partial stderr " + tc.wantLine + "\n", "example: partial stdout " + tc.wantLine + "\n"}; !slices.Equal(attempts, want) {
				t.Fatalf("flush attempts = %q, want %q", attempts, want)
			}
		})
	}
}
