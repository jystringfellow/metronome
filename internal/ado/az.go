package ado

import (
	"bytes"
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
	"time"
	"unicode"

	"github.com/jystringfellow/metronome/internal/processenv"
)

// The az versions the connector's az invocations are tested against. This is the one place they are pinned;
// tests and the CI job that runs against a real az read them from here.
const (
	AzureCLIVersion             = "2.93.0"
	AzureDevOpsExtensionVersion = "1.0.12"
)

type AZ struct {
	artifactTimeout time.Duration
	// Run replaces the az subprocess. An *exec.ExitError's Stderr is classified, bounded, into an HTTP status
	// like runAZ's; the error text is never returned.
	Run func(ctx context.Context, args ...string) ([]byte, error)
}

type Target struct {
	ArtifactRepos               []string
	ArtifactPolicyInvalid       bool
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
	ArtifactPRs                                               *ArtifactResolution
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
			status, kind := classifyAZFailure(stderr.data)
			return nil, newAZFailureDetail(exit.ExitCode(), status, kind, stderr.data)
		}
		if errors.Is(err, exec.ErrNotFound) && ctx.Err() == nil {
			return nil, newAZFailure(-1, 0, azUnavailable)
		}
		return nil, errors.New("az failed to start or was canceled")
	}
	return out, nil
}

const maxAZStderr = 64 * 1024

type azStderr struct{ data []byte }

// Write keeps the most recent maxAZStderr bytes: with --debug az logs the whole work item location
// listing before the request, so the HTTP status line and the final error sit at the end.
func (b *azStderr) Write(p []byte) (int, error) {
	n := len(p)
	b.data = append(b.data, p...)
	if len(b.data) > maxAZStderr {
		b.data = append([]byte(nil), b.data[len(b.data)-maxAZStderr:]...)
	}
	return n, nil
}

var azHTTPStatus = regexp.MustCompile(`(?i)\b(?:http(?:/[0-9.]+)?(?: (?:error|status(?: code)?))?|status(?: code)?|response code)[:= '"]+([45][0-9]{2}|bad request|unauthorized|forbidden|not found|proxy authentication required|conflict|precondition failed|preconditionfailed|toomanyrequests|too many requests)\b|\b([45][0-9]{2})\s*\((?:bad request|unauthorized|forbidden|not found|proxy authentication required|conflict|precondition failed|preconditionfailed|too many requests|internal server error|service unavailable)\)|\(([45][0-9]{2})\)\s*(?:bad request|unauthorized|forbidden|not found|conflict|precondition failed|preconditionfailed|too many requests)\b`)

// azStatusLine matches the lines az --debug logs for an HTTP response: urllib3's request line with its
// status, and the "Response status:" line msrest and az's own HTTP logging write. Logged request and
// response bodies go on lines of their own, so they never start with either shape.
var azStatusLine = regexp.MustCompile(`(?im)^DEBUG: (?:urllib3\.connectionpool\s*:\s*\S+ "[A-Z]+ [^"]* HTTP/[0-9.]+" ([1-5][0-9]{2})(?:\s|$)|[A-Za-z0-9_.]+\s*:\s*Response status:\s*([1-5][0-9]{2}|bad request|unauthorized|forbidden|not found|proxy authentication required|conflict|precondition failed|preconditionfailed|toomanyrequests|too many requests)\s*$)`)

var azDebugLog = regexp.MustCompile(`(?m)^DEBUG: `)

func azStatusCode(group string) int {
	code, _ := strconv.Atoi(group)
	switch strings.ToLower(group) {
	case "bad request":
		code = 400
	case "unauthorized":
		code = 401
	case "forbidden":
		code = 403
	case "conflict":
		code = 409
	case "precondition failed", "preconditionfailed":
		code = 412
	case "not found":
		code = 404
	case "proxy authentication required":
		code = 407
	case "toomanyrequests", "too many requests":
		code = 429
	}
	return code
}

