package ado

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/github"
)

const githubLinkProvider = "ms.vss-work-web.github-link-data-provider"
const artifactTimeout = 10 * time.Second

var artifactGUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var githubPRArtifact = regexp.MustCompile(`^vstfs:///GitHub/PullRequest/([0-9a-fA-F-]+)%2[fF]([1-9][0-9]*)$`)

type artifactIdentifier struct {
	ItemType       int    `json:"itemType"`
	RepoInternalID string `json:"repoInternalId"`
	NumberOrSHA    string `json:"numberOrSHA"`
}

// ArtifactResolution is additive. Unresolved counts relations, including duplicates,
// so a missing result cannot silently turn a partial list into a complete one.
type ArtifactResolution struct {
	Refs       []string
	Unresolved int
}

// ArtifactResolver is optional: sources without it retain the linked-PR hold.
// Implementations must return one coverage result per supplied work item.
type ArtifactResolver interface {
	ResolveArtifactPRs(context.Context, Target, []WorkItem) []ArtifactResolution
}

func prArtifact(rel Relation) bool {
	return rel.Rel == "ArtifactLink" && (rel.Attributes.Name == "GitHub Pull Request" || rel.Attributes.Name == "Pull Request")
}

func artifactID(rel Relation) (artifactIdentifier, bool) {
	match := githubPRArtifact.FindStringSubmatch(rel.URL)
	if match == nil || !artifactGUID.MatchString(match[1]) {
		return artifactIdentifier{}, false
	}
	if number, err := strconv.Atoi(match[2]); err != nil || number <= 0 {
		return artifactIdentifier{}, false
	}
	return artifactIdentifier{1, strings.ToLower(match[1]), match[2]}, true
}

func artifactCount(work WorkItem) int {
	count := 0
	for _, rel := range work.Relations {
		if prArtifact(rel) {
			count++
		}
	}
	return max(count, work.LinkedPRs)
}

// EnrichArtifactPRs performs optional I/O outside Backlog, only on taken items.
// Neither a failed resolver nor a source lacking one changes required-read behavior.
func EnrichArtifactPRs(ctx context.Context, source Source, target Target, items []WorkItem, takeAssigned []string) []WorkItem {
	items = slices.Clone(items)
	var selected []WorkItem
	var indices []int
	for index, work := range items {
		if finished(work.State) || sliceMarked(work.Tags) || !includesFold(takeAssigned, work.AssignedTo) || takeoverText(work.AssignedTo) == "" || takeoverText(work.State) == "" || artifactCount(work) == 0 {
			continue
		}
		selected = append(selected, work)
		indices = append(indices, index)
	}
	resolver, ok := source.(ArtifactResolver)
	if !ok || len(selected) == 0 {
		return items
	}
	results := resolver.ResolveArtifactPRs(ctx, target, selected)
	if len(results) != len(selected) {
		return items
	}
	for index, result := range results {
		items[indices[index]].ArtifactPRs = &result
	}
	return items
}

func (az AZ) artifactCall(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, artifactTimeout)
	defer cancel()
	run := az.Run
	if run == nil {
		run = runAZ
	}
	data, err := run(ctx, args...)
	if err != nil || ctx.Err() != nil {
		return nil, errors.New("Development-panel lookup unavailable")
	}
	return data, nil
}

func (az AZ) artifactProject(ctx context.Context, target Target) (string, error) {
	if artifactGUID.MatchString(target.Project) {
		return target.Project, nil
	}
	data, err := az.artifactCall(ctx, "devops", "project", "show", "--org", target.Org, "--project", target.Project, "--detect", "false", "--output", "json")
	if err != nil {
		return "", err
	}
	var project struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(data, &project) != nil || !artifactGUID.MatchString(project.ID) {
		return "", errors.New("invalid project lookup")
	}
	return project.ID, nil
}

