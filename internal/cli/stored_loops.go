package cli

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

const loopEnvPrefix = "METRONOME_PARAM_"

var beforeStoredReconcile = func(context.Context) {}

func withLoopEnv(inherited, params []string) []string {
	if params == nil {
		return inherited
	}
	inherited = slices.DeleteFunc(inherited, func(entry string) bool { return strings.HasPrefix(entry, loopEnvPrefix) })
	return append(inherited, params...)
}

func (a *app) loopRedactor(argv []string, params map[string]string, secrets ...string) func(string) string {
	var pairs []string
	for _, args := range [][]string{argv, slices.Collect(maps.Values(params))} {
		for _, value := range args {
			if value != "" {
				pairs = append(pairs, value, "[redacted]")
			}
		}
	}
	replacer := strings.NewReplacer(pairs...)
	return func(text string) string { return replacer.Replace(a.redact(redactSecrets(text, secrets))) }
}

type desiredLoop struct {
	ws         string
	spec       flow.SourceSpec
	dispatcher *flow.StoredDispatcher
	source     *flow.StoredSource
	publisher  bool
	stored     *flow.StoredPublisher
	revision   int64
}

type storedLoops struct {
	app               *app
	registry          *instance.LoopRegistry
	super             *supervise.Supervisor
	health            *supervise.Health
	current           map[string]int64
	configs           map[string]int64
	tunings           map[string]*dispatcherTuning
	restartAfterDrain map[string]bool
	tokens            map[string]string
	boardURL          string
	ctx               context.Context
	eng               *flow.Engine
	cancelsOnce       sync.Once
	cancels           *dispatcherCancels
}

func (s *storedLoops) resolveSource(ws string, source flow.StoredSource, publisher bool) (instance.ResolvedSource, instance.RegisteredCommand, string, error) {
	spec := source.SourceSpec
	resolved, err := s.registry.ResolveSource(ws, spec.Name, spec.Command, spec.Params)
	if err != nil {
		return resolved, instance.RegisteredCommand{}, "", err
	}
	cmd := resolved.Intake
	if resolved.Target != source.Target || resolved.PublishTarget != source.PublishTarget {
		return resolved, cmd, "", fmt.Errorf("connector target changed in configuration; set the source again")
	}
	if publisher {
		cmd.Command = resolved.Publish
	}
	if resolved.Provider != "" {
		if len(s.app.self) == 0 {
			return resolved, cmd, "", fmt.Errorf("Metronome executable unavailable")
		}
		cmd.Command = append(slices.Clone(s.app.self), cmd.Command...)
	}
	var bearer string
	if tokenName := spec.Params["token_env"]; resolved.Provider == "http" && tokenName != "" {
		bearer = s.app.serveGetenv(tokenName)
	}
	if resolved.Provider == "notion" {
		bearer = s.tokens[resolved.TokenEnv]
		if !globalEnvSecret(bearer) {
			if strings.TrimSpace(bearer) == "" {
				return resolved, cmd, "", fmt.Errorf("Notion token environment variable is empty or unset")
			}
			return resolved, cmd, "", fmt.Errorf("Notion token environment variable must contain at least %d bytes", minSecretLength)
		}
	}
	return resolved, cmd, bearer, nil
}

func (s *storedLoops) loopEnvironment(spec flow.SourceSpec, resolved instance.ResolvedSource, cmd instance.RegisteredCommand, bearer string) ([]string, func(string) string) {
	env := make([]string, 0, len(spec.Params))
	redactArgs := append(slices.Clone(cmd.Command), cmd.Cancel...)
	if resolved.Provider == "" {
		for _, key := range slices.Sorted(maps.Keys(spec.Params)) {
			env = append(env, loopEnvPrefix+strings.ToUpper(key)+"="+spec.Params[key])
		}
	} else {
		if resolved.Provider == "notion" {
			env = append(env, resolved.TokenEnv+"="+bearer)
		}
		if resolved.Provider == "http" && bearer != "" {
			env = append(env, spec.Params["token_env"]+"="+bearer)
		}
		redactArgs = slices.Clone(s.app.self)
		for _, arg := range cmd.Command[len(s.app.self):] {
			if flag, ok := strings.CutPrefix(arg, "--"); ok {
				if _, value, ok := strings.Cut(flag, "="); ok {
					redactArgs = append(redactArgs, value)
				}
			}
		}
	}
	return env, s.app.loopRedactor(redactArgs, spec.Params, bearer)
}

