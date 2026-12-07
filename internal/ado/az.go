package ado

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/jystringfellow/metronome/internal/processenv"
)

type AZ struct {
	Run func(ctx context.Context, args ...string) ([]byte, error)
}

type Target struct {
	Org, Project, WIQL, QueryID string
}

type Source interface {
	Query(ctx context.Context, target Target) ([]int, error)
	WorkItems(ctx context.Context, org, project string, ids []int) ([]WorkItem, error)
}

type Hyperlink struct{ URL, Comment string }

// Relation retains the original response position, including unrelated relations.
type Relation struct {
	Index      int
	Rel, URL   string
	Attributes struct{ Name, Comment string }
}

type WorkItem struct {
	Parent                                                    int
	Children                                                  []int
	Relations                                                 []Relation
	LinkedPRs                                                 int
	ID                                                        int
	Title, State, AssignedTo, Description, AcceptanceCriteria string
	Rank                                                      *float64
	Tags                                                      []string
	Predecessors                                              []int
	Rev                                                       int
	Project, Type                                             string
	Links                                                     []string
	Hyperlinks                                                []Hyperlink
}

func runAZ(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "az", args...)
	cmd.Env = processenv.WithoutSlackToken(cmd.Environ())
	var stderr azStderr
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && ctx.Err() == nil {
			return nil, newAZExit(exit.ExitCode(), classifyAZInvocationStatus(stderr.data, args))
		}
		return nil, errors.New("az failed to start or was canceled")
	}
	return out, nil
}

const maxAZStderr = 64 * 1024

type azStderr struct{ data []byte }

func (b *azStderr) Write(p []byte) (int, error) {
	n := len(p)
	b.data = append(b.data, p[:min(len(p), maxAZStderr-len(b.data))]...)
	return n, nil
}

// Match HTTP diagnostics, never arbitrary exit codes or unrelated digit strings.
var azCreateHTTPStatus = regexp.MustCompile(`(?i)\b(?:http(?:/[0-9.]+)?(?: (?:error|status(?: code)?))?|status(?: code)?|response code)[:= '"]+([45][0-9]{2}|bad request|unauthorized|not found|conflict|precondition failed|proxy authentication required|forbidden|toomanyrequests|too many requests)\b|\b(403)\s*\(forbidden\)|\b(429)\s*\(too many requests\)|\boperation returned a ([45][0-9]{2}) status code\.|\b(the requested resource requires user authentication):`)

func classifyAZStatus(data []byte) int {
	status := classifyHTTPStatus(data, azCreateHTTPStatus)
	switch status {
	case 401, 403, 407, 429:
		return status
	}
	return 0
}

// Child reads and metadata need definite absence; create needs rejection codes.
func classifyAZInvocationStatus(data []byte, args []string) int {
	resource, method := "", ""
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--resource" {
			resource = args[i+1]
		}
		if args[i] == "--http-method" {
			method = args[i+1]
		}
	}
	if resource == "workitems" && method == "PATCH" {
		status := classifyHTTPStatus(data, azCreateHTTPStatus)
		switch status {
		case 401, 403, 404, 407, 429:
			return status
		}
		return 0
	}
	if resource == "workitems" || resource == "workitemtypes" || resource == "workitemtypefields" {
		return classifyHTTPStatus(data, azCreateHTTPStatus)
	}
	return classifyAZStatus(data)
}

// Azure CLI emits this contextual diagnostic before it can send an HTTP request.
var azLoginRequired = regexp.MustCompile(`(?i)\b(?:please run|before you can run azure devops commands, you need to run) ['"\x60]?(?:az login|az devops login)['"\x60]? (?:to (?:setup account|set up account|log in|login)|command(?: first)?\b)|\bbefore you can run azure devops commands, you need to run the login command\s*\(az (?:devops )?login\b`)

