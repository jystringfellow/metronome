package cli

import (
	"context"
	"flag"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func (a *app) githubIssues(ctx context.Context, args []string) error {
	fs := newFlags("github issues")
	repo := fs.String("repo", "", "")
	label := fs.String("label", "metronome", "")
	project := fs.String("project", "", "")
	field := fs.String("rank-field", "Rank", "")
	owner := fs.String("owner", "", "")
	instance := fs.String("instance", "", "")
	assignee := fs.String("assignee", "", "")
	claimComments := fs.Bool("claim-comments", false, "")
	claimLogin := fs.String("claim-login", "", "")
	plan := fs.Bool("plan", false, "")
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	if !github.ValidRepo(*repo) {
		return usagef("--repo must be OWNER/NAME")
	}
	if strings.TrimSpace(*label) == "" || strings.Contains(*label, ",") {
		return usagef("--label must be one nonempty label")
	}
	if *instance != "" && !github.InstanceName.MatchString(*instance) {
		return usagef("invalid --instance")
	}
	var projectSet, fieldSet, assigneeSet, claimLoginSet bool
	fs.Visit(func(f *flag.Flag) {
		claimLoginSet = claimLoginSet || f.Name == "claim-login"
		projectSet = projectSet || f.Name == "project"
		fieldSet = fieldSet || f.Name == "rank-field"
		assigneeSet = assigneeSet || f.Name == "assignee"
	})
	if assigneeSet {
		if *instance == "" {
			return usagef("--assignee requires --instance")
		}
		if strings.TrimSpace(*assignee) == "" || strings.ContainsFunc(*assignee, unicode.IsControl) {
			return usagef("--assignee must be nonempty and contain no control characters")
		}
	}
	if claimLoginSet && (strings.TrimSpace(*claimLogin) == "" || strings.ContainsFunc(*claimLogin, unicode.IsControl)) {
		return usagef("--claim-login must be nonempty and contain no control characters")
	}
	var selected github.Project
	if projectSet {
		var err error
		selected, err = github.ParseProject(*project)
		if err != nil {
			return usagef("%v", err)
		}
		if strings.TrimSpace(*field) == "" {
			return usagef("--rank-field cannot be empty")
		}
	} else if fieldSet {
		return usagef("--rank-field requires --project")
	}
	issues, err := a.issues.OpenIssues(ctx, *repo, *label)
	if err != nil {
		return err
	}
	login := strings.TrimSpace(*assignee)
	if !assigneeSet && slices.ContainsFunc(issues, func(issue github.Issue) bool {
		return len(issue.Assignees) > 0 && issue.HasClaim(*instance)
	}) {
		repoOwner, _, _ := strings.Cut(*repo, "/")
		login, err = a.issues.Login(ctx, repoOwner)
		if err != nil {
			return fmt.Errorf("could not read the signed-in login (give --assignee LOGIN; required with a GitHub App): %w", err)
		}
	}
	identity := strings.TrimSpace(*claimLogin)
	if identity == "" {
		identity = login
	}
	if *claimComments {
		for i := range issues {
			if issues[i].Comments == 0 {
				continue
			}
			issues[i].CommentClaims, err = a.issues.CommentClaims(ctx, *repo, issues[i].Number)
			if err != nil {
				return err
			}
			if identity == "" && slices.ContainsFunc(issues[i].CommentClaims, func(claim github.CommentClaim) bool { return claim.Instance == *instance }) {
				repoOwner, _, _ := strings.Cut(*repo, "/")
				identity, err = a.issues.Login(ctx, repoOwner)
				if err != nil {
					return fmt.Errorf("could not read claim login (give --claim-login LOGIN): %w", err)
				}
			}
		}
	}
	linked, err := a.issues.LinkedPRs(ctx, *repo, *label)
	if err != nil {
		return err
	}
	var ranks map[int]float64
	if projectSet {
		ranks, err = a.issues.ProjectRanks(ctx, selected, *field, *repo)
		if err != nil {
			return err
		}
	}
	items, notes, err := github.IssueBacklogWithNotes(*repo, strings.TrimSpace(*owner), issues, ranks, github.IssueOptions{
		Instance: *instance, ClaimLogin: identity, Assignee: login, Linked: linked, Plan: *plan,
	})
	if err != nil {
		return err
	}
	for _, note := range notes {
		fmt.Fprintln(a.errOut, note)
	}
	return writeJSON(a.out, struct {
		Items []flow.BacklogItem `json:"items"`
	}{items})
}
