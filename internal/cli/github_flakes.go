package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

type excludedWorkflows struct {
	names []string
	set   bool
}

func (e *excludedWorkflows) String() string { return strings.Join(e.names, ", ") }

func (e *excludedWorkflows) Set(value string) error {
	if !e.set || value == "" {
		e.names = nil
	}
	e.set = true
	if value != "" {
		e.names = append(e.names, value)
	}
	return nil
}

func (a *app) githubFlakes(ctx context.Context, args []string) error {
	fs := newFlags("github flakes")
	var opts github.FlakeOptions
	fs.StringVar(&opts.Repo, "repo", "", "")
	fs.StringVar(&opts.Assignee, "assignee", "", "")
	project := fs.String("project", "", "")
	fs.IntVar(&opts.MinFlips, "min-flips", 2, "")
	days := fs.Int("days", 7, "")
	exclude := excludedWorkflows{names: []string{"release"}}
	fs.Var(&exclude, "exclude-workflow", "")
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	if !github.ValidRepo(opts.Repo) {
		return usagef("--repo must be OWNER/NAME")
	}
	opts.Assignee = strings.TrimSpace(opts.Assignee)
	if !githubapp.ValidOwner(opts.Assignee) {
		return usagef("--assignee must be a GitHub login")
	}
	if *project != "" {
		parsed, err := github.ParseProject(*project)
		if err != nil {
			return usagef("--project: %v", err)
		}
		opts.Project = &parsed
	}
	if opts.MinFlips < 1 {
		return usagef("--min-flips must be at least 1")
	}
	if *days < 1 {
		return usagef("--days must be at least 1")
	}
	if os.Getenv("METRONOME_CONTEXT") == "" {
		return fmt.Errorf("flakes runs only as a manager command (METRONOME_CONTEXT is unset); run it with metronome manage or a scheduled manager")
	}
	opts.Since = a.now().UTC().AddDate(0, 0, -*days)
	opts.Exclude = exclude.names
	report, err := a.gh.FileFlakes(ctx, opts)
	notes := make([]string, 0, len(report.Filed)+len(report.Notes))
	for _, issue := range report.Filed {
		notes = append(notes, fmt.Sprintf("filed %s#%d for flaky check %s (%s, %d commits)", opts.Repo, issue.Number, strings.TrimPrefix(issue.Title, "Flaky check: "), issue.Key, issue.Commits))
	}
	notes = append(notes, report.Notes...)
	if err != nil {
		for _, note := range notes {
			fmt.Fprintln(a.errOut, "note "+a.managerLine(note))
		}
		return err
	}
	summary := "no new flaky checks"
	switch len(report.Filed) {
	case 0:
	case 1:
		summary = "filed 1 flaky check"
	default:
		summary = fmt.Sprintf("filed %d flaky checks", len(report.Filed))
	}
	return json.NewEncoder(a.out).Encode(struct {
		Summary string   `json:"summary"`
		Notes   []string `json:"notes"`
	}{summary, notes})
}
