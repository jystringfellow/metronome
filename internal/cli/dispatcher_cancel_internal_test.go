package cli

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestRegisteredCancelArgvRedaction(t *testing.T) {
	const secret = "cancel-secret-value"
	registry, err := (instance.Config{Commands: []instance.RegisteredCommand{
		{Name: "worker", Kind: "dispatch", Command: []string{"acme-submit"}, Cancel: []string{"acme-cancel", secret}, Actor: "pat"},
	}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := registry.Resolve("default", "build", "dispatch", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &storedLoops{app: &app{}, registry: registry}
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command = "build", "worker"
	_, redact := s.loopEnvironment(spec.SourceSpec, instance.ResolvedSource{}, cmd, "")
	if got := redact("cancel ran " + secret); strings.Contains(got, secret) {
		t.Fatalf("loopRedactor kept cancel argv: %q", got)
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	health := supervise.NewHealth(time.Now, nil)
	super := supervise.New(ctx, supervise.Options{Health: health, Out: io.Discard, Err: io.Discard})
	const name = "stored dispatch default/build"
	defer super.Stop(name)
	super.Start(supervise.Loop{Name: name, Origin: "stored", Kind: "dispatch", Every: time.Hour, Redact: redact, Round: func(context.Context) error {
		return errors.New("cancel " + secret + " failed")
	}})
	deadline := time.Now().Add(10 * time.Second)
	for {
		loops := health.Snapshot().Loops
		if len(loops) == 1 && loops[0].LastError != "" {
			if strings.Contains(loops[0].LastError, secret) {
				t.Fatalf("loop health kept cancel argv: %q", loops[0].LastError)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("loop health did not report the failure")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCancelEnvironment(t *testing.T) {
	base := []string{"PATH=/bin", "METRONOME_RUN_TOKEN=mrt_example", "METRONOME_TASK=stale", "METRONOME_PARAM_OLD=stale", "ACME_KEY=kept"}
	got := cancelEnvironment(base, []string{"METRONOME_PARAM_REPO=acme/app"}, "T1")
	want := []string{"PATH=/bin", "ACME_KEY=kept", "METRONOME_PARAM_REPO=acme/app", "METRONOME_TASK=T1"}
	if !slices.Equal(got, want) {
		t.Fatalf("env = %q, want %q", got, want)
	}
}
