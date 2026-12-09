package supervise

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

var ErrLoopStopped = errors.New("loop stopped")

type Loop struct {
	Skill                                         string
	Sandboxed                                     bool
	Name, Kind, Workstream, Target, Stage, Origin string
	Every                                         time.Duration
	Revision                                      int64
	Round                                         func(context.Context) error
	Redact                                        func(string) string
	// RetryOnSchedule waits for the next scheduled round after failure instead of backing off.
	RetryOnSchedule bool
}

type Options struct {
	Health   *Health
	Wait     func(context.Context, time.Duration) error
	Now      func() time.Time
	Out, Err io.Writer
}

type Supervisor struct {
	ctx     context.Context
	options Options
	mu      sync.Mutex
	output  sync.Mutex
	running map[string]runningLoop
}

type runningLoop struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

func New(ctx context.Context, options Options) *Supervisor {
	if options.Wait == nil {
		options.Wait = wait
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Out == nil {
		options.Out = io.Discard
	}
	if options.Err == nil {
		options.Err = io.Discard
	}
	return &Supervisor{ctx: ctx, options: options, running: map[string]runningLoop{}}
}

func (s *Supervisor) Start(loop Loop) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, running := s.running[loop.Name]; running {
		return
	}
	var generation uint64
	if h := s.options.Health; h != nil {
		generation = h.register(loop)
	}
	ctx, cancel := context.WithCancelCause(s.ctx)
	done := make(chan struct{})
	s.running[loop.Name] = runningLoop{cancel: cancel, done: done}
	go func() {
		defer close(done)
		defer cancel(nil)
		run(ctx, loop, s.options, &s.output, generation)
	}()
}

func (s *Supervisor) Stop(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if loop, ok := s.running[name]; ok {
		if s.ctx.Err() == nil {
			loop.cancel(ErrLoopStopped)
		}
		<-loop.done
		delete(s.running, name)
	}
}

func Run(ctx context.Context, loops []Loop, options Options) {
	s := New(ctx, options)
	if options.Health != nil {
		options.Health.Register(loops)
	}
	for _, loop := range loops {
		s.Start(loop)
	}
	for _, loop := range s.running {
		<-loop.done
	}
}

func run(ctx context.Context, loop Loop, options Options, mutex *sync.Mutex, generation uint64) {
	var backoff time.Duration
	for round := 1; ctx.Err() == nil; round++ {
		start := options.Now()
		roundCtx := ctx
		var reporter *Reporter
		if options.Health != nil {
			reporter = &Reporter{health: options.Health, name: loop.Name, generation: generation, ctx: ctx, now: options.Now, redact: loop.Redact}
			reporter.update(func(s *LoopStatus) {
				s.Running = true
				s.NextRunAt = time.Time{}
			})
			roundCtx = context.WithValue(ctx, reporterKey{}, reporter)
		}
		err := invoke(roundCtx, loop.Round)
		now := options.Now()
		elapsed := now.Sub(start)
		if ctx.Err() != nil {
			if reporter != nil {
				reporter.finish(now, 0, nil)
			}
			return
		}
		delay := max(0, loop.Every-elapsed)
		mutex.Lock()
		if err == nil {
			backoff = 0
			fmt.Fprintf(options.Out, "%s: round %d ok in %s\n", loop.Name, round, elapsed)
		} else {
			message := err.Error()
			if loop.Redact != nil {
				message = loop.Redact(message)
			}
			if reporter != nil && reporter.isStopped() {
				fmt.Fprintf(options.Err, "%s: round %d failed in %s: %s; stopped\n", loop.Name, round, elapsed, message)
			} else {
				if !loop.RetryOnSchedule {
					if backoff == 0 {
						backoff = min(time.Second, loop.Every)
					} else if backoff >= loop.Every-backoff {
						backoff = loop.Every
					} else {
						backoff *= 2
					}
					delay = backoff
				}
				fmt.Fprintf(options.Err, "%s: round %d failed in %s: %s; retrying in %s\n", loop.Name, round, elapsed, message, delay)
			}
		}
		mutex.Unlock()
		if reporter != nil && reporter.finish(now, delay, err) {
			return
		}
		if options.Wait(ctx, delay) != nil {
			return
		}
	}
}

func invoke(ctx context.Context, round func(context.Context) error) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = fmt.Errorf("panic: %v", value)
		}
	}()
	return round(ctx)
}

func wait(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
