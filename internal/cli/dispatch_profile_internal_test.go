package cli

import (
	"context"
	"io"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/instance"
)

func TestProfileOneLine(t *testing.T) {
	if got := oneLine("start\r\n\v\f\u0085\u2028\u2029next\tpart\x00end\r\n  "); got != "start; next part end" {
		t.Fatalf("unexpected record: %q", got)
	}
}

func TestProfileGateAdmission(t *testing.T) {
	gate := profileGate{ch: make(chan struct{})}
	if !gate.admit() {
		t.Fatal("closed before broadcast")
	}
	local := app{
		out: io.Discard, errOut: io.Discard,
		client: &api.Client{BaseURL: "https://example.com", Token: func(context.Context) (string, error) {
			t.Fatal("dispatch attempted a claim after broadcast")
			return "", nil
		}},
	}
	var trigger stopTrigger
	hooks := stageHooks{
		drain: gate.ch,
		admit: func() bool {
			gate.broadcast()
			gate.broadcast()
			return gate.admit()
		},
		stopped: func(stopped stopTrigger) { trigger = stopped },
	}
	if err := local.dispatchRuns(t.Context(), instance.DefaultDispatcher(), runOptions{stage: "execute"}, nil, &hooks); err != nil || trigger.kind != stopDrained {
		t.Fatalf("trigger = %+v, error = %v", trigger, err)
	}
}
