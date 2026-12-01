package supervise

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

type Loop struct {
	Name, Kind, Workstream, Target, Stage string
	Every                                 time.Duration
	Round                                 func(context.Context) error
	// RetryOnSchedule waits for the next scheduled round after failure instead of backing off.
	RetryOnSchedule bool
}

type Options struct {
	Health   *Health
	Wait     func(context.Context, time.Duration) error
	Now      func() time.Time
	Out, Err io.Writer
}

func Run(ctx context.Context, loops []Loop, options Options) {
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
	var group sync.WaitGroup
	var mutex sync.Mutex
	if options.Health != nil {
		options.Health.Register(loops)
	}
	for _, loop := range loops {
		group.Go(func() { run(ctx, loop, options, &mutex) })
	}
	group.Wait()
}

func run(ctx context.Context, loop Loop, options Options, mutex *sync.Mutex) {
	var backoff time.Duration
	for round := 1; ctx.Err() == nil; round++ {
		start := options.Now()
		roundCtx := ctx
		var reporter *Reporter
		if options.Health != nil {
			reporter = &Reporter{health: options.Health, name: loop.Name, ctx: ctx, now: options.Now}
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
		} else if reporter != nil && reporter.isStopped() {
			fmt.Fprintf(options.Err, "%s: round %d failed in %s: %v; stopped\n", loop.Name, round, elapsed, err)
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
			fmt.Fprintf(options.Err, "%s: round %d failed in %s: %v; retrying in %s\n", loop.Name, round, elapsed, err, delay)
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
