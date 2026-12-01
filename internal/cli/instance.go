package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func (a *app) applyInstance(ctx context.Context, cfg instance.Config) error {
	var current []flow.WorkstreamView
	if err := a.client.Get(ctx, "/v1/workstreams", &current); err != nil {
		return err
	}
	known := map[string]bool{}
	for _, ws := range current {
		known[ws.Name] = true
	}
	for _, ws := range cfg.Workstreams {
		path := "/v1/workstreams/" + ws.Name
		created, changed := false, false
		if !known[ws.Name] {
			err := a.client.Post(ctx, "/v1/workstreams", "", api.WorkstreamCreateRequest{Name: ws.Name, PartialLimits: ws.Limits}, nil)
			if err != nil {
				var status *api.StatusError
				if !errors.As(err, &status) || status.Code != http.StatusConflict {
					return err
				}
				if err := a.client.Get(ctx, "/v1/workstreams", &current); err != nil {
					return err
				}
				found := false
				for _, view := range current {
					if view.Name == ws.Name {
						found = true
						break
					}
				}
				if !found {
					return err
				}
			} else {
				created = true
			}
		}
		if !created && ws.Limits != (flow.PartialLimits{}) {
			var result flow.Result
			if err := a.client.Post(ctx, path+"/limits", "", ws.Limits, &result); err != nil {
				return err
			}
			changed = len(result.Events) > 0
		}
		labelChanged := false
		if ws.AdoptLabel != nil {
			var result flow.Result
			if err := a.client.Post(ctx, path+"/adopt-label", "", api.AdoptLabelRequest{Label: *ws.AdoptLabel}, &result); err != nil {
				return err
			}
			labelChanged = len(result.Events) > 0
		}
		identityChanged := false
		reposChanged := false
		reviewChanged := false
		mergeChanged := false
		releaseChanged := false
		if ws.Release != nil {
			var result flow.Result
			if err := a.client.Post(ctx, path+"/release", "", ws.Release, &result); err != nil {
				return err
			}
			releaseChanged = len(result.Events) > 0
		}
		if ws.Merge != nil {
			var result flow.Result
			if err := a.client.Post(ctx, path+"/merge", "", ws.Merge, &result); err != nil {
				return err
			}
			mergeChanged = len(result.Events) > 0
		}
		if ws.Review != nil {
			var result flow.Result
			if err := a.client.Post(ctx, path+"/review", "", ws.Review.PartialReviewSettings, &result); err != nil {
				return err
			}
			reviewChanged = len(result.Events) > 0
		}
		if ws.RunAs != nil {
			var result flow.Result
			if err := a.client.Post(ctx, path+"/run-as", "", api.RunAsRequest{RunAs: *ws.RunAs}, &result); err != nil {
				return err
			}
			identityChanged = len(result.Events) > 0
		}
		if ws.Repos != nil {
			var result flow.Result
			if err := a.client.Post(ctx, path+"/repos", "", api.ReposRequest{Repos: *ws.Repos}, &result); err != nil {
				return err
			}
			reposChanged = len(result.Events) > 0
		}
		switch {
		case created:
			fmt.Fprintf(a.out, "config: created workstream %s\n", ws.Name)
		case changed:
			fmt.Fprintf(a.out, "config: workstream %s limits set\n", ws.Name)
		case labelChanged:
			fmt.Fprintf(a.out, "config: workstream %s adopt label set\n", ws.Name)
		case !identityChanged && !reposChanged && !reviewChanged && !mergeChanged && !releaseChanged:
			fmt.Fprintf(a.out, "config: workstream %s unchanged\n", ws.Name)
		}
		if identityChanged {
			fmt.Fprintf(a.out, "config: workstream %s run identity set\n", ws.Name)
		}
		if reposChanged {
			fmt.Fprintf(a.out, "config: workstream %s planning repos set\n", ws.Name)
		}
		if reviewChanged {
			fmt.Fprintf(a.out, "config: workstream %s review settings set\n", ws.Name)
		}
		if releaseChanged {
			fmt.Fprintf(a.out, "config: workstream %s release settings set\n", ws.Name)
		}
		if mergeChanged {
			fmt.Fprintf(a.out, "config: workstream %s merge settings set\n", ws.Name)
		}
	}
	return nil
}

func synchronizedOutputs(out, errOut io.Writer) (io.Writer, io.Writer) {
	mutex := &sync.Mutex{}
	return lockedOutput{mu: mutex, w: out}, lockedOutput{mu: mutex, w: errOut}
}

type prefixedOutput struct {
	writer  io.Writer
	prefix  string
	pending bytes.Buffer
	redact  func(string) string
}

func (w *prefixedOutput) text() string {
	if w.redact != nil {
		return w.redact(w.pending.String())
	}
	return w.pending.String()
}