func classifyHTTPStatus(data []byte, pattern *regexp.Regexp) int {
	matches := pattern.FindAllSubmatch(data, -1)
	status := 0
	if azLoginRequired.Match(data) {
		status = 401
	}
	for _, match := range matches {
		for _, group := range match[1:] {
			if len(group) == 0 {
				continue
			}
			code, _ := strconv.Atoi(string(group))
			switch strings.ToLower(string(group)) {
			case "bad request":
				code = 400
			case "unauthorized", "the requested resource requires user authentication":
				code = 401
			case "not found":
				code = 404
			case "conflict":
				code = 409
			case "precondition failed":
				code = 412
			case "proxy authentication required":
				code = 407
			case "forbidden":
				code = 403
			case "toomanyrequests", "too many requests":
				code = 429
			}
			if status != 0 && status != code {
				return 0
			}
			status = code
		}
	}
	return status
}

type azExitError struct {
	message    string
	ExitCode   int
	StatusCode int
}

func newAZExit(exitCode, statusCode int) *azExitError {
	message := fmt.Sprintf("exit status %d", exitCode)
	if statusCode == 403 || statusCode == 429 {
		message += fmt.Sprintf(" (HTTP %d)", statusCode)
	}
	return &azExitError{message: message, ExitCode: exitCode, StatusCode: statusCode}
}

func (err *azExitError) Error() string { return err.message }

func (az AZ) invoke(ctx context.Context, org, project, resource string, route, query []string, method, mediaType string, body any) ([]byte, error) {
	args := []string{"devops", "invoke", "--org", org, "--area", "wit", "--resource", resource, "--route-parameters", "project=" + project}
	args = append(args, route...)
	if len(query) > 0 {
		args = append(args, "--query-parameters")
		args = append(args, query...)
	}
	args = append(args, "--http-method", method)
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		dir, err := os.MkdirTemp("", "metronome-ado-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		file := filepath.Join(dir, "request.json")
		if err := os.WriteFile(file, data, 0600); err != nil {
			return nil, err
		}
		args = append(args, "--in-file", file)
	}
	if mediaType != "" {
		args = append(args, "--media-type", mediaType)
	}
	args = append(args, "--api-version", "7.1", "--detect", "false", "--output", "json")
	run := az.Run
	if run == nil {
		run = runAZ
	}
	data, err := run(ctx, args...)
	if err != nil {
		status := "failed"
		var classified *azExitError
		var exit *exec.ExitError
		if errors.As(err, &classified) {
			classified = newAZExit(classified.ExitCode, classified.StatusCode)
		} else if errors.As(err, &exit) {
			classified = newAZExit(exit.ExitCode(), classifyAZInvocationStatus(exit.Stderr[:min(len(exit.Stderr), maxAZStderr)], args))
		}
		if classified != nil {
			status = classified.Error()
		}
		message := fmt.Sprintf("az devops invoke wit/%s %s: %s; check az devops login or AZURE_DEVOPS_EXT_PAT", resource, method, status)
		if classified != nil && ctx.Err() == nil {
			classified.message = message
			return nil, classified
		}
		return nil, errors.New(message)
	}
	return data, nil
}

type workItemTypeInfo struct {
	Name        string
	States      []struct{ Name string }
	Transitions map[string][]struct{ To string }
}

func parseWorkItemType(data []byte) (workItemTypeInfo, error) {
	var info workItemTypeInfo
	if err := json.Unmarshal(data, &info); err != nil || len(info.States) == 0 {
		return info, fmt.Errorf("invalid work item type metadata")
	}
	for _, state := range info.States {
		if state.Name == "" || strings.TrimSpace(state.Name) != state.Name {
			return info, fmt.Errorf("invalid work item type State")
		}
	}
	var seen []string
	for from, transitions := range info.Transitions {
		if strings.TrimSpace(from) != from || transitions == nil || includesFold(seen, from) {
			return info, fmt.Errorf("invalid work item type transitions")
		}
		seen = append(seen, from)
		for _, transition := range transitions {
			if transition.To == "" || strings.TrimSpace(transition.To) != transition.To {
				return info, fmt.Errorf("invalid work item type transition")
			}
		}
	}
	return info, nil
}