// classifyAZStatus reads the HTTP status from az's stderr. In a --debug log, which also carries request and
// response bodies, only the logged status lines count, falling back to az's final ERROR line.
func classifyAZStatus(data []byte) int {
	if !azDebugLog.Match(data) {
		return classifyAZText(data)
	}
	status := 0
	for _, groups := range azStatusLine.FindAllSubmatch(data, -1) {
		group := groups[1]
		if len(group) == 0 {
			group = groups[2]
		}
		code := azStatusCode(string(group))
		if code < 400 {
			continue
		}
		if status != 0 && status != code {
			return 0
		}
		status = code
	}
	if status != 0 {
		return status
	}
	if i := bytes.LastIndex(data, []byte("\nERROR:")); i >= 0 {
		data = data[i+1:]
	} else if !bytes.HasPrefix(data, []byte("ERROR:")) {
		return 0
	}
	line, _, _ := bytes.Cut(data, []byte("\n"))
	return classifyAZText(line)
}

func classifyAZText(data []byte) int {
	status := 0
	for _, indexes := range azHTTPStatus.FindAllSubmatchIndex(data, -1) {
		if strings.HasSuffix(strings.ToLower(string(data[:indexes[0]])), "exit ") {
			continue
		}
		for i := 2; i < len(indexes); i += 2 {
			if indexes[i] < 0 {
				continue
			}
			group := data[indexes[i]:indexes[i+1]]
			if len(group) == 0 {
				continue
			}
			code := azStatusCode(string(group))
			if status != 0 && status != code {
				return 0
			}
			status = code
		}
	}
	return status
}

const (
	azLoginRequired = "az_login_required"
	azNetwork       = "az_network"
	azUnavailable   = "az_unavailable"
)

var azLoginFailure = regexp.MustCompile(`(?i)you need to run the login command|please run '?az login|\bTF400813:|subscription of '[^']*' doesn't exist`)
var azNetworkFailure = regexp.MustCompile(`(?i)NameResolutionError|Failed to establish a new connection|Network is unreachable|Connection refused|Connection aborted|Connection reset by peer|Max retries exceeded with url`)

func classifyAZFailure(data []byte) (int, string) {
	if status := classifyAZStatus(data); status != 0 {
		return status, ""
	}
	data = azFinalError(data)
	if azLoginFailure.Match(data) {
		return 0, azLoginRequired
	}
	if azNetworkFailure.Match(data) {
		return 0, azNetwork
	}
	return 0, ""
}

// azFinalError narrows a --debug log to what az reported as its error. The debug log also carries
// tracebacks of exceptions az handled itself (for example the failed az login probe made before the PAT
// is used), which must not be read as the reason the command failed.
func azFinalError(data []byte) []byte {
	if !bytes.Contains(data, []byte("DEBUG: cli.")) {
		return data
	}
	if i := bytes.LastIndex(data, []byte("\nERROR:")); i >= 0 {
		return data[i+1:]
	}
	return nil
}

type azExitError struct {
	message    string
	ExitCode   int
	StatusCode int
	Kind       string
	// Detail is az's own error line when it failed without an HTTP status.
	Detail string
}

var azErrorLine = regexp.MustCompile(`^(?:ERROR:\s*.+|[A-Za-z_][A-Za-z0-9_.]*(?:Error|Exception):.*)$`)

