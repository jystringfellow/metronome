package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"unicode"

	"github.com/jystringfellow/metronome/internal/github"
)

func (a *app) githubPublish(ctx context.Context, args []string) error {
	fs := newFlags("github publish")
	label := fs.String("label", "metronome", "")
	claim := fs.String("claim", "label", "")
	claimLogin := fs.String("claim-login", "", "")
	project := fs.String("project", "", "")
	instance := fs.String("instance", "", "")
	field := fs.String("status-field", "Status", "")
	assignee := fs.String("assignee", "", "")
	mapping := github.DefaultMapping()
	fs.Func("map", "", func(value string) error {
		name, target, ok := strings.Cut(value, "=")
		if !ok || !github.KnownTransition(name) {
			return usagef("--map needs a known TRANSITION=OPTION")
		}
		mapping[name] = target
		return nil
	})
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	if *claim != "label" && *claim != "comment" {
		return usagef("--claim must be label or comment")
	}
	var invalid string
	var projectSet bool
	var labelSet bool
	var ineffective string
	fs.Visit(func(f *flag.Flag) {
		if *claim == "comment" && (f.Name == "map" || f.Name == "status-field") {
			ineffective = f.Name
		}
		labelSet = labelSet || f.Name == "label"
		projectSet = projectSet || f.Name == "project"
		if (f.Name == "claim-login" || *claim == "comment" && f.Name == "assignee") && (strings.TrimSpace(f.Value.String()) == "" || strings.ContainsFunc(f.Value.String(), unicode.IsControl)) {
			invalid = f.Name
		}
	})
	if labelSet && *claim == "label" {
		return usagef("--label is not supported with --claim=label")
	}
	if ineffective != "" {
		return usagef("--%s is not supported with --claim=comment", ineffective)
	}
	if strings.TrimSpace(*label) == "" || strings.Contains(*label, ",") {
		return usagef("--label must be one nonempty label")
	}
	if invalid != "" {
		return usagef("--%s must be nonempty and contain no control characters", invalid)
	}
	var selected github.Project
	if projectSet || *claim != "comment" {
		var err error
		selected, err = github.ParseProject(*project)
		if err != nil {
			return usagef("%v", err)
		}
	}
	if !github.InstanceName.MatchString(*instance) {
		return usagef("--instance must be a lowercase instance name of 1 to 32 characters")
	}
	if strings.TrimSpace(*field) == "" {
		return usagef("--status-field cannot be empty")
	}
	err := a.projects.Publish(ctx, github.PublishOptions{Label: *label, Claim: *claim, ClaimLogin: strings.TrimSpace(*claimLogin), Project: selected, Repo: os.Getenv("METRONOME_PUBLISHER_REPO"), Field: *field, Instance: *instance, Assignee: strings.TrimSpace(*assignee), StateFile: os.Getenv("METRONOME_PUBLISHER_STATE"), Mapping: mapping}, a.stdin, a.out, a.errOut)
	var author *github.ClaimAuthorError
	if errors.As(err, &author) {
		fmt.Fprintf(a.errOut, "github publish: %s\n", a.redact(err.Error()))
		return exitStatus(claimAuthorExitCode)
	}
	return err
}
