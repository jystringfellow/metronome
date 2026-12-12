package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

type intakeItem struct {
	Ref    string          `json:"ref"`
	ID     string          `json:"id"`
	Status flow.ItemStatus `json:"status"`
}

type intakeSnapshot struct {
	Repos      []string     `json:"repos,omitempty"`
	Workstream string       `json:"workstream"`
	Items      []intakeItem `json:"items"`
}

func (a *app) intake(ctx context.Context, args []string) error {
	separator := slices.Index(args, "--")
	if separator < 0 || separator == len(args)-1 {
		return usagef("give -- CMD [ARGS...]")
	}
	fs := newFlags("intake")
	ws := fs.String("workstream", "", "")
	owner := fs.String("github-owner", "", "")
	permissions := fs.String("github-permissions", "", "")
	every := fs.Duration("every", 0, "")
	if err := parse(fs, args[:separator], 0); err != nil {
		return err
	}
	if *owner != "" && !githubapp.ValidOwner(*owner) {
		return usagef("invalid --github-owner")
	}
	if !instance.ValidGitHubPermissions(*permissions) {
		return usagef("invalid --github-permissions; use read or write")
	}
	if *ws == "" {
		return usagef("--workstream NAME is required")
	}
	if *every < 0 {
		return usagef("--every must not be negative")
	}
	if a.requestID != "" {
		return usagef("intake does not accept --request-id")
	}
	command := args[separator+1:]
	round := func(ctx context.Context) error {
		if err := a.intakeOnce(ctx, *ws, *owner, *permissions, command, intakeOptions{}); err != nil {
			return fmt.Errorf("%w; nothing synced", err)
		}
		return nil
	}
	if *every == 0 {
		return round(ctx)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ticker := time.NewTicker(*every)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := round(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(a.errOut, "intake: %s\n", a.redact(err.Error()))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

type intakeOptions struct {
	source   string
	target   string
	bearer   string
	provider string
	env      []string
	redact   func(string) string
}

func (a *app) intakeOnce(ctx context.Context, ws, owner, permissions string, args []string, options intakeOptions) error {
	req, err := a.readIntake(ctx, ws, owner, permissions, args, options)
	if err != nil {
		return err
	}
	res, err := a.postResult(ctx, "/v1/backlog/intake", req)
	if reporter := supervise.ReporterFrom(ctx); err == nil && reporter != nil {
		reporter.Summarize(intakeSummary(res))
	}
	return err
}

func (a *app) readIntake(ctx context.Context, ws, owner, permissions string, args []string, options intakeOptions) (api.IntakeRequest, error) {
	var board api.Board
	if err := a.client.Get(ctx, "/v1/board?workstream="+url.QueryEscape(ws), &board); err != nil {
		return api.IntakeRequest{}, err
	}
	snapshot := intakeSnapshot{Workstream: ws, Items: make([]intakeItem, 0, len(board.Items))}
	for _, stream := range board.Workstreams {
		if stream.Name == ws {
			snapshot.Repos = stream.Repos
			break
		}
	}
	targetID := flow.SourceTargetID(options.target)
	for _, it := range board.Items {
		if it.Source != options.source || it.SourceTargetID != targetID {
			continue
		}
		snapshot.Items = append(snapshot.Items, intakeItem{Ref: it.Ref, ID: it.ID, Status: it.Status})
	}
	file, err := os.CreateTemp("", "metronome-items-*.json")
	if err != nil {
		return api.IntakeRequest{}, err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(snapshot)
	closeErr := file.Close()
	if err != nil {
		return api.IntakeRequest{}, err
	}
	if closeErr != nil {
		return api.IntakeRequest{}, closeErr
	}
	var stdout bytes.Buffer
	cmd := loopCommand(ctx, args, options.provider)
	targets := append(commandTargets(args), snapshot.Repos...)
	env, missing, unchecked, err := a.ownerChildEnv(ctx, owner, githubKind(permissions), args, options.provider, targets, "METRONOME_WORKSTREAM="+ws, "METRONOME_ITEMS="+file.Name(), "METRONOME_INTAKE_PROVIDER="+options.provider)
	if err != nil {
		return api.IntakeRequest{}, err
	}
	a.reportOwnerNotes(ctx, owner, notInstalledNotes(targets, missing, unchecked))
	cmd.Env = env
	cmd.Env = withLoopEnv(cmd.Env, options.env)
	redact := a.redact
	if a.intakeStderrSecrets != nil {
		redact = func(value string) string { return a.redactWithSecrets(value, a.intakeStderrSecrets) }
	}
	if options.redact != nil {
		redact = func(value string) string { return options.redact(redactSecrets(value, a.intakeStderrSecrets)) }
	}
	stderr := &redactingOutput{writer: a.errOut, redact: redact}
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	cmd.WaitDelay = 5 * time.Second
	runErr := cmd.Run()
	flushErr := stderr.flush()
	if a.holds(stdout.Bytes()) {
		return api.IntakeRequest{}, fmt.Errorf("command output contains the GitHub App token")
	}
	if options.bearer != "" && bytes.Contains(stdout.Bytes(), []byte(options.bearer)) {
		return api.IntakeRequest{}, fmt.Errorf("source output contains the configured bearer token")
	}
	if flushErr != nil {
		return api.IntakeRequest{}, flushErr
	}
	if err := runErr; err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return api.IntakeRequest{}, fmt.Errorf("command exited %d", exit.ExitCode())
		}
		return api.IntakeRequest{}, fmt.Errorf("command failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return api.IntakeRequest{}, err
	}
	if !utf8.Valid(stdout.Bytes()) {
		return api.IntakeRequest{}, fmt.Errorf("source output is not UTF-8")
	}
	req, err := decodeIntake(&stdout, ws)
	if err != nil {
		if options.bearer != "" || options.redact != nil {
			return api.IntakeRequest{}, fmt.Errorf("source output is not a valid backlog")
		}
		return api.IntakeRequest{}, fmt.Errorf("command output is not a backlog: %w", err)
	}
	if options.bearer != "" || options.redact != nil {
		encoded, err := json.Marshal(req)
		if err != nil {
			return api.IntakeRequest{}, fmt.Errorf("source output is not a valid backlog")
		}
		if a.holds(encoded) {
			return api.IntakeRequest{}, fmt.Errorf("command output contains the GitHub App token")
		}
		if stateContainsBearer(encoded, options.bearer) {
			return api.IntakeRequest{}, fmt.Errorf("source output contains the configured bearer token")
		}
	}
	req.Source = options.source
	return req, nil
}

func intakeSummary(res flow.Result) string {
	counts := make(map[string]int)
	for _, event := range res.Events {
		if event.Type == flow.EvItemOwnerChanged {
			var change struct {
				Owner    string `json:"owner"`
				Previous string `json:"previous"`
			}
			if err := json.Unmarshal(event.Data, &change); err == nil && change.Owner == change.Previous {
				continue
			}
		}
		counts[event.Type]++
	}
	var parts []string
	if n := counts[flow.EvItemAdded]; n == 1 {
		parts = append(parts, "added 1 item")
	} else if n > 1 {
		parts = append(parts, fmt.Sprintf("added %d items", n))
	}
	for _, change := range []struct{ event, verb string }{
		{flow.EvItemUpdated, "updated"}, {flow.EvItemUnlisted, "unlisted"}, {flow.EvItemRestored, "restored"},
		{flow.EvItemShelved, "shelved"}, {flow.EvItemOwnerChanged, "changed owner of"},
		{flow.EvItemSourceOwnerNormalised, "normalized source owner of"},
	} {
		if n := counts[change.event]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", change.verb, n))
		}
	}
	if len(parts) == 0 {
		return "found nothing new"
	}
	return strings.Join(parts, ", ")
}

func decodeIntake(reader io.Reader, ws string) (api.IntakeRequest, error) {
	var req api.IntakeRequest
	dec := json.NewDecoder(reader)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return req, fmt.Errorf("expected exactly one JSON value")
	}
	if req.Items == nil {
		return req, fmt.Errorf("intake needs an items array")
	}
	if req.Workstream != "" && req.Workstream != ws {
		return req, fmt.Errorf("workstream flag and command output disagree")
	}
	if err := flow.ValidateIgnoredRefs(*req.Items, req.Ignored); err != nil {
		return req, err
	}
	req.Workstream = ws
	return req, nil
}