func (w *prefixedOutput) Write(data []byte) (int, error) {
	for _, line := range bytes.SplitAfter(data, []byte("\n")) {
		w.pending.Write(line)
		if bytes.HasSuffix(line, []byte("\n")) {
			if _, err := fmt.Fprintf(w.writer, "%s: %s", w.prefix, w.text()); err != nil {
				return 0, err
			}
			w.pending.Reset()
		}
	}
	return len(data), nil
}

func (w *prefixedOutput) flush() {
	if w.pending.Len() > 0 {
		fmt.Fprintf(w.writer, "%s: %s\n", w.prefix, w.text())
		w.pending.Reset()
	}
}

func (a *app) instanceLoops(cfg instance.Config) []supervise.Loop {
	var loops []supervise.Loop
	add := func(loop supervise.Loop, schedule instance.Schedule, round func(context.Context, *app) error) {
		local := *a
		client := *a.client
		client.Actor = schedule.Actor
		local.client = &client
		out := &prefixedOutput{writer: a.out, prefix: loop.Name, redact: a.redact}
		errOut := &prefixedOutput{writer: a.errOut, prefix: loop.Name, redact: a.redact}
		local.out, local.errOut = out, errOut
		loop.Every = schedule.Interval()
		loop.Round = func(ctx context.Context) error {
			defer out.flush()
			defer errOut.flush()
			if err := round(ctx, &local); err != nil {
				return fmt.Errorf("%s", a.redact(err.Error()))
			}
			return nil
		}
		loops = append(loops, loop)
	}
	for _, ws := range cfg.Workstreams {
		if ws.Intake != nil {
			add(supervise.Loop{Name: "intake " + ws.Name, Kind: "intake", Workstream: ws.Name}, ws.Intake.Schedule, func(ctx context.Context, local *app) error {
				if err := local.intakeOnce(ctx, ws.Name, ws.Intake.GitHubOwner, ws.Intake.Command); err != nil {
					return fmt.Errorf("%w; nothing synced", err)
				}
				return nil
			})
		}
		if manager := ws.Manager; manager != nil {
			failures := 0
			add(supervise.Loop{Name: "manager " + ws.Name, Kind: "manager", Workstream: ws.Name, RetryOnSchedule: true}, manager.Schedule, func(ctx context.Context, local *app) error {
				err := local.managerOnce(ctx, ws.Name, manager.GitHubOwner, manager.Command.Command, nil)
				if err == nil {
					failures = 0
				} else if ctx.Err() == nil {
					failures++
					if failures >= manager.MaxFailures {
						reporter := supervise.ReporterFrom(ctx)
						reporter.Failed(err)
						reporter.Stopped(fmt.Errorf("stopped after %d consecutive failed rounds; last: %w; fix the command and restart serve", failures, err))
					}
				}
				return err
			})
		}
		for _, dispatcher := range ws.Dispatch {
			add(supervise.Loop{Name: "dispatch " + ws.Name + "/" + dispatcher.Name, Kind: "dispatch", Workstream: ws.Name, Target: dispatcher.Name, Stage: dispatcher.Stage}, dispatcher.Schedule, func(ctx context.Context, local *app) error {
				options := runOptions{args: dispatcher.Command, runner: dispatcher.Runner, assigned: dispatcher.Assigned, workstream: ws.Name, stage: dispatcher.Stage, every: dispatcher.Interval(), openPR: dispatcher.OpenPR, prBase: dispatcher.PRBase, draft: dispatcher.Draft}
				if dispatcher.Remote {
					options.poll = 30 * time.Second
					if dispatcher.Poll != "" {
						options.poll, _ = time.ParseDuration(dispatcher.Poll)
					}
				}
				err := local.dispatchRuns(ctx, dispatcher, options, nil)
				if errors.Is(err, errDispatchStopped) {
					<-ctx.Done()
					return ctx.Err()
				}
				return err
			})
		}
		for _, pub := range ws.Publish {
			add(supervise.Loop{Name: "publish " + ws.Name + "/" + pub.Name, Kind: "publish", Workstream: ws.Name, Target: pub.Name}, pub.Schedule, func(ctx context.Context, local *app) error {
				return local.publishOnce(ctx, ws.Name, pub.Name, pub.GitHubOwner, pub.BatchSize(), pub.Command.Command)
			})
		}
	}
	if poll := cfg.GitHubPoll; poll != nil {
		add(supervise.Loop{Name: "github poll", Kind: "github_poll"}, poll.Schedule, func(ctx context.Context, local *app) error {
			return local.pollOnce(ctx, github.Poller{Client: local.client, Source: local.prs, Adopt: local.pullRequests, AdoptRepos: poll.AdoptRepos, Reviews: local.reviews, Now: local.now, Merges: mergeSource(local.prs)})
		})
	}
	return loops
}
