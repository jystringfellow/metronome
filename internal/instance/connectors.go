package instance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

type Connector struct {
	Name            string            `json:"name"`
	Kind            string            `json:"kind"`
	Actor           string            `json:"actor,omitempty"`
	Instance        string            `json:"instance,omitempty"`
	Assignee        string            `json:"assignee,omitempty"`
	Org             string            `json:"org,omitempty"`
	Process         string            `json:"process,omitempty"`
	GitHubOwner     string            `json:"github_owner,omitempty"`
	Repos           []string          `json:"repos,omitempty"`
	Projects        []string          `json:"projects,omitempty"`
	WIQL            map[string]string `json:"wiql,omitempty"`
	AllowedPrefixes []string          `json:"allowed_prefixes,omitempty"`
	TokenEnvs       []string          `json:"token_envs,omitempty"`
}

func (c *Connector) UnmarshalJSON(data []byte) error {
	type profile Connector
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode((*profile)(c)); err != nil {
		return err
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	allowed := []string{"name", "kind", "actor"}
	switch c.Kind {
	case "github":
		allowed = append(allowed, "instance", "assignee", "github_owner", "repos", "projects")
	case "ado":
		allowed = append(allowed, "instance", "assignee", "org", "projects", "process", "wiql")
	case "http":
		allowed = append(allowed, "allowed_prefixes", "token_envs")
	}
	for field := range fields {
		if !slices.Contains(allowed, strings.ToLower(field)) {
			return fmt.Errorf("field %q is not allowed on a %s connector", field, c.Kind)
		}
	}
	return nil
}

type ResolvedSource struct {
	Intake        RegisteredCommand
	Publish       []string
	PublishRepo   string
	Target        string
	PublishTarget string
	Provider      string
}

var (
	tokenEnv  = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	queryGUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func ValidHTTPTokenEnv(name string) bool {
	return tokenEnv.MatchString(name) && !strings.HasPrefix(name, "METRONOME_") &&
		!slices.Contains([]string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}, name)
}

func parseHTTP(raw string, prefix bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery || strings.Contains(raw, "#") ||
		(prefix && (u.RawQuery != "" || !strings.HasSuffix(u.Path, "/"))) {
		return nil, fmt.Errorf("invalid HTTP URL")
	}
	host := strings.ToLower(u.Hostname())
	ip, _ := netip.ParseAddr(host)
	if u.Scheme != "https" && !(u.Scheme == "http" && (host == "localhost" || ip.IsLoopback())) {
		return nil, fmt.Errorf("HTTP URLs require HTTPS except on loopback")
	}
	escaped := strings.ToLower(u.EscapedPath())
	if strings.Contains(escaped, "%2f") || strings.Contains(escaped, "%25") || strings.Contains(u.Path, "//") ||
		strings.ContainsAny(u.Path, "\\?#;") || !utf8.ValidString(u.Path) || strings.ContainsFunc(u.Path, unicode.IsControl) {
		return nil, fmt.Errorf("invalid HTTP URL path")
	}
	if u.Path == "" {
		u.Path = "/"
	}
	u.RawPath = ""
	for _, segment := range strings.Split(u.Path, "/") {
		if segment == "." || segment == ".." {
			return nil, fmt.Errorf("invalid HTTP URL path")
		}
	}
	return u, nil
}

func AllowedHTTPURL(raw string, prefixes []string) (*url.URL, error) {
	u, err := parseHTTP(raw, false)
	if err != nil {
		return nil, err
	}
	allowed := false
	for _, rawPrefix := range prefixes {
		prefix, err := parseHTTP(rawPrefix, true)
		if err != nil {
			return nil, err
		}
		if u.Scheme == prefix.Scheme && strings.EqualFold(u.Host, prefix.Host) && strings.HasPrefix(u.Path, prefix.Path) {
			allowed = true
		}
	}
	if !allowed {
		return nil, fmt.Errorf("HTTP URL is outside the allowed prefixes")
	}
	return u, nil
}

func (p *LoopRegistry) connectorValue(value string) bool {
	return len(value) <= 256 && utf8.ValidString(value) && !strings.ContainsFunc(value, unicode.IsControl) &&
		!strings.HasPrefix(strings.TrimSpace(value), "-") && p.safe(value)
}

func (p *LoopRegistry) validateConnector(c *Connector, app bool) error {
	if c.Actor != "" && !flow.ValidActor(c.Actor) {
		return fmt.Errorf("invalid actor")
	}
	for _, value := range []string{c.Assignee, c.Org, c.GitHubOwner} {
		if !p.connectorValue(value) || strings.TrimSpace(value) != value {
			return fmt.Errorf("invalid operator-bound field")
		}
	}
	if c.Kind != "http" && !github.InstanceName.MatchString(c.Instance) {
		return fmt.Errorf("invalid claim instance")
	}
	if c.Kind != "http" && (c.AllowedPrefixes != nil || c.TokenEnvs != nil) {
		return fmt.Errorf("HTTP policy requires an HTTP connector")
	}
	switch c.Kind {
	case "github":
		if c.Org != "" || c.Process != "" || c.WIQL != nil || len(c.Repos) == 0 ||
			(c.GitHubOwner != "" && !githubapp.ValidOwner(c.GitHubOwner)) || (app && len(c.Projects) > 0 && c.Assignee == "") {
			return fmt.Errorf("invalid GitHub profile (GitHub App publishing requires assignee)")
		}
		for _, repo := range c.Repos {
			if !github.ValidRepo(repo) || !p.connectorValue(repo) {
				return fmt.Errorf("invalid GitHub repository")
			}
		}
		for _, project := range c.Projects {
			ref, err := github.ParseProject(project)
			if err != nil || !githubapp.ValidOwner(ref.Owner) || !p.connectorValue(project) {
				return fmt.Errorf("invalid GitHub project")
			}
		}
	case "ado":
		org, err := url.Parse(c.Org)
		if err != nil || (org.Scheme != "http" && org.Scheme != "https") || org.Hostname() == "" || org.User != nil || org.ForceQuery || org.RawQuery != "" || strings.Contains(c.Org, "#") ||
			c.Repos != nil || c.GitHubOwner != "" || c.Assignee == "" || len(c.Projects) == 0 {
			return fmt.Errorf("invalid Azure DevOps profile")
		}
		c.Org = strings.TrimRight(org.String(), "/")
		if c.Process == "" {
			c.Process = "scrum"
		}
		if _, ok := ado.ProcessMapping(c.Process); !ok {
			return fmt.Errorf("invalid Azure DevOps process")
		}
		for _, project := range c.Projects {
			if project == "" || strings.TrimSpace(project) != project || !p.connectorValue(project) {
				return fmt.Errorf("invalid Azure DevOps project")
			}
		}
		for name, path := range c.WIQL {
			base := filepath.Base(path)
			if !paramName.MatchString(name) || !filepath.IsAbs(path) || base == ".env" || strings.HasSuffix(base, ".pem") {
				return fmt.Errorf("invalid WIQL entry")
			}
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				return fmt.Errorf("WIQL entry must reference a readable nonempty file")
			}
			data, err := os.ReadFile(path)
			if err != nil || strings.TrimSpace(string(data)) == "" {
				return fmt.Errorf("WIQL entry must reference a readable nonempty file")
			}
		}
	case "http":
		if c.Instance != "" || c.Assignee != "" || c.Org != "" || c.Process != "" || c.GitHubOwner != "" || c.Repos != nil || c.Projects != nil || c.WIQL != nil || len(c.AllowedPrefixes) == 0 {
			return fmt.Errorf("invalid intake-only HTTP profile")
		}
		for _, prefix := range c.AllowedPrefixes {
			if _, err := parseHTTP(prefix, true); err != nil || !p.connectorValue(prefix) {
				return fmt.Errorf("invalid HTTP prefix")
			}
		}
		for _, name := range c.TokenEnvs {
			if !ValidHTTPTokenEnv(name) || !p.connectorValue(name) {
				return fmt.Errorf("invalid HTTP token environment name")
			}
		}
	default:
		return fmt.Errorf("connector kind must be github, ado or http")
	}
	return nil
}

