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
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

type managerContext struct {
	Workstream string      `json:"workstream"`
	Repos      []string    `json:"repos"`
	Items      []flow.Item `json:"items"`
}

type managerReport struct {
	Summary string
	Notes   []string
}

func (a *app) manage(ctx context.Context, args []string) error {
	separator := slices.Index(args, "--")
	if separator < 0 || separator == len(args)-1 {
		return usagef("give -- CMD [ARGS...]")
	}
	fs := newFlags("manage")
	ws := fs.String("workstream", "", "")
	owner := fs.String("github-owner", "", "")
	permissions := fs.String("github-permissions", "", "")
	force := fs.Bool("force", false, "")
	if err := parse(fs, args[:separator], 0); err != nil {
		return err
	}
	if *ws == "" {
		return usagef("--workstream NAME is required")
	}
	if *owner != "" && !githubapp.ValidOwner(*owner) {
		return usagef("invalid --github-owner")
	}
	if !instance.ValidGitHubPermissions(*permissions) {
		return usagef("invalid --github-permissions; use read or write")
	}
	if a.requestID != "" {
		return usagef("manage does not accept --request-id")
	}
	return a.managerOnce(ctx, *ws, *owner, *permissions, args[separator+1:], func(board api.Board) error {
		if *force {
			return nil
		}
		for _, loop := range board.Loops {
			if loop.Kind == "manager" && loop.Workstream == *ws {
				return fmt.Errorf("workstream %s has a scheduled manager (loop %q, %s); serve is its single writer; pass --force to run once anyway", *ws, loop.Name, loop.State)
			}
		}
		return nil
	})
}

func (a *app) managerOnce(ctx context.Context, ws, owner, permissions string, args []string, refuse func(api.Board) error) error {
	var board api.Board
	if err := a.client.Get(ctx, "/v1/board?workstream="+url.QueryEscape(ws), &board); err != nil {
		return err
	}
	if refuse != nil {
		if err := refuse(board); err != nil {
			return err
		}
	}
	snapshot := managerContext{Workstream: ws, Repos: []string{}, Items: board.Items}
	if snapshot.Items == nil {
		snapshot.Items = []flow.Item{}
	}
	for _, stream := range board.Workstreams {
		if stream.Name == ws && stream.Repos != nil {
			snapshot.Repos = stream.Repos
			break
		}
	}
	file, err := os.CreateTemp("", "metronome-manager-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(snapshot)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}

	var stdout bytes.Buffer
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	targets := append(commandTargets(args), snapshot.Repos...)
	env, missing, unchecked, err := a.ownerChildEnv(ctx, owner, githubKind(permissions), args, "", targets, "METRONOME_WORKSTREAM="+ws, "METRONOME_CONTEXT="+file.Name())
	if err != nil {
		return err
	}
	a.reportOwnerNotes(ctx, owner, notInstalledNotes(targets, missing, unchecked))
	cmd.Env = env
	if a.auth != nil && a.auth.source != nil {
		// In App mode childEnv strips ambient tokens, even when no owner resolves.
		for _, entry := range cmd.Env {
			if token, ok := strings.CutPrefix(entry, "GH_TOKEN="); ok {
				cmd.Env = append(cmd.Env, "GITHUB_TOKEN="+token)
				break
			}
		}
	}
	stderr := &redactingOutput{writer: a.errOut, redact: a.redact}
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	cmd.WaitDelay = 5 * time.Second
	runErr := cmd.Run()
	flushErr := stderr.flush()
	if a.holds(stdout.Bytes()) {
		return fmt.Errorf("command output contains the GitHub App token")
	}
	if flushErr != nil {
		return flushErr
	}
	if runErr != nil {
		var exit *exec.ExitError
		if errors.As(runErr, &exit) {
			return fmt.Errorf("command exited %d", exit.ExitCode())
		}
		return fmt.Errorf("command failed: %w", runErr)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	report, err := decodeManager(stdout.Bytes())
	if err != nil {
		return fmt.Errorf("command output is not a manager report: %w", err)
	}
	// Check decoded strings too: JSON escapes can hide a token from the raw check.
	if a.holds([]byte(report.Summary)) || slices.ContainsFunc(report.Notes, func(note string) bool { return a.holds([]byte(note)) }) {
		return fmt.Errorf("command output contains the GitHub App token")
	}
	printLine := func(label, text string) error {
		_, err := fmt.Fprintf(a.out, "%s: %s\n", label, a.managerLine(text))
		return err
	}
	if reporter := supervise.ReporterFrom(ctx); reporter != nil {
		const summaryLimit = 300
		// Redact before truncating so a partial token cannot reach loop health.
		summary := strings.TrimSpace(a.managerLine(report.Summary))
		if runes := []rune(summary); len(runes) > summaryLimit {
			summary = string(runes[:summaryLimit-1]) + "…"
		}
		reporter.Summarize(summary)
	} else if report.Summary != "" {
		if err := printLine("summary", report.Summary); err != nil {
			return err
		}
	}
	for _, note := range report.Notes {
		if err := printLine("note", note); err != nil {
			return err
		}
	}
	return nil
}

func (a *app) managerLine(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, flow.RedactRunTokens(a.redact(text)))
}

func decodeManager(data []byte) (managerReport, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return managerReport{}, nil
	}
	wire := &struct {
		Summary *string    `json:"summary"`
		Notes   *[]*string `json:"notes"`
	}{Summary: new(string), Notes: new([]*string)}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return managerReport{}, err
	}
	if wire == nil {
		return managerReport{}, fmt.Errorf("expected a JSON object")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return managerReport{}, fmt.Errorf("expected exactly one JSON value")
	}
	if wire.Summary == nil || wire.Notes == nil {
		return managerReport{}, fmt.Errorf("summary must be a string and notes must be an array of strings")
	}
	report := managerReport{Summary: *wire.Summary}
	for _, note := range *wire.Notes {
		if note == nil {
			return managerReport{}, fmt.Errorf("notes must be an array of strings")
		}
		report.Notes = append(report.Notes, *note)
	}
	return report, nil
}