func (az AZ) lookupArtifactPRs(ctx context.Context, target Target, project string, work WorkItem, ids []artifactIdentifier) (map[artifactIdentifier]string, error) {
	body := struct {
		ContributionIDs     []string `json:"contributionIds"`
		DataProviderContext struct {
			Properties struct {
				Identifiers []artifactIdentifier `json:"identifiers"`
				URLs        []string             `json:"urls"`
				WorkItemID  int                  `json:"workItemId"`
			} `json:"properties"`
		} `json:"dataProviderContext"`
	}{ContributionIDs: []string{githubLinkProvider}}
	body.DataProviderContext.Properties.Identifiers = ids
	body.DataProviderContext.Properties.URLs = []string{}
	body.DataProviderContext.Properties.WorkItemID = work.ID
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	file, err := os.CreateTemp("", "metronome-ado-artifacts-*.json")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		return nil, errors.New("cannot write lookup request")
	}
	endpoint := strings.TrimRight(target.Org, "/") + "/_apis/Contribution/HierarchyQuery/project/" + url.PathEscape(project) + "?api-version=7.1-preview.1"
	data, err = az.artifactCall(ctx, "rest", "--method", "post", "--url", endpoint, "--resource", "499b84ac-1321-427f-aa17-267ca6975798", "--headers", "Content-Type=application/json", "--body", "@"+file.Name(), "--output", "json")
	if err != nil {
		return nil, err
	}
	return parseArtifactPRs(data, ids)
}

func parseArtifactPRs(data []byte, ids []artifactIdentifier) (map[artifactIdentifier]string, error) {
	var envelope struct {
		DataProviders map[string]json.RawMessage `json:"dataProviders"`
		ErrorMessage  *string                    `json:"errorMessage"`
	}
	if json.Unmarshal(data, &envelope) != nil || (envelope.ErrorMessage != nil && *envelope.ErrorMessage != "") {
		return nil, errors.New("invalid lookup envelope")
	}
	var provider struct {
		ErrorMessage *string `json:"errorMessage"`
		Items        []*struct {
			artifactIdentifier
			Repo         string  `json:"repoNameWithOwner"`
			State        *string `json:"state"`
			ErrorMessage *string `json:"errorMessage"`
		} `json:"resolvedLinkItems"`
	}
	if json.Unmarshal(envelope.DataProviders[githubLinkProvider], &provider) != nil || provider.Items == nil || (provider.ErrorMessage != nil && *provider.ErrorMessage != "") {
		return nil, errors.New("invalid lookup provider")
	}
	requested := map[artifactIdentifier]bool{}
	for _, id := range ids {
		requested[id] = true
	}
	refs := map[artifactIdentifier]string{}
	seen := map[artifactIdentifier]bool{}
	invalid := map[artifactIdentifier]bool{}
	for _, item := range provider.Items {
		if item == nil {
			return nil, errors.New("invalid lookup item")
		}
		id := item.artifactIdentifier
		id.RepoInternalID = strings.ToLower(id.RepoInternalID)
		if !requested[id] {
			continue
		}
		value := ""
		if item.State != nil && strings.TrimSpace(*item.State) != "" && (item.ErrorMessage == nil || *item.ErrorMessage == "") {
			repo, number, err := github.ParsePRRef(item.Repo + "#" + id.NumberOrSHA)
			if err == nil {
				value = github.FormatPRRef(repo, number)
			}
		}
		if value == "" || (seen[id] && refs[id] != value) {
			invalid[id] = true
		}
		seen[id], refs[id] = true, value
	}
	for id := range invalid {
		delete(refs, id)
	}
	return refs, nil
}

func (az AZ) ResolveArtifactPRs(ctx context.Context, target Target, items []WorkItem) []ArtifactResolution {
	results := make([]ArtifactResolution, len(items))
	var project string
	var projectErr error
	projectRead := false
	for index, work := range items {
		result := &results[index]
		result.Unresolved = artifactCount(work)
		var ids []artifactIdentifier
		for _, rel := range work.Relations {
			if !prArtifact(rel) {
				continue
			}
			if id, ok := artifactID(rel); ok && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			continue
		}
		if !projectRead {
			project, projectErr = az.artifactProject(ctx, target)
			projectRead = true
		}
		if projectErr != nil {
			continue
		}
		refs, err := az.lookupArtifactPRs(ctx, target, project, work, ids)
		if err != nil {
			continue
		}
		for _, rel := range work.Relations {
			if id, ok := artifactID(rel); prArtifact(rel) && ok && refs[id] != "" {
				result.Refs = append(result.Refs, refs[id])
				result.Unresolved--
			}
		}
	}
	return results
}