func (p *LoopRegistry) connectorSource(c Connector, params map[string]string) (ResolvedSource, error) {
	var allowed []string
	switch c.Kind {
	case "github":
		allowed = []string{"repo", "label", "project", "rank_field", "status_field", "owner"}
	case "ado":
		allowed = []string{"project", "query", "wiql", "ready_states", "owner", "take_assigned"}
	case "http":
		allowed = []string{"url", "token_env"}
	}
	for name, value := range params {
		if !slices.Contains(allowed, name) {
			return ResolvedSource{}, fmt.Errorf("connector has an undeclared parameter")
		}
		if strings.TrimSpace(value) == "" || !p.connectorValue(value) {
			return ResolvedSource{}, fmt.Errorf("connector has an invalid parameter %s", name)
		}
	}
	resolved := ResolvedSource{Provider: c.Kind, Intake: RegisteredCommand{Name: c.Name, Kind: "intake", Actor: c.Actor, GitHubOwner: c.GitHubOwner}}
	project := params["project"]
	var intake []string
	switch c.Kind {
	case "github":
		repo := params["repo"]
		if !slices.Contains(c.Repos, repo) || (project != "" && !slices.Contains(c.Projects, project)) {
			return ResolvedSource{}, fmt.Errorf("repository or project is not allowed")
		}
		label := params["label"]
		if label == "" {
			label = "metronome"
		}
		if strings.Contains(label, ",") || (project == "" && (params["rank_field"] != "" || params["status_field"] != "")) {
			return ResolvedSource{}, fmt.Errorf("use one label and supply a project for field settings")
		}
		intake = []string{"github", "issues", "--repo=" + repo, "--label=" + label, "--instance=" + c.Instance}
		intake = optionalFlag(intake, "assignee", c.Assignee)
		resolved.Target = "github " + strings.ToLower(repo) + " instance=" + c.Instance
		if project != "" {
			ref, _ := github.ParseProject(project)
			resolved.PublishTarget = resolved.Target + fmt.Sprintf(" project=%s/%d", strings.ToLower(ref.Owner), ref.Number)
			intake = append(intake, "--project="+project)
			intake = optionalFlag(intake, "rank-field", params["rank_field"])
			resolved.Publish = []string{"github", "publish", "--project=" + project, "--instance=" + c.Instance}
			resolved.Publish = optionalFlag(resolved.Publish, "status-field", params["status_field"])
			resolved.Publish = optionalFlag(resolved.Publish, "assignee", c.Assignee)
			resolved.PublishRepo = repo
		}
	case "ado":
		query, wiql := params["query"], params["wiql"]
		if !slices.Contains(c.Projects, project) || (query == "") == (wiql == "") ||
			(query != "" && !queryGUID.MatchString(query)) || (wiql != "" && c.WIQL[wiql] == "") {
			return ResolvedSource{}, fmt.Errorf("use an allowed project and exactly one query GUID or registered WIQL name")
		}
		for _, state := range strings.Split(params["ready_states"], ",") {
			if params["ready_states"] != "" && strings.TrimSpace(state) == "" {
				return ResolvedSource{}, fmt.Errorf("ready_states cannot contain empty entries")
			}
		}
		if list := params["take_assigned"]; list != "" {
			for _, person := range strings.Split(list, ",") {
				if strings.TrimSpace(person) == "" {
					return ResolvedSource{}, fmt.Errorf("take_assigned cannot contain empty entries")
				}
			}
		}
		args := []string{"--org=" + c.Org, "--project=" + project, "--instance=" + c.Instance}
		intake = append([]string{"ado", "items"}, args...)
		intake = append(intake, "--assignee="+c.Assignee)
		intake = optionalFlag(intake, "query", query)
		intake = optionalFlag(intake, "wiql", c.WIQL[wiql])
		intake = optionalFlag(intake, "ready-states", params["ready_states"])
		intake = optionalFlag(intake, "take-assigned", params["take_assigned"])
		resolved.Publish = append([]string{"ado", "publish"}, args...)
		resolved.Publish = append(resolved.Publish, "--assignee="+c.Assignee, "--process="+c.Process)
		resolved.Publish = optionalFlag(resolved.Publish, "take-assigned", params["take_assigned"])
		resolved.Target = fmt.Sprintf("ado %s %s instance=%s", c.Org, project, c.Instance)
		resolved.PublishTarget = resolved.Target
	case "http":
		if _, err := AllowedHTTPURL(params["url"], c.AllowedPrefixes); err != nil {
			return ResolvedSource{}, err
		}
		if name := params["token_env"]; name != "" && !slices.Contains(c.TokenEnvs, name) {
			return ResolvedSource{}, fmt.Errorf("HTTP token environment name is not allowed")
		}
		intake = []string{"http", "items", "--url=" + params["url"]}
		intake = optionalFlag(intake, "token-env", params["token_env"])
		for _, prefix := range c.AllowedPrefixes {
			intake = append(intake, "--allow-prefix="+prefix)
		}
	}
	resolved.Intake.Command = optionalFlag(intake, "owner", params["owner"])
	return resolved, nil
}

func optionalFlag(args []string, flag, value string) []string {
	if value != "" {
		return append(args, "--"+flag+"="+value)
	}
	return args
}

func (p *LoopRegistry) ResolveSource(ws, name, command string, params map[string]string) (ResolvedSource, error) {
	if err := p.ValidateLoop(ws, name, "intake", command, params); err != nil {
		return ResolvedSource{}, err
	}
	if connector, ok := p.connectors[command]; ok {
		return p.connectorSource(connector, params)
	}
	return ResolvedSource{Intake: p.commands[command].RegisteredCommand}, nil
}

func (p *LoopRegistry) SourceTarget(ws, name, command string, params map[string]string) (string, string, error) {
	resolved, err := p.ResolveSource(ws, name, command, params)
	return resolved.Target, resolved.PublishTarget, err
}
