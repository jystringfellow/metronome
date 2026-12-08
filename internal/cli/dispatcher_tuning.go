package cli

import (
	"sync"

	"github.com/jystringfellow/metronome/internal/flow"
)

// dispatcherTuning publishes scheduling changes without cancelling held runs.
// Execution fields remain fixed for the lifetime of a dispatcher revision.
type dispatcherTuning struct {
	mu   sync.Mutex
	spec flow.DispatcherSpec
	wake chan struct{}
}

func newDispatcherTuning(spec flow.DispatcherSpec) *dispatcherTuning {
	return &dispatcherTuning{spec: spec, wake: make(chan struct{}, 1)}
}

func (t *dispatcherTuning) load() flow.DispatcherSpec {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.spec
}

func (t *dispatcherTuning) update(spec flow.DispatcherSpec) {
	t.mu.Lock()
	t.spec = spec
	t.mu.Unlock()
	select {
	case t.wake <- struct{}{}:
	default:
	}
}
