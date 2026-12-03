package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func (a *app) publish(ctx context.Context, args []string) error {
	separator := slices.Index(args, "--")
	if separator < 0 || separator == len(args)-1 {
		return usagef("give -- CMD [ARGS...]")
	}
	fs := newFlags("publish")
	ws := fs.String("workstream", "", "")
	owner := fs.String("github-owner", "", "")
	permissions := fs.String("github-permissions", "", "")
	name := fs.String("name", "", "")
	every := fs.Duration("every", 0, "")
	limit := fs.Int("batch", 100, "")
	if err := parse(fs, args[:separator], 0); err != nil {
		return err
	}
	if *owner != "" && !githubapp.ValidOwner(*owner) {
		return usagef("invalid --github-owner")
	}
	if !instance.ValidGitHubPermissions(*permissions) {
		return usagef("invalid --github-permissions; use read or write")
	}
	if *ws == "" || *name == "" {
		return usagef("--workstream and --name are required")
	}
	if *every < 0 || *limit < 1 || *limit > 1000 || a.requestID != "" {
		return usagef("invalid --every, --batch or --request-id")
	}
	round := func(ctx context.Context) error {
		return a.publishOnce(ctx, *ws, *name, *owner, *permissions, *limit, args[separator+1:])
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *every == 0 {
		return round(ctx)
	}
	ticker := time.NewTicker(*every)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := round(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(a.errOut, "publish: %s\n", a.redact(err.Error()))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

func (a *app) publishOnce(ctx context.Context, ws, name, owner, permissions string, limit int, args []string) error {
	path := "/v1/workstreams/" + url.PathEscape(ws) + "/publishers/" + url.PathEscape(name)
	return a.publishRoute(ctx, path, owner, permissions, limit, args, publishOptions{})
}

type publishOptions struct {
	repo     string
	provider string
	env      []string
	bearer   string
}

func (a *app) publishRoute(ctx context.Context, path, owner, permissions string, limit int, args []string, options publishOptions) error {
	published := 0
	for {
		var batch api.PublishBatch
		if err := a.client.Get(ctx, fmt.Sprintf("%s/batch?limit=%d", path, limit), &batch); err != nil {
			return err
		}
		if len(batch.Transitions) == 0 {
			break
		}
		if err := a.publishBatch(ctx, path, batch, owner, permissions, args, options); err != nil {
			return err
		}
		published += len(batch.Transitions)
		if !batch.More {
			break
		}
	}
	summary := "nothing to publish"
	if published == 1 {
		summary = "published 1 transition"
	} else if published > 1 {
		summary = fmt.Sprintf("published %d transitions", published)
	}
	supervise.ReporterFrom(ctx).Summarize(summary)
	return nil
}

func (a *app) builtinPublisher(args []string, options publishOptions) bool {
	if options.provider == "github" {
		return true
	}
	var rest []string
	switch {
	case len(a.self) > 0 && len(args) >= len(a.self) && slices.Equal(args[:len(a.self)], a.self):
		rest = args[len(a.self):]
	case len(a.self) == 1 && len(args) > 0:
		path, err := exec.LookPath(args[0])
		if err != nil {
			return false
		}
		command, commandErr := os.Stat(path)
		self, selfErr := os.Stat(a.self[0])
		if commandErr != nil || selfErr != nil || !os.SameFile(command, self) {
			return false
		}
		rest = args[1:]
	default:
		return false
	}
	global := newFlags("metronome")
	global.String("server", "", "")
	global.String("as", "", "")
	global.String("request-id", "", "")
	if global.Parse(rest) != nil {
		return false
	}
	rest = global.Args()
	return len(rest) >= 2 && rest[0] == "github" && rest[1] == "publish"
}

func (a *app) publishBatch(ctx context.Context, path string, batch api.PublishBatch, owner, permissions string, args []string, options publishOptions) error {
	dir, err := os.MkdirTemp("", "metronome-publisher-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "state.json")
	initial := batch.State
	if initial == nil {
		initial = json.RawMessage("null")
	}
	if err := os.WriteFile(file, initial, 0600); err != nil {
		return err
	}
	var input bytes.Buffer
	enc := json.NewEncoder(&input)
	for _, transition := range batch.Transitions {
		if err := enc.Encode(transition); err != nil {
			return err
		}
	}
	cmd := loopCommand(ctx, args, options.provider != "")
	stdout := &redactingOutput{writer: a.out, redact: a.redact}
	stderr := &redactingOutput{writer: a.errOut, redact: a.redact}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = &input, stdout, stderr
	kind := githubKind(permissions)
	if permissions == "" && a.builtinPublisher(args, options) {
		kind = githubapp.Full
	}
	cmd.Env, err = a.providerChildEnv(ctx, owner, kind, args, options.provider, "METRONOME_WORKSTREAM="+batch.Workstream, "METRONOME_PUBLISHER="+batch.Publisher, "METRONOME_PUBLISHER_STATE="+file, "METRONOME_PUBLISHER_REPO="+options.repo)
	if err != nil {
		return fmt.Errorf("%w; cursor stays at %d", err, batch.Cursor)
	}
	cmd.Env = append(cmd.Env, options.env...)
	cmd.WaitDelay = 5 * time.Second
	runErr := cmd.Run()
	flushOut, flushErr := stdout.flush(), stderr.flush()
	if runErr == nil {
		runErr = errors.Join(flushOut, flushErr)
	}
	state, err := os.ReadFile(file)
	var compact bytes.Buffer
	if err == nil && (len(state) > flow.MaxPublisherState || json.Compact(&compact, state) != nil) {
		err = fmt.Errorf("invalid publisher state")
	}
	if a.holds(state) {
		err = fmt.Errorf("publisher state contains the GitHub App token")
	}
	if stateContainsBearer(state, options.bearer) {
		return fmt.Errorf("publisher state contains the configured bearer token; cursor stays at %d", batch.Cursor)
	}
	req := api.PublisherAdvanceRequest{After: batch.Cursor, Seq: batch.Cursor}
	if err == nil && !bytes.Equal(compact.Bytes(), initial) {
		req.State = compact.Bytes()
	}
	if runErr == nil && err == nil {
		req.Seq = batch.Transitions[len(batch.Transitions)-1].Seq
	}
	if req.Seq != req.After || req.State != nil {
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if advanceErr := a.client.Post(commitCtx, path+"/advance", "", req, nil); advanceErr != nil {
			return advanceErr
		}
	}
	if runErr != nil {
		var exit *exec.ExitError
		if errors.As(runErr, &exit) {
			return fmt.Errorf("command exited %d; cursor stays at %d; the same transitions will be offered again", exit.ExitCode(), batch.Cursor)
		}
		return fmt.Errorf("command failed: %w; cursor stays at %d; the same transitions will be offered again", runErr, batch.Cursor)
	}
	if err != nil {
		return fmt.Errorf("%w; cursor stays at %d", err, batch.Cursor)
	}
	fmt.Fprintf(a.out, "published %d transition(s) through seq %d\n", len(batch.Transitions), req.Seq)
	return nil
}

func stateContainsBearer(state []byte, bearer string) bool {
	if bearer == "" {
		return false
	}
	if bytes.Contains(state, []byte(bearer)) {
		return true
	}
	decoder := json.NewDecoder(bytes.NewReader(state))
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		if text, ok := token.(string); ok && strings.Contains(text, bearer) {
			return true
		}
	}
}
