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

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

const githubLinkProvider = "ms.vss-work-web.github-link-data-provider"
const artifactTimeout = 10 * time.Second
const artifactCallLimit = 10
const artifactIdentifierLimit = 11

var errArtifactTransport = errors.New("Development-panel lookup unavailable")

var artifactGUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var githubPRArtifact = regexp.MustCompile(`^vstfs:///GitHub/PullRequest/([0-9a-fA-F-]+)%2[fF]([1-9][0-9]*)$`)

type artifactIdentifier struct {
	ItemType       int    `json:"itemType"`
	RepoInternalID string `json:"repoInternalId"`
	NumberOrSHA    string `json:"numberOrSHA"`
}

type ArtifactResolution struct {
	Refs       []string
	OpenRefs   []string
	Unresolved int
}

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
		if target.ArtifactPolicyInvalid {
			result.Refs = nil
			result.Unresolved = artifactCount(selected[index])
		}
		if len(target.ArtifactRepos) > 0 {
			var admitted []string
			for _, value := range result.Refs {
				repo, _, err := github.ParsePRRef(value)
				if err == nil && includesFold(target.ArtifactRepos, repo) {
					admitted = append(admitted, value)
				} else {
					result.Unresolved++
				}
			}
			result.Refs = admitted
		}
		items[indices[index]].ArtifactPRs = &result
	}
	return items
}

func (az AZ) artifactCall(ctx context.Context, args ...string) ([]byte, error) {
	timeout := az.artifactTimeout
	if timeout == 0 {
		timeout = artifactTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	run := az.Run
	if run == nil {
		run = runAZ
	}
	data, err := run(ctx, args...)
	if err != nil || ctx.Err() != nil {
		return nil, errArtifactTransport
	}
	return data, nil
}

func (az AZ) artifactProject(ctx context.Context, target Target) (string, error) {
	if artifactGUID.MatchString(target.Project) {
		return target.Project, nil
	}
	data, err := az.artifactCall(ctx, "devops", "project", "show", "--org", target.Org, "--project="+target.Project, "--detect", "false", "--output", "json")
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

func (az AZ) lookupArtifactPRs(ctx context.Context, target Target, project string, work WorkItem, ids []artifactIdentifier) (map[artifactIdentifier]artifactRef, error) {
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

type artifactRef struct {
	Ref  string
	Open bool
}

func parseArtifactPRs(data []byte, ids []artifactIdentifier) (map[artifactIdentifier]artifactRef, error) {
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
			Provider     string  `json:"providerKey"`
			URL          string  `json:"url"`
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
	refs := map[artifactIdentifier]artifactRef{}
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
		value := artifactRef{}
		if item.State != nil && strings.TrimSpace(*item.State) != "" && (item.ErrorMessage == nil || *item.ErrorMessage == "") {
			repo, number, err := github.ParsePRRef(item.Repo + "#" + id.NumberOrSHA)
			if urlRef, ok := github.PRURLRef(item.URL); err == nil && ok && item.Provider == "github.com" && urlRef == github.FormatPRRef(repo, number) {
				value = artifactRef{urlRef, strings.EqualFold(*item.State, "Open")}
			}
		}
		if value.Ref == "" || (seen[id] && refs[id] != value) {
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
	calls, stopped := 0, !artifactOrg(target.Org)
	for index, work := range items {
		result := &results[index]
		result.Unresolved = artifactCount(work)
		var ids []artifactIdentifier
		for _, rel := range work.Relations {
			if !prArtifact(rel) {
				continue
			}
			if id, ok := artifactID(rel); ok && len(ids) < artifactIdentifierLimit && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 || stopped || calls >= artifactCallLimit {
			continue
		}
		if !projectRead {
			if !artifactGUID.MatchString(target.Project) {
				calls++
			}
			project, projectErr = az.artifactProject(ctx, target)
			projectRead = true
		}
		if projectErr != nil || calls >= artifactCallLimit {
			continue
		}
		calls++
		refs, err := az.lookupArtifactPRs(ctx, target, project, work, ids)
		if err != nil {
			stopped = errors.Is(err, errArtifactTransport)
			continue
		}
		for _, rel := range work.Relations {
			if id, ok := artifactID(rel); prArtifact(rel) && ok && refs[id].Ref != "" {
				result.Refs = append(result.Refs, refs[id].Ref)
				if refs[id].Open {
					result.OpenRefs = append(result.OpenRefs, refs[id].Ref)
				}
				result.Unresolved--
			}
		}
	}
	return results
}

func artifactOrg(value string) bool {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(value, "#") || u.RawPath != "" {
		return false
	}
	host := strings.ToLower(u.Host)
	path := strings.TrimSuffix(u.Path, "/")
	validName := regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	if host == "dev.azure.com" {
		return validName.MatchString(strings.TrimPrefix(path, "/")) && strings.HasPrefix(path, "/")
	}
	return strings.HasSuffix(host, ".visualstudio.com") && validName.MatchString(strings.TrimSuffix(host, ".visualstudio.com")) && (path == "" || path == "/DefaultCollection")
}

func admitArtifactPRs(baseline []string, result ArtifactResolution) ArtifactResolution {
	var admitted []string
	for _, value := range result.Refs {
		if len(baseline) > 0 && !slices.Contains(baseline, value) {
			result.Unresolved++
			continue
		}
		admitted = append(admitted, value)
	}
	refs, err := flow.NormalisePRs(admitted)
	open := map[string]bool{}
	for _, value := range refs {
		if slices.Contains(result.OpenRefs, value) {
			open[value] = true
		}
	}
	if err != nil || (len(baseline) == 0 && len(open) > 1) {
		result.Unresolved += len(admitted)
		admitted = nil
	}
	result.Refs = admitted
	return result
}
