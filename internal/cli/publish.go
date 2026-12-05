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
	"regexp"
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
	notice := &publishNotice{}
	round := func(ctx context.Context) error {
		return a.publishOnce(ctx, *ws, *name, *owner, *permissions, *limit, args[separator+1:], notice)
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

func (a *app) publishOnce(ctx context.Context, ws, name, owner, permissions string, limit int, args []string, notice *publishNotice) error {
	path := "/v1/workstreams/" + url.PathEscape(ws) + "/publishers/" + url.PathEscape(name)
	return a.publishRoute(ctx, path, owner, permissions, limit, args, publishOptions{notice: notice})
}

type publishOptions struct {
	repo     string
	provider string
	env      []string
	bearer   string
	notice   *publishNotice
}

var invalidStateNotice = regexp.MustCompile(`^AB#[1-9][0-9]*: invalid State `)

type publishNotice struct {
	first    string
	count    int
	surfaced bool
}

func (notice *publishNotice) add(lines []string) {
	if notice.surfaced {
		*notice = publishNotice{}
	}
	if notice.first == "" {
		runes := []rune(strings.TrimSpace(lines[0]))
		if len(runes) > 210 {
			notice.first = string(runes[:210]) + "…"
		} else {
			notice.first = string(runes)
		}
	}
	notice.count += len(lines)
}

func (a *app) publishRoute(ctx context.Context, path, owner, permissions string, limit int, args []string, options publishOptions) error {
	published := 0
	notice := options.notice
	if notice == nil {
		notice = &publishNotice{}
	}
	for {
		var batch api.PublishBatch
		if err := a.client.Get(ctx, fmt.Sprintf("%s/batch?limit=%d", path, limit), &batch); err != nil {
			return err
		}
		if len(batch.Transitions) == 0 {
			break
		}
		lines, committed, err := a.publishBatch(ctx, path, batch, owner, permissions, args, options)
		if committed && len(lines) != 0 {
			notice.add(lines)
		}
		if err != nil {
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
	if notice.first != "" && (!notice.surfaced || published == 0) {
		text := notice.first
		if notice.count > 1 {
			text += fmt.Sprintf(" (+%d more)", notice.count-1)
		}
		summary = text + "; " + summary
		notice.surfaced = true
	} else if published > 0 {
		*notice = publishNotice{}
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

func (a *app) publishBatch(ctx context.Context, path string, batch api.PublishBatch, owner, permissions string, args []string, options publishOptions) ([]string, bool, error) {
	dir, err := os.MkdirTemp("", "metronome-publisher-*")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "state.json")
	initial := batch.State
	if initial == nil {
		initial = json.RawMessage("null")
	}
	if err := os.WriteFile(file, initial, 0600); err != nil {
		return nil, false, err
	}
	var departedPath string
	if len(batch.AdoptedAway) > 0 {
		departedPath = filepath.Join(dir, "adopted-away.json")
		data, err := json.Marshal(batch.AdoptedAway)
		if err != nil {
			return nil, false, err
		}
		if err := os.WriteFile(departedPath, data, 0600); err != nil {
			return nil, false, err
		}
	}
	var input bytes.Buffer
	enc := json.NewEncoder(&input)
	for _, transition := range batch.Transitions {
		if err := enc.Encode(transition); err != nil {
			return nil, false, err
		}
	}
	cmd := loopCommand(ctx, args, options.provider)
	stdout := &redactingOutput{writer: a.out, redact: a.redact}
	stderr := &redactingOutput{writer: a.errOut, redact: a.redact}
	var notices []string
	stderr.onLine = func(line string) {
		if invalidStateNotice.MatchString(line) {
			notices = append(notices, line)
		}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = &input, stdout, stderr
	kind := githubKind(permissions)
	if permissions == "" && a.builtinPublisher(args, options) {
		kind = githubapp.Full
	}
	cmd.Env, err = a.providerChildEnv(ctx, owner, kind, args, options.provider, "METRONOME_WORKSTREAM="+batch.Workstream, "METRONOME_PUBLISHER="+batch.Publisher, "METRONOME_PUBLISHER_STATE="+file, "METRONOME_PUBLISHER_REPO="+options.repo)
	if err != nil {
		return nil, false, fmt.Errorf("%w; cursor stays at %d", err, batch.Cursor)
	}
	cmd.Env = append(cmd.Env, options.env...)
	cmd.Env = append(cmd.Env, "METRONOME_PUBLISHER_ADOPTED_AWAY="+departedPath)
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
		return notices, false, fmt.Errorf("publisher state contains the configured bearer token; cursor stays at %d", batch.Cursor)
	}
	req := api.PublisherAdvanceRequest{After: batch.Cursor, Seq: batch.Cursor}
	if err == nil && !bytes.Equal(compact.Bytes(), initial) {
		req.State = compact.Bytes()
	}
	if runErr == nil && err == nil {
		req.Seq = batch.Transitions[len(batch.Transitions)-1].Seq
	}
	committed := false
	if req.Seq != req.After || req.State != nil {
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if advanceErr := a.client.Post(commitCtx, path+"/advance", "", req, nil); advanceErr != nil {
			return notices, false, advanceErr
		}
		committed = true
	}
	if runErr != nil {
		var exit *exec.ExitError
		if errors.As(runErr, &exit) {
			return notices, committed, fmt.Errorf("command exited %d; cursor stays at %d; the same transitions will be offered again", exit.ExitCode(), batch.Cursor)
		}
		return notices, committed, fmt.Errorf("command failed: %w; cursor stays at %d; the same transitions will be offered again", runErr, batch.Cursor)
	}
	if err != nil {
		return notices, committed, fmt.Errorf("%w; cursor stays at %d", err, batch.Cursor)
	}
	fmt.Fprintf(a.out, "published %d transition(s) through seq %d\n", len(batch.Transitions), req.Seq)
	return notices, committed, nil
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