func (s *storedLoops) readSource(ctx context.Context, ws string, source flow.StoredSource) ([]flow.BacklogItem, error) {
	resolved, cmd, bearer, err := s.resolveSource(ws, source, false)
	if err != nil {
		return nil, &flow.Error{Code: flow.CodeConflict, Message: s.app.loopRedactor(nil, source.Params)(err.Error())}
	}
	if resolved.Provider == "http" && source.Params["token_env"] != "" && bearer == "" {
		return nil, &flow.Error{Code: flow.CodeConflict, Message: errHTTPBearerMissing.Error()}
	}
	env, redact := s.loopEnvironment(source.SourceSpec, resolved, cmd, bearer)
	req, err := s.app.readIntake(ctx, ws, cmd.GitHubOwner, cmd.GitHubPermissions, cmd.Command, intakeOptions{
		source: source.Name, target: resolved.Target, provider: resolved.Provider, env: env, bearer: bearer, redact: redact,
	})
	if err != nil {
		return nil, &flow.Error{Code: flow.CodeConflict, Message: "source query failed: " + redact(err.Error())}
	}
	return *req.Items, nil
}

func (s *storedLoops) reconcile(eng *flow.Engine) <-chan struct{} {
	changed := eng.Changed()
	if s.eng == nil {
		s.eng = eng
	}
	if s.configs == nil {
		s.restartAfterDrain = map[string]bool{}
		s.configs = map[string]int64{}
		s.tunings = map[string]*dispatcherTuning{}
	}
	desired := map[string]desiredLoop{}
	var pending [][2]string
	eng.View(func(st *flow.State) {
		for name, ws := range st.Workstreams {
			for _, entry := range ws.Sources {
				loop := desiredLoop{ws: name, spec: entry.SourceSpec, source: entry, revision: entry.Revision}
				desired["stored source "+name+"/"+entry.Name] = loop
				if entry.Paired {
					loop.publisher = true
					desired["stored publish "+name+"/"+entry.Name] = loop
				}
			}
			for _, entry := range ws.Dispatchers {
				desired["stored dispatch "+name+"/"+entry.Name] = desiredLoop{ws: name, spec: entry.SourceSpec, dispatcher: entry, revision: entry.Revision}
				if entry.Pending != nil {
					pending = append(pending, [2]string{name, entry.Name})
				}
			}
			for _, entry := range ws.Publishers {
				if !entry.Paused {
					desired[api.StoredPublisherLoopName(name, entry.Name)] = desiredLoop{ws: name, spec: entry.SourceSpec, stored: entry, revision: entry.Revision}
				}
			}
		}
	})
	replaced := map[string]bool{}
	for name, revision := range s.current {
		entry, ok := desired[name]
		configChanged := ok && entry.dispatcher != nil && s.configs[name] != entry.dispatcher.ConfigRevision
		if configChanged && s.health.IsStopped(name) {
			s.restartAfterDrain[name] = true
		}
		restartStopped := s.restartAfterDrain[name]
		if restartStopped {
			status, err := eng.DispatcherStatus(entry.ws, entry.spec.Name)
			restartStopped = err == nil && status.OpenRuns == 0
		}
		if !ok || entry.revision != revision || restartStopped {
			s.super.Stop(name)
			s.health.Unregister(name)
			delete(s.current, name)
			delete(s.configs, name)
			delete(s.tunings, name)
			delete(s.restartAfterDrain, name)
			if ok {
				replaced[name] = true
			} else {
				fmt.Fprintln(s.app.out, name+" stopped")
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(desired)) {
		entry := desired[name]
		if _, exists := s.current[name]; exists {
			if entry.dispatcher != nil && s.configs[name] != entry.dispatcher.ConfigRevision {
				s.configs[name] = entry.dispatcher.ConfigRevision
				s.tunings[name].update(entry.dispatcher.DispatcherSpec)
				every, _ := time.ParseDuration(entry.dispatcher.Every)
				s.health.UpdateEvery(name, every)
			}
			continue
		}
		s.current[name] = entry.revision
		spec := entry.spec
		schedule := instance.Schedule{Every: spec.Every}
		loop := supervise.Loop{Name: name, Origin: "stored", Revision: entry.revision, Kind: "intake", Workstream: entry.ws, Target: spec.Name, Every: schedule.Interval()}
		if entry.dispatcher != nil {
			loop.Kind, loop.Stage = "dispatch", entry.dispatcher.Stage
			loop.Skill, loop.Sandboxed = entry.dispatcher.Skill, entry.dispatcher.Sandboxed
			s.configs[name] = entry.dispatcher.ConfigRevision
			s.tunings[name] = newDispatcherTuning(entry.dispatcher.DispatcherSpec)
		}
		var cmd instance.RegisteredCommand
		var resolved instance.ResolvedSource
		var err error
		bearer := ""
		if entry.source != nil {
			if entry.publisher {
				loop.Kind = "publish"
			}
			resolved, cmd, bearer, err = s.resolveSource(entry.ws, *entry.source, entry.publisher)
		} else {
			if entry.stored != nil {
				loop.Kind = "publish"
			}
			cmd, err = s.registry.Resolve(entry.ws, spec.Name, loop.Kind, spec.Command, spec.Params)
			if err == nil && entry.stored != nil && entry.stored.GitHubOwner != "" {
				err = s.registry.ValidatePublisherOwner(spec.Command, entry.stored.GitHubOwner)
			}
		}
		if err != nil {
			s.health.Disable(loop, s.app.loopRedactor(nil, spec.Params, bearer)(err.Error()))
			continue
		}
		schedule.Actor = cmd.Actor
		env, redact := s.loopEnvironment(spec, resolved, cmd, bearer)
		loop.Redact = redact
		if entry.publisher && resolved.Provider == "ado" && s.boardURL != "" {
			env = append(env, "METRONOME_BOARD_URL="+s.boardURL)
		}
		round := func(ctx context.Context, local *app) error {
			if resolved.Provider == "http" && spec.Params["token_env"] != "" && bearer == "" {
				return fmt.Errorf("%w; nothing synced", errHTTPBearerMissing)
			}
			if err := local.intakeOnce(ctx, entry.ws, cmd.GitHubOwner, cmd.GitHubPermissions, cmd.Command, intakeOptions{source: spec.Name, target: resolved.Target, env: env, bearer: bearer, provider: resolved.Provider}); err != nil {
				return fmt.Errorf("%w; nothing synced", err)
			}
			return nil
		}
		if entry.dispatcher != nil {
			ref := flow.DispatcherRef{Workstream: entry.ws, Name: spec.Name, Origin: "stored", Revision: entry.revision}
			tuning := s.tunings[name]
			dispatch := tunedDispatcherRound(ref, instance.NewDispatcher(entry.dispatcher.DispatcherSpec, cmd), env, tuning)
			observer := remoteTaskObserver{loops: s, workstream: entry.ws, name: spec.Name}
			round = func(ctx context.Context, local *app) error {
				return dispatch(withRemoteTaskObserver(ctx, observer), local)
			}
		} else if entry.publisher {
			path := "/v1/workstreams/" + url.PathEscape(entry.ws) + "/sources/" + url.PathEscape(spec.Name) + "/publisher"
			notice := &publishNotice{}
			options := publishOptions{
				repo: resolved.PublishRepo, provider: resolved.Provider, env: env, bearer: bearer, notice: notice,
				sliceLifecycle: resolved.SliceLifecycle,
			}
			if resolved.Provider == "ado" {
				options.checkHealthConfig = true
				if sliceType := spec.Params["slice_type"]; sliceType != "" {
					options.healthConfig = fmt.Sprintf("slice_type=%s;since=%d", sliceType, entry.source.SliceMirrorSince)
				}
			}
			round = func(ctx context.Context, local *app) error {
				return local.publishRoute(ctx, path, cmd.GitHubOwner, cmd.GitHubPermissions, 100, cmd.Command, options)
			}
		} else if entry.stored != nil {
			path := "/v1/workstreams/" + url.PathEscape(entry.ws) + "/publishers/" + url.PathEscape(spec.Name)
			options := publishOptions{env: env, notice: &publishNotice{}}
			batch := entry.stored.Batch
			round = func(ctx context.Context, local *app) error {
				return local.publishRoute(ctx, path, cmd.GitHubOwner, cmd.GitHubPermissions, batch, cmd.Command, options)
			}
		}
		s.super.Start(s.app.buildLoop(loop, schedule, func(ctx context.Context, local *app) error {
			return round(flow.WithLoopRevision(ctx, entry.ws, spec.Name, entry.revision), local)
		}))
		action := " started"
		if replaced[name] {
			action = " replaced"
		}
		fmt.Fprintln(s.app.out, name+action)
	}
	for _, loop := range pending {
		s.startCancels(loop[0], loop[1], 0)
	}
	return changed
}

func (s *storedLoops) run(ctx context.Context, eng *flow.Engine, changed <-chan struct{}) {
	defer func() {
		for name := range s.current {
			s.super.Stop(name)
		}
	}()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-changed:
			beforeStoredReconcile(ctx)
			if ctx.Err() != nil {
				return
			}
			changed = s.reconcile(eng)
		}
	}
}
