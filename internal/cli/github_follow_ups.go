package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

func (a *app) githubFollowUps(ctx context.Context, args []string) error {
	fs := newFlags("github follow-ups")
	var opts github.FollowUpOptions
	fs.StringVar(&opts.Repo, "repo", "", "")
	project := fs.String("project", "", "")
	fs.StringVar(&opts.Assignee, "assignee", "", "")
	fs.StringVar(&opts.RankField, "rank-field", "Rank", "")
	fs.StringVar(&opts.Path, "path", "DECISIONS.md", "")
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	if !github.ValidRepo(opts.Repo) {
		return usagef("--repo must be OWNER/NAME")
	}
	var err error
	if opts.Project, err = github.ParseProject(*project); err != nil {
		return usagef("--project: %v", err)
	}
	opts.Assignee = strings.TrimSpace(opts.Assignee)
	if !githubapp.ValidOwner(opts.Assignee) {
		return usagef("--assignee must be a GitHub login")
	}
	if strings.TrimSpace(opts.RankField) == "" {
		return usagef("--rank-field must not be blank")
	}
	if opts.Path == "." || opts.Path == ".." || strings.HasPrefix(opts.Path, "../") ||
		path.IsAbs(opts.Path) || path.Clean(opts.Path) != opts.Path || strings.ContainsAny(opts.Path, "?#\\") {
		return usagef("--path must be a clean relative file path without ?, # or backslash")
	}
	if os.Getenv("METRONOME_CONTEXT") == "" {
		return fmt.Errorf("follow-ups runs only as a manager command (METRONOME_CONTEXT is unset); run it with metronome manage or a scheduled manager")
	}

	report, err := a.gh.FileFollowUps(ctx, opts)
	notes := make([]string, 0, len(report.Filed)+len(report.Notes))
	for _, issue := range report.Filed {
		notes = append(notes, fmt.Sprintf("filed %s#%d for %s (%s line %d)", opts.Repo, issue.Number, issue.ID, opts.Path, issue.Line))
	}
	notes = append(notes, report.Notes...)
	if err != nil {
		for _, note := range notes {
			fmt.Fprintln(a.errOut, "note "+a.managerLine(note))
		}
		return err
	}
	summary := "no new follow-ups"
	switch len(report.Filed) {
	case 0:
	case 1:
		summary = "filed 1 follow-up"
	default:
		summary = fmt.Sprintf("filed %d follow-ups", len(report.Filed))
	}
	return json.NewEncoder(a.out).Encode(struct {
		Summary string   `json:"summary"`
		Notes   []string `json:"notes"`
	}{summary, notes})
}