func (az AZ) workItemType(ctx context.Context, org, project, itemType string) (workItemTypeInfo, error) {
	data, err := az.invoke(ctx, org, project, "workitemtypes", []string{"type=" + itemType}, nil, "GET", "", nil)
	if err != nil {
		return workItemTypeInfo{}, err
	}
	info, err := parseWorkItemType(data)
	if err == nil && info.Name != "" && !strings.EqualFold(info.Name, itemType) {
		return info, fmt.Errorf("inconsistent work item type response")
	}
	return info, err
}

func (az AZ) Query(ctx context.Context, target Target) ([]int, error) {
	wiql := target.WIQL
	if target.QueryID != "" {
		saved, err := az.savedQueryWIQL(ctx, target)
		if err != nil {
			return nil, err
		}
		wiql = saved
	}
	data, err := az.invoke(ctx, target.Org, target.Project, "wiql", nil, nil, "POST", "", map[string]string{"query": wiql})
	if err != nil {
		return nil, err
	}
	return ParseQuery(data)
}

func (az AZ) savedQueryWIQL(ctx context.Context, target Target) (string, error) {
	data, err := az.invoke(ctx, target.Org, target.Project, "queries", []string{"query=" + target.QueryID}, []string{"$expand=wiql"}, "GET", "", nil)
	if err != nil {
		return "", err
	}
	return ParseSavedQuery(data)
}

func ParseSavedQuery(data []byte) (string, error) {
	var result struct {
		IsFolder bool   `json:"isFolder"`
		WIQL     string `json:"wiql"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", fmt.Errorf("saved query: %w", err)
	}
	if result.IsFolder || strings.TrimSpace(result.WIQL) == "" {
		return "", fmt.Errorf("the saved query has no WIQL; use a saved query, not a folder")
	}
	return result.WIQL, nil
}

func ParseQuery(data []byte) ([]int, error) {
	var result struct {
		QueryResultType string `json:"queryResultType"`
		WorkItems       []struct {
			ID int `json:"id"`
		} `json:"workItems"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("WIQL result: %w", err)
	}
	if result.QueryResultType != "workItem" {
		return nil, fmt.Errorf("the query does not return flat work items; use a flat query")
	}
	if result.WorkItems == nil {
		return nil, fmt.Errorf("WIQL result is missing workItems")
	}
	ids := make([]int, 0, len(result.WorkItems))
	seen := map[int]bool{}
	for _, item := range result.WorkItems {
		if item.ID <= 0 || seen[item.ID] {
			return nil, fmt.Errorf("invalid or duplicate work item ID %d", item.ID)
		}
		seen[item.ID] = true
		ids = append(ids, item.ID)
	}
	return ids, nil
}

type rawWorkItem struct {
	ID     int `json:"id"`
	Rev    int `json:"rev"`
	Fields *struct {
		Project            string                                    `json:"System.TeamProject"`
		Title              string                                    `json:"System.Title"`
		State              string                                    `json:"System.State"`
		WorkItemType       string                                    `json:"System.WorkItemType"`
		AssignedTo         *struct{ UniqueName, DisplayName string } `json:"System.AssignedTo"`
		Description        string                                    `json:"System.Description"`
		AcceptanceCriteria string                                    `json:"Microsoft.VSTS.Common.AcceptanceCriteria"`
		Priority           *float64                                  `json:"Microsoft.VSTS.Common.BacklogPriority"`
		StackRank          *float64                                  `json:"Microsoft.VSTS.Common.StackRank"`
		Tags               string                                    `json:"System.Tags"`
	} `json:"fields"`
	Relations []struct {
		Rel, URL   string
		Attributes struct{ Name, Comment string }
	} `json:"relations"`
}