// azDetailSecrets redact credentials az's error line can echo: URL userinfo, authorization schemes,
// credential-named parameters and long token-like runs (ADO PATs are 52+ characters).
var azDetailSecrets = []struct {
	pattern *regexp.Regexp
	replace string
}{
	{regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://)[^/\s@]+@`), "${1}***@"},
	{regexp.MustCompile(`(?i)\b(authorization\s*[:=]\s*(?:(?:basic|bearer)\s+)?|(?:basic|bearer)\s+)\S+`), "${1}***"},
	{regexp.MustCompile(`(?i)\b(pat|token|password|passwd|pwd|secret|sig|access_token)(\s*[:=]\s*)[^\s&'"]+`), "${1}${2}***"},
}

var azTokenRun = regexp.MustCompile(`[A-Za-z0-9]{32,}`)

func azErrorDetail(data []byte) string {
	// az reports its error as a run of ERROR lines, each possibly followed by a traceback; tracebacks
	// logged before the first one are exceptions az handled itself, such as the failed az login probe.
	if bytes.Contains(data, []byte("DEBUG: cli.")) && !bytes.HasPrefix(data, []byte("ERROR:")) {
		i := bytes.Index(data, []byte("\nERROR:"))
		if i < 0 {
			return ""
		}
		data = data[i+1:]
	}
	var detail, last string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !azErrorLine.MatchString(line) {
			continue
		}
		if strings.HasPrefix(line, "ERROR:") {
			if detail == "" {
				detail = line
			}
			continue
		}
		last = line
	}
	// az prints a generic line before a Python traceback; the exception that ends it says what failed.
	if last != "" && (detail == "" || strings.Contains(detail, "unexpected error")) {
		detail = last
	}
	if pat := os.Getenv("AZURE_DEVOPS_EXT_PAT"); pat != "" {
		detail = strings.ReplaceAll(detail, pat, "***")
	}
	for _, secret := range azDetailSecrets {
		detail = secret.pattern.ReplaceAllString(detail, secret.replace)
	}
	detail = azTokenRun.ReplaceAllStringFunc(detail, func(run string) string {
		if strings.ContainsAny(run, "0123456789") && strings.IndexFunc(run, unicode.IsLetter) >= 0 {
			return "***"
		}
		return run
	})
	detail = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, detail)
	if len(detail) > 300 {
		detail = strings.ToValidUTF8(detail[:300], "") + "..."
	}
	return detail
}

func newAZExit(exitCode, statusCode int) *azExitError {
	message := fmt.Sprintf("exit status %d", exitCode)
	if statusCode != 0 {
		message += fmt.Sprintf(" (HTTP %d)", statusCode)
	}
	return &azExitError{message: message, ExitCode: exitCode, StatusCode: statusCode}
}

func newAZFailure(exitCode, statusCode int, kind string) *azExitError {
	if statusCode != 0 || kind == "" {
		return newAZExit(exitCode, statusCode)
	}
	message := fmt.Sprintf("exit status %d (%s)", exitCode, kind)
	if kind == azUnavailable {
		message = "az not found (" + kind + ")"
	}
	return &azExitError{message: message, ExitCode: exitCode, Kind: kind}
}

func newAZFailureDetail(exitCode, statusCode int, kind string, stderr []byte) *azExitError {
	failure := newAZFailure(exitCode, statusCode, kind)
	if statusCode == 0 && kind == "" {
		failure.Detail = azErrorDetail(stderr)
	}
	return failure
}

func (err *azExitError) Error() string { return err.message }

// workItemRoute selects the work item location. az resolves the resource name "workitems" to the create
// location, whose route needs {type}, so the id is routed through a type segment that collapses to the id.
func workItemRoute(id int) []string {
	return []string{"id=" + strconv.Itoa(id), "type=/../" + strconv.Itoa(id)}
}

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
	// --debug is what makes az log the HTTP status line; without it an HTTP failure and a failure before
	// any request both end in a bare "ERROR: <message>". classifyAZFailure reads the status from that log.
	args = append(args, "--api-version", "7.1", "--detect", "false", "--output", "json", "--debug")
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
			detail := classified.Detail
			classified = newAZFailure(classified.ExitCode, classified.StatusCode, classified.Kind)
			classified.Detail = detail
		} else if errors.As(err, &exit) {
			status, kind := classifyAZFailure(exit.Stderr[:min(len(exit.Stderr), maxAZStderr)])
			classified = newAZFailure(exit.ExitCode(), status, kind)
		} else if errors.Is(err, exec.ErrNotFound) {
			classified = newAZFailure(-1, 0, azUnavailable)
		}
		if classified != nil {
			status = classified.Error()
			if classified.Detail != "" {
				status += ": " + classified.Detail
			}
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
		id, ok := relationTargetID(rel.URL)
		if !ok {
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

func relationTargetID(value string) (int, bool) {
	parsed, err := url.Parse(value)
	if err != nil {
		return 0, false
	}
	id, err := strconv.Atoi(path.Base(parsed.Path))
	return id, err == nil && id > 0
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
