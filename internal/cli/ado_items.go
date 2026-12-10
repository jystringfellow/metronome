package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

var queryID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func (a *app) ado(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "publish" {
		return a.adoPublish(ctx, args[1:])
	}
	if len(args) == 0 || args[0] != "items" {
		return usagef("usage: ado items --org URL --project NAME (--wiql FILE | --query ID) [--owner WHO] [--ready-states S,...] [--instance NAME [--assignee WHO]] [--take-assigned WHO,...] [--slice-type TYPE]; or ado publish --org URL --project NAME --instance NAME --assignee WHO [--process PROCESS] [--no-default-map] [--map TRANSITION=STATE|TYPE:TRANSITION=STATE|TYPE:=] [--take-assigned WHO,...]")
	}
	fs := newFlags("ado items")
	org := fs.String("org", "", "")
	project := fs.String("project", "", "")
	wiql := fs.String("wiql", "", "")
	query := fs.String("query", "", "")
	owner := fs.String("owner", "", "")
	states := fs.String("ready-states", ado.DefaultReadyStates, "")
	instance := fs.String("instance", "", "")
	assignee := fs.String("assignee", "", "")
	takeAssigned := fs.String("take-assigned", "", "")
	sliceType := fs.String("slice-type", "", "")
	if err := parse(fs, args[1:], 0); err != nil {
		return err
	}
	orgURL, projectName, err := adoTarget(*org, *project)
	if err != nil {
		return err
	}
	if *instance != "" && !github.InstanceName.MatchString(*instance) {
		return usagef("--instance must be a lowercase instance name of 1 to 32 characters")
	}
	var fileSet, querySet, assigneeSet, takeAssignedSet bool
	fs.Visit(func(flagValue *flag.Flag) {
		fileSet = fileSet || flagValue.Name == "wiql"
		querySet = querySet || flagValue.Name == "query"
		assigneeSet = assigneeSet || flagValue.Name == "assignee"
		takeAssignedSet = takeAssignedSet || flagValue.Name == "take-assigned"
	})
	taken, err := parseTakeAssigned(*takeAssigned, takeAssignedSet)
	if err != nil {
		return err
	}
	if assigneeSet {
		if *instance == "" {
			return usagef("--assignee requires --instance")
		}
		if strings.TrimSpace(*assignee) == "" || strings.ContainsFunc(*assignee, unicode.IsControl) {
			return usagef("--assignee must be nonempty and contain no control characters")
		}
	}
	if fileSet == querySet {
		return usagef("specify exactly one of --wiql or --query")
	}
	if *sliceType != "" && !ado.ValidSliceType(*sliceType) {
		return usagef("--slice-type must name a work item type")
	}
	target := ado.Target{Org: orgURL, Project: projectName, QueryID: *query}
	if fileSet {
		data, err := os.ReadFile(*wiql)
		if err != nil {
			return usagef("read --wiql %q: %v", *wiql, err)
		}
		if strings.TrimSpace(string(data)) == "" {
			return usagef("--wiql file %q is empty", *wiql)
		}
		target.WIQL = string(data)
	} else if !queryID.MatchString(*query) {
		return usagef("--query must be a GUID")
	}
	ready := strings.Split(*states, ",")
	for index, state := range ready {
		ready[index] = strings.TrimSpace(state)
		if ready[index] == "" {
			return usagef("--ready-states cannot contain empty entries")
		}
	}
	ids, err := a.boards.Query(ctx, target)
	if err != nil {
		return err
	}
	items, err := a.boards.WorkItems(ctx, target.Org, target.Project, ids)
	if err != nil {
		return err
	}
	if os.Getenv("METRONOME_INTAKE_PROVIDER") == "ado" {
		for _, item := range items {
			if !strings.EqualFold(target.Project, item.Project) {
				return fmt.Errorf("Azure DevOps query returned work outside the selected project")
			}
		}
	}
	if path := os.Getenv("METRONOME_ITEMS"); path != "" {
		var snapshot *struct {
			Repos []string `json:"repos"`
		}
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &snapshot) != nil || snapshot == nil {
			target.ArtifactPolicyInvalid = true
		} else {
			target.ArtifactRepos = snapshot.Repos
			for _, repo := range snapshot.Repos {
				if !github.ValidRepo(repo) {
					target.ArtifactPolicyInvalid = true
				}
			}
		}
	}
	var children []ado.WorkItem
	if *sliceType != "" {
		listed := map[int]bool{}
		for _, item := range items {
			listed[item.ID] = true
		}
		var ids []int
		for _, item := range items {
			for _, id := range item.Children {
				if !listed[id] {
					listed[id] = true
					ids = append(ids, id)
				}
			}
		}
		if len(ids) > 0 {
			if children, err = a.boards.WorkItems(ctx, target.Org, target.Project, ids); err != nil {
				return err
			}
		}
	}
	items = ado.EnrichArtifactPRs(ctx, a.boards, target, items, taken)
	result, err := ado.Backlog(items, strings.TrimSpace(*owner), ready, *instance, strings.TrimSpace(*assignee), taken...)
	if err != nil {
		return err
	}
	if *sliceType != "" {
		result = ado.ImportChildSlices(result, items, children, *sliceType, *instance)
	}
	for _, note := range result.Notes {
		fmt.Fprintln(a.errOut, note)
	}
	return writeJSON(a.out, struct {
		Items   []flow.BacklogItem `json:"items"`
		Ignored []string           `json:"ignored,omitempty"`
	}{result.Items, result.Ignored})
}

func parseTakeAssigned(value string, set bool) ([]string, error) {
	if !set {
		return nil, nil
	}
	entries := strings.Split(value, ",")
	for index, entry := range entries {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" || strings.ContainsFunc(entry, unicode.IsControl) || utf8.RuneCountInString(trimmed) > 200 {
			return nil, usagef("--take-assigned must list nonempty entries without control characters")
		}
		entries[index] = trimmed
	}
	return entries, nil
}

func adoTarget(org, project string) (string, string, error) {
	parsed, err := url.Parse(strings.TrimSpace(org))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || strings.Contains(org, "#") {
		return "", "", usagef("--org must be an absolute HTTP(S) URL without query or fragment")
	}
	if strings.TrimSpace(project) == "" {
		return "", "", usagef("--project must be nonempty")
	}
	return strings.TrimRight(parsed.String(), "/"), strings.TrimSpace(project), nil
}
