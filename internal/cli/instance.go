package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func (a *app) applyInstance(ctx context.Context, cfg instance.Config) error {
	ctx = flow.WithInstanceConfig(ctx)
	var current []flow.WorkstreamView
	if err := a.client.Get(ctx, "/v1/workstreams?archived=true", &current); err != nil {
		return err
	}
	archived := map[string]bool{}
	for _, ws := range current {
		archived[ws.Name] = ws.Archived
	}
	var conflicts []string
	for _, ws := range cfg.Workstreams {
		if archived[ws.Name] {
			conflicts = append(conflicts, ws.Name)
		}
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("instance file declares archived workstreams: %s", strings.Join(conflicts, ", "))
	}
	known := map[string]bool{}
	for _, ws := range current {
		known[ws.Name] = true
	}
	for _, ws := range cfg.Workstreams {
		path := workstreamPath(ws.Name)
		created, changed := false, false
		if !known[ws.Name] {
			err := a.client.Post(ctx, "/v1/workstreams", "", api.WorkstreamCreateRequest{Name: ws.Name, PartialLimits: ws.Limits}, nil)
			if err != nil {
				var status *api.StatusError
				if !errors.As(err, &status) || status.Code != http.StatusConflict {
					return err
				}
				if err := a.client.Get(ctx, "/v1/workstreams?archived=true", &current); err != nil {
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
		ownerOnClaimChanged := false
		reposChanged := false
		groupsChanged := false
		reviewChanged := false
		mergeChanged := false
		releaseChanged := false
		planGateChanged := false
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
		if ws.PlanGate != nil {
			var result flow.Result
			if err := a.client.Post(ctx, path+"/plan-gate", "", ws.PlanGate, &result); err != nil {
				return err
			}
			planGateChanged = len(result.Events) > 0
		}
		if ws.RunAs != nil {
			var result flow.Result
			if err := a.client.Post(ctx, path+"/run-as", "", api.RunAsRequest{RunAs: *ws.RunAs}, &result); err != nil {
				return err
			}
			identityChanged = len(result.Events) > 0
		}
		if ws.OwnerOnClaim != nil {
			var result flow.Result
			if err := a.client.Post(ctx, path+"/owner-on-claim", "", api.OwnerOnClaimRequest{OwnerOnClaim: *ws.OwnerOnClaim}, &result); err != nil {
				return err
			}
			ownerOnClaimChanged = len(result.Events) > 0
		}
		if ws.Repos != nil {
			var result flow.Result
			if err := a.client.Post(ctx, path+"/repos", "", api.ReposRequest{Repos: *ws.Repos}, &result); err != nil {
				return err
			}
			reposChanged = len(result.Events) > 0
		}
		if ws.Groups != nil {
			var result flow.Result
			if err := a.client.Post(ctx, path+"/groups", "", api.GroupsRequest{Groups: *ws.Groups}, &result); err != nil {
				return err
			}
			groupsChanged = len(result.Events) > 0
		}
		switch {
		case created:
			fmt.Fprintf(a.out, "config: created workstream %s\n", ws.Name)
		case changed:
			fmt.Fprintf(a.out, "config: workstream %s limits set\n", ws.Name)
		case labelChanged:
			fmt.Fprintf(a.out, "config: workstream %s adopt label set\n", ws.Name)
		case !identityChanged && !ownerOnClaimChanged && !reposChanged && !groupsChanged && !reviewChanged && !mergeChanged && !releaseChanged && !planGateChanged:
			fmt.Fprintf(a.out, "config: workstream %s unchanged\n", ws.Name)
		}
		if identityChanged {
			fmt.Fprintf(a.out, "config: workstream %s run identity set\n", ws.Name)
		}
		if ownerOnClaimChanged {
			fmt.Fprintf(a.out, "config: workstream %s owner_on_claim set\n", ws.Name)
		}
		if reposChanged {
			fmt.Fprintf(a.out, "config: workstream %s planning repos set\n", ws.Name)
		}
		if groupsChanged {
			fmt.Fprintf(a.out, "config: workstream %s groups set\n", ws.Name)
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
		if planGateChanged {
			fmt.Fprintf(a.out, "config: workstream %s plan gate set\n", ws.Name)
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

func (w *prefixedOutput) writeLine(ending string) error {
	prefix := w.prefix
	if prefix != "" {
		prefix += ": "
	}
	_, err := io.WriteString(w.writer, prefix+w.text()+ending)
	w.pending.Reset()
	return err
}

func (w *prefixedOutput) Write(data []byte) (int, error) {
	for _, line := range bytes.SplitAfter(data, []byte("\n")) {
		w.pending.Write(line)
		if bytes.HasSuffix(line, []byte("\n")) {
			if err := w.writeLine(""); err != nil {
				return 0, err
			}
		}
	}
	return len(data), nil
}

func (w *prefixedOutput) flush() error {
	if w.pending.Len() > 0 {
		return w.writeLine("\n")
	}
	return nil
}

func (a *app) buildLoop(loop supervise.Loop, schedule instance.Schedule, round func(context.Context, *app) error) supervise.Loop {
	local := *a
	client := *a.client
	client.Actor = schedule.Actor
	local.client = &client
	redact := a.redact
	if loop.Redact != nil {
		redact = loop.Redact
	}
	out := &prefixedOutput{writer: a.out, prefix: loop.Name, redact: redact}
	errOut := &prefixedOutput{writer: a.errOut, prefix: loop.Name, redact: redact}
	local.out, local.errOut = out, errOut
	loop.Every = schedule.Interval()
	loop.Round = func(ctx context.Context) error {
		defer out.flush()
		defer errOut.flush()
		if err := round(ctx, &local); err != nil {
			if loop.Redact != nil {
				return err
			}
			return fmt.Errorf("%s", redact(err.Error()))
		}
		return nil
	}
	return loop
}

func dispatcherRound(ref flow.DispatcherRef, dispatcher instance.Dispatcher, env []string) func(context.Context, *app) error {
	return tunedDispatcherRound(ref, dispatcher, env, nil)
}

func tunedDispatcherRound(ref flow.DispatcherRef, dispatcher instance.Dispatcher, env []string, tuning *dispatcherTuning) func(context.Context, *app) error {
	return func(ctx context.Context, local *app) error {
		ctx = flow.WithDispatcher(ctx, ref)
		options := dispatcherOptions(dispatcher, ref.Workstream)
		options.env = env
		options.tuning = tuning
		err := local.dispatchRuns(ctx, dispatcher, options, nil, nil)
		if errors.Is(err, errDispatchStopped) {
			<-ctx.Done()
			return ctx.Err()
		}
		return err
	}
}

func (a *app) instanceLoops(cfg instance.Config) []supervise.Loop {
	var loops []supervise.Loop
	add := func(loop supervise.Loop, schedule instance.Schedule, round func(context.Context, *app) error) {
		loop.Origin = "config"
		loops = append(loops, a.buildLoop(loop, schedule, round))
	}
	for _, ws := range cfg.Workstreams {
		if ws.Intake != nil {
			add(supervise.Loop{Name: "intake " + ws.Name, Kind: "intake", Workstream: ws.Name}, ws.Intake.Schedule, func(ctx context.Context, local *app) error {
				if err := local.intakeOnce(ctx, ws.Name, ws.Intake.GitHubOwner, ws.Intake.GitHubPermissions, ws.Intake.Command, intakeOptions{}); err != nil {
					return fmt.Errorf("%w; nothing synced", err)
				}
				return nil
			})
		}
		if manager := ws.Manager; manager != nil {
			failures := 0
			add(supervise.Loop{Name: "manager " + ws.Name, Kind: "manager", Workstream: ws.Name, RetryOnSchedule: true}, manager.Schedule, func(ctx context.Context, local *app) error {
				err := local.managerOnce(ctx, ws.Name, manager.GitHubOwner, manager.GitHubPermissions, manager.Command.Command, nil)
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
		if notifier := ws.Notify; notifier != nil {
			round := notifyRound(ws.Name, *notifier)
			var gate *notifyGate
			if notifier.Rules {
				gate = &notifyGate{}
				round = gate.wrap(round)
			}
			add(supervise.Loop{Name: "notify " + ws.Name, Kind: "notify", Workstream: ws.Name}, notifier.Schedule, round)
			if gate != nil {
				add(supervise.Loop{Name: "notify-rules " + ws.Name, Kind: "notify_rules", Workstream: ws.Name, RetryOnSchedule: true}, notifier.Schedule, notifyRulesRound(ws.Name, *notifier, gate))
			}
		}
		for _, dispatcher := range ws.Dispatch {
			ref := flow.DispatcherRef{Workstream: ws.Name, Name: dispatcher.Name, Origin: "config"}
			add(supervise.Loop{Name: "dispatch " + ws.Name + "/" + dispatcher.Name, Kind: "dispatch", Workstream: ws.Name, Target: dispatcher.Name, Stage: dispatcher.Stage, Skill: dispatcher.Skill, Sandboxed: dispatcher.Sandboxed}, dispatcher.Schedule, dispatcherRound(ref, dispatcher, nil))
		}
		for _, pub := range ws.Publish {
			notice := &publishNotice{}
			add(supervise.Loop{Name: "publish " + ws.Name + "/" + pub.Name, Kind: "publish", Workstream: ws.Name, Target: pub.Name}, pub.Schedule, func(ctx context.Context, local *app) error {
				return local.publishOnce(ctx, ws.Name, pub.Name, pub.GitHubOwner, pub.GitHubPermissions, pub.BatchSize(), pub.Command.Command, notice)
			})
		}
	}
	if notify := cfg.TeamNotify; notify != nil {
		add(supervise.Loop{Name: "team notify", Kind: "team_notify"}, notify.Schedule, teamNotifyRound(cfg))
	}
	if poll := cfg.GitHubPoll; poll != nil {
		skipped := &github.SkippedCommands{}
		cache := &github.ReviewCache{}
		droppedPRs := &github.DroppedPRTracker{}
		draftPromotions := &github.DraftPromotionTracker{}
		add(supervise.Loop{Name: "github poll", Kind: "github_poll"}, poll.Schedule, func(ctx context.Context, local *app) error {
			return local.pollOnce(ctx, local.reviewPoller(poll.AdoptRepos, poll.Budget(), skipped, poll.ClosedWindow(), droppedPRs, draftPromotions, cache))
		})
	}
	return loops
}