func ParseWorkItems(data []byte) ([]WorkItem, error) {
	var result struct {
		Count *int          `json:"count"`
		Value []rawWorkItem `json:"value"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("work item batch: %w", err)
	}
	if result.Count == nil || result.Value == nil || *result.Count != len(result.Value) {
		return nil, fmt.Errorf("work item batch count or value missing or inconsistent")
	}
	items := make([]WorkItem, 0, len(result.Value))
	for _, raw := range result.Value {
		item, err := raw.workItem()
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

func (raw rawWorkItem) workItem() (WorkItem, error) {
	fields := raw.Fields
	if raw.ID <= 0 || fields == nil || strings.TrimSpace(fields.State) == "" {
		return WorkItem{}, fmt.Errorf("AB#%d has missing fields or state, or invalid ID", raw.ID)
	}
	item := WorkItem{ID: raw.ID, Title: fields.Title, State: strings.TrimSpace(fields.State), Description: fields.Description, AcceptanceCriteria: fields.AcceptanceCriteria, Rank: fields.Priority}
	item.Rev, item.Project = raw.Rev, fields.Project
	item.Type = strings.TrimSpace(fields.WorkItemType)
	if item.Rank == nil {
		item.Rank = fields.StackRank
	}
	if fields.AssignedTo != nil {
		item.AssignedTo = strings.TrimSpace(fields.AssignedTo.UniqueName)
		if item.AssignedTo == "" {
			item.AssignedTo = strings.TrimSpace(fields.AssignedTo.DisplayName)
		}
		if item.AssignedTo == "" {
			return WorkItem{}, fmt.Errorf("AB#%d has an assigned identity without a name", raw.ID)
		}
	}
	for _, tag := range strings.Split(fields.Tags, ";") {
		if tag = strings.TrimSpace(tag); tag != "" {
			item.Tags = append(item.Tags, tag)
		}
	}
	for index, rel := range raw.Relations {
		item.Relations = append(item.Relations, Relation{Index: index, Rel: rel.Rel, URL: rel.URL, Attributes: rel.Attributes})
		if rel.Rel == "Hyperlink" {
			item.Links = append(item.Links, rel.URL)
			item.Hyperlinks = append(item.Hyperlinks, Hyperlink{URL: rel.URL, Comment: rel.Attributes.Comment})
		}
		if rel.Rel == "ArtifactLink" && (rel.Attributes.Name == "GitHub Pull Request" || rel.Attributes.Name == "Pull Request") {
			item.LinkedPRs++
		}
		if rel.Rel != "System.LinkTypes.Dependency-Reverse" && rel.Rel != "System.LinkTypes.Hierarchy-Reverse" && rel.Rel != "System.LinkTypes.Hierarchy-Forward" {
			continue
		}
		parsed, err := url.Parse(rel.URL)
		if err != nil {
			return WorkItem{}, fmt.Errorf("AB#%d: invalid work item relation URL", raw.ID)
		}
		id, err := strconv.Atoi(path.Base(parsed.Path))
		if err != nil || id <= 0 {
			return WorkItem{}, fmt.Errorf("AB#%d: invalid work item relation URL", raw.ID)
		}
		switch rel.Rel {
		case "System.LinkTypes.Hierarchy-Reverse":
			item.Parent = id
		case "System.LinkTypes.Hierarchy-Forward":
			item.Children = append(item.Children, id)
		default:
			item.Predecessors = append(item.Predecessors, id)
		}
	}
	return item, nil
}

func (az AZ) WorkItems(ctx context.Context, org, project string, ids []int) ([]WorkItem, error) {
	items := make([]WorkItem, 0, len(ids))
	for start := 0; start < len(ids); start += 200 {
		batch := ids[start:min(start+200, len(ids))]
		body := map[string]any{"ids": batch, "$expand": "relations", "errorPolicy": "fail"}
		data, err := az.invoke(ctx, org, project, "workitemsbatch", nil, nil, "POST", "", body)
		if err != nil {
			return nil, err
		}
		found, err := ParseWorkItems(data)
		if err != nil {
			return nil, err
		}
		byID := map[int]WorkItem{}
		for _, item := range found {
			if _, exists := byID[item.ID]; exists {
				return nil, fmt.Errorf("duplicate work item AB#%d", item.ID)
			}
			byID[item.ID] = item
		}
		for _, id := range batch {
			item, ok := byID[id]
			if !ok {
				return nil, fmt.Errorf("work item batch missing AB#%d", id)
			}
			items = append(items, item)
			delete(byID, id)
		}
		if len(byID) != 0 {
			return nil, fmt.Errorf("work item batch returned unexpected IDs")
		}
	}
	return items, nil
}
