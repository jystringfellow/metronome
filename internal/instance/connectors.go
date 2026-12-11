package instance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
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
	"github.com/jystringfellow/metronome/internal/notion"
	"github.com/jystringfellow/metronome/internal/processenv"
	"github.com/jystringfellow/metronome/internal/validation"
)

type Connector struct {
	SliceTypes      []string          `json:"slice_types,omitempty"`
	Name            string            `json:"name"`
	Kind            string            `json:"kind"`
	Actor           string            `json:"actor,omitempty"`
	Instance        string            `json:"instance,omitempty"`
	Assignee        string            `json:"assignee,omitempty"`
	ClaimLogin      string            `json:"claim_login,omitempty"`
	Org             string            `json:"org,omitempty"`
	Process         string            `json:"process,omitempty"`
	GitHubOwner     string            `json:"github_owner,omitempty"`
	Repos           []string          `json:"repos,omitempty"`
	Projects        []string          `json:"projects,omitempty"`
	WIQL            map[string]string `json:"wiql,omitempty"`
	AllowedPrefixes []string          `json:"allowed_prefixes,omitempty"`
	TokenEnvs       []string          `json:"token_envs,omitempty"`
	Databases       []string          `json:"databases,omitempty"`
	TokenEnv        string            `json:"token_env,omitempty"`
	Publish         bool              `json:"publish,omitempty"`
	StatusMap       map[string]string `json:"status_map,omitzero"`
	StateMap        StateMap          `json:"state_map,omitzero"`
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
		allowed = append(allowed, "instance", "assignee", "github_owner", "repos", "projects", "publish", "claim_login")
	case "ado":
		allowed = append(allowed, "instance", "assignee", "org", "projects", "process", "wiql", "state_map", "slice_types")
	case "http":
		allowed = append(allowed, "allowed_prefixes", "token_envs")
	case "notion":
		allowed = append(allowed, "databases", "token_env", "publish", "status_map")
	}
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		value := fields[field]
		key := strings.ToLower(field)
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("field %q is not allowed on a %s connector", field, c.Kind)
		}
		if key == "status_map" && !bytes.HasPrefix(bytes.TrimSpace(value), []byte("{")) {
			return fmt.Errorf("status_map must be a JSON object")
		}
	}
	if !c.StateMap.IsZero() {
		seen := false
		return readObject(data, func(field string, _ json.RawMessage) error {
			if strings.EqualFold(field, "state_map") {
				if seen {
					return fmt.Errorf("duplicate state_map field")
				}
				seen = true
			}
			return nil
		})
	}
	return nil
}

type ResolvedSource struct {
	Intake         RegisteredCommand
	Publish        []string
	PublishRepo    string
	Target         string
	PublishTarget  string
	Provider       string
	TokenEnv       string
	StateMap       map[string]string
	TypeStateMaps  map[string]map[string]string
	SliceLifecycle bool
}

var (
	tokenEnv  = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	queryGUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func ValidHTTPTokenEnv(name string) bool {
	return tokenEnv.MatchString(name) && !strings.HasPrefix(name, "METRONOME_") &&
		!slices.Contains([]string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}, name)
}

func ReservedProcessEnv(name string) bool {
	if slices.Contains([]string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "PWD", "OLDPWD", "TMPDIR",
		"TERM", "LANG", "LANGUAGE", "TZ", "TMP", "TEMP", "ENV", "BASH_ENV", "CDPATH", "SHELLOPTS", "BASHOPTS",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE"}, name) ||
		strings.HasSuffix(name, "_PROXY") {
		return true
	}
	for _, prefix := range []string{"METRONOME_", "LC_", "XDG_", "GIT_", "GH_", "GITHUB_", "SSL_CERT_", "GO", "LD_", "DYLD_", "SSH_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func configuredTokenEnv(name string) bool {
	return len(name) <= 256 && ValidHTTPTokenEnv(name) && !ReservedProcessEnv(name)
}

func ValidDBEnv(name string) bool {
	if name == "" || strings.ContainsAny(name, "=\x00") {
		return false
	}
	name = strings.ToUpper(name)
	if !strings.HasPrefix(name, "METRONOME_") {
		return !ReservedProcessEnv(name)
	}
	for _, prefix := range []string{"METRONOME_GITHUB_APP_", "METRONOME_GITHUB_TOKEN_", "METRONOME_PARAM_"} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	switch name {
	case "METRONOME_SKILL_DIR", "METRONOME_SKILL_KIND", "METRONOME_SKILL_REF", "METRONOME_SKILL_ARCHIVE", "METRONOME_SKILL_QUERY", "METRONOME_PUBLISH_ROUND", "METRONOME_PUBLISHER_ADOPTED_AWAY", "METRONOME_PUBLISHER_CONFIG", "METRONOME_BOARD_URL", "METRONOME_BOARD_SESSION_KEY", "METRONOME_BOARD_SESSION_KEY_FILE", "METRONOME_ACTOR", "METRONOME_BRANCH_FILE", "METRONOME_BRIEF", "METRONOME_CONTEXT",
		"METRONOME_CREDENTIALS", "METRONOME_GITHUB_API_URL", "METRONOME_GITHUB_TOKEN", "METRONOME_INTAKE_PROVIDER", "METRONOME_ITEMS",
		"METRONOME_ITEM_ID", "METRONOME_NOTIFY_PHASE", "METRONOME_NOTICE_STATE", "METRONOME_PLAN_FILE", "METRONOME_PUBLISHER",
		"METRONOME_PUBLISHER_REPO", "METRONOME_PUBLISHER_STATE", "METRONOME_RELEASE_FILE", "METRONOME_REPLIES_FILE",
		"METRONOME_REPOS", "METRONOME_RUNNER", "METRONOME_RUN_AS", "METRONOME_RUN_ID", "METRONOME_RUN_TOKEN",
		"METRONOME_SECRET_HANDOFF", processenv.SlackBotToken, processenv.SlackAppToken, "METRONOME_SLICE_ID", "METRONOME_STAGE", "METRONOME_STYLE_NONCE",
		"METRONOME_SUMMARY_FILE", "METRONOME_TASK", "METRONOME_TEAM_NOTICES", "METRONOME_TOKEN", "METRONOME_URL",
		"METRONOME_WAITS", "METRONOME_WORKSTREAM":
		return false
	}
	return true
}

func TokenEnvNames(data []byte) []string {
	var wire struct {
		SkillSources []struct {
			TokenEnv string `json:"token_env"`
		} `json:"skill_sources"`
		Connectors []struct {
			Kind      string   `json:"kind"`
			TokenEnv  string   `json:"token_env"`
			TokenEnvs []string `json:"token_envs"`
		} `json:"connectors"`
	}
	if json.Unmarshal(data, &wire) != nil {
		return nil
	}
	names := map[string]struct{}{}
	for _, s := range wire.SkillSources {
		if configuredTokenEnv(s.TokenEnv) {
			names[s.TokenEnv] = struct{}{}
		}
	}
	for _, profile := range wire.Connectors {
		var candidates []string
		switch profile.Kind {
		case "http":
			candidates = profile.TokenEnvs
		case "notion":
			candidates = []string{profile.TokenEnv}
		}
		for _, name := range candidates {
			if configuredTokenEnv(name) {
				names[name] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(names))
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

func (p *LoopRegistry) checkConnector(c *Connector, status AppStatus, issues *validation.Issues) {
	if !issues.All && c.Actor != "" && !flow.ValidActor(c.Actor) {
		if issues.Add("actor", fmt.Errorf("invalid actor")) {
			return
		}
	}
	for _, field := range []struct{ name, value string }{{"claim_login", c.ClaimLogin}, {"assignee", c.Assignee}, {"org", c.Org}, {"github_owner", c.GitHubOwner}} {
		if !p.connectorValue(field.value) || strings.TrimSpace(field.value) != field.value {
			if issues.Add(field.name, fmt.Errorf("invalid operator-bound field")) {
				return
			}
		}
	}
	if (c.Kind == "github" || c.Kind == "ado") && !github.InstanceName.MatchString(c.Instance) {
		if issues.Add("instance", fmt.Errorf("invalid claim instance")) {
			return
		}
	}
	if c.Kind != "http" && (c.AllowedPrefixes != nil || c.TokenEnvs != nil) {
		if issues.Add("allowed_prefixes", fmt.Errorf("HTTP policy requires an HTTP connector")) {
			return
		}
	}
	if c.Kind != "notion" && (c.Databases != nil || c.TokenEnv != "" || c.StatusMap != nil) {
		if issues.Add("databases", fmt.Errorf("Notion settings require a Notion connector")) {
			return
		}
	}
	if c.Publish && c.Kind != "github" && c.Kind != "notion" {
		if issues.Add("publish", fmt.Errorf("publish requires a GitHub or Notion connector")) {
			return
		}
	}
	if c.Kind != "github" && c.ClaimLogin != "" {
		if issues.Add("claim_login", fmt.Errorf("claim_login requires a GitHub connector")) {
			return
		}
	}
	if c.Kind != "ado" && c.SliceTypes != nil {
		if issues.Add("slice_types", fmt.Errorf("slice_types requires an Azure DevOps connector")) {
			return
		}
	}
	if c.Kind == "ado" {
		var seen []string
		for index, name := range c.SliceTypes {
			if !ado.ValidStateMapType(name) || !p.connectorValue(name) || slices.ContainsFunc(seen, func(other string) bool { return strings.EqualFold(other, name) }) {
				if issues.Add(validation.Path("slice_types", index), fmt.Errorf("invalid or duplicate slice type")) {
					return
				}
			}
			seen = append(seen, name)
		}
	}
	if c.Kind != "ado" && !c.StateMap.IsZero() {
		if issues.Add("state_map", fmt.Errorf("state_map requires an Azure DevOps connector")) {
			return
		}
	}
	switch c.Kind {
	case "github":
		for _, field := range []struct {
			name    string
			invalid bool
			reason  string
		}{
			{"org", c.Org != "", "not allowed for GitHub"}, {"process", c.Process != "", "not allowed for GitHub"},
			{"wiql", c.WIQL != nil, "not allowed for GitHub"}, {"repos", len(c.Repos) == 0, "at least one repository is required"},
			{"github_owner", c.GitHubOwner != "" && !githubapp.ValidOwner(c.GitHubOwner), "invalid GitHub owner"},
			{"assignee", status == AppActive && (len(c.Projects) > 0 || c.Publish) && c.Assignee == "", "GitHub App publishing requires assignee"},
		} {
			if field.invalid && issues.Add(field.name, fmt.Errorf("invalid GitHub profile (GitHub App publishing requires assignee)"), field.reason) {
				return
			}
		}
		if githubapp.IsRepoOwner(c.GitHubOwner) && issues.Add("github_owner", fmt.Errorf("github_owner %s is not supported for connectors; set a fixed owner or omit it", githubapp.RepoOwner)) {
			return
		}
		for index, repo := range c.Repos {
			if !github.ValidRepo(repo) || !p.connectorValue(repo) {
				if issues.Add(validation.Path("repos", index), fmt.Errorf("invalid GitHub repository")) {
					return
				}
			}
		}
		for index, project := range c.Projects {
			ref, err := github.ParseProject(project)
			if err != nil || !githubapp.ValidOwner(ref.Owner) || !p.connectorValue(project) {
				if issues.Add(validation.Path("projects", index), fmt.Errorf("invalid GitHub project")) {
					return
				}
			}
		}
	case "ado":
		org, err := url.Parse(c.Org)
		badOrg := err != nil || (org.Scheme != "http" && org.Scheme != "https") || org.Hostname() == "" || org.User != nil || org.ForceQuery || org.RawQuery != "" || strings.Contains(c.Org, "#")
		for _, field := range []struct {
			name    string
			invalid bool
		}{
			{"org", badOrg}, {"repos", c.Repos != nil}, {"github_owner", c.GitHubOwner != ""}, {"assignee", c.Assignee == ""}, {"projects", len(c.Projects) == 0},
		} {
			if field.invalid && issues.Add(field.name, fmt.Errorf("invalid Azure DevOps profile")) {
				return
			}
		}
		if !badOrg {
			c.Org = strings.TrimRight(org.String(), "/")
		}
		if c.Process == "" {
			c.Process = "scrum"
		}
		if _, ok := ado.ProcessMapping(c.Process); !ok {
			if issues.Add("process", fmt.Errorf("invalid Azure DevOps process")) {
				return
			}
		}
		p.checkStateMap(c.StateMap, issues.Scope("state_map", ""))
		if issues.Stopped() {
			return
		}
		for index, project := range c.Projects {
			if project == "" || strings.TrimSpace(project) != project || !p.connectorValue(project) {
				if issues.Add(validation.Path("projects", index), fmt.Errorf("invalid Azure DevOps project")) {
					return
				}
			}
		}
		for _, name := range slices.Sorted(maps.Keys(c.WIQL)) {
			path := c.WIQL[name]
			base := filepath.Base(path)
			if !paramName.MatchString(name) || !filepath.IsAbs(path) || base == ".env" || strings.HasSuffix(base, ".pem") {
				if issues.Add(validation.Path("wiql", name), fmt.Errorf("invalid WIQL entry")) {
					return
				}
				continue
			}
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				if issues.Add(validation.Path("wiql", name), fmt.Errorf("WIQL entry must reference a readable nonempty file")) {
					return
				}
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil || strings.TrimSpace(string(data)) == "" {
				if issues.Add(validation.Path("wiql", name), fmt.Errorf("WIQL entry must reference a readable nonempty file")) {
					return
				}
				continue
			}
		}
	case "http":
		if c.Instance != "" || c.Assignee != "" || c.Org != "" || c.Process != "" || c.GitHubOwner != "" || c.Repos != nil || c.Projects != nil || c.WIQL != nil || len(c.AllowedPrefixes) == 0 {
			if issues.Add("allowed_prefixes", fmt.Errorf("invalid intake-only HTTP profile")) {
				return
			}
		}
		for index, prefix := range c.AllowedPrefixes {
			if _, err := parseHTTP(prefix, true); err != nil || !p.connectorValue(prefix) {
				if issues.Add(validation.Path("allowed_prefixes", index), fmt.Errorf("invalid HTTP prefix")) {
					return
				}
			}
		}
		for index, name := range c.TokenEnvs {
			if !configuredTokenEnv(name) || !p.connectorValue(name) {
				if issues.Add(validation.Path("token_envs", index), fmt.Errorf("invalid HTTP token environment name")) {
					return
				}
			}
		}
	case "notion":
		if c.Instance != "" || c.Assignee != "" || c.Org != "" || c.Process != "" || c.GitHubOwner != "" || c.Repos != nil || c.Projects != nil || c.WIQL != nil {
			if issues.Add("kind", fmt.Errorf("invalid Notion profile")) {
				return
			}
		}
		if len(c.Databases) == 0 {
			if issues.Add("databases", fmt.Errorf("Notion databases are required")) {
				return
			}
		}
		databases := make([]string, 0, len(c.Databases))
		for index, database := range c.Databases {
			id, ok := notion.ID(database)
			if !ok || !p.connectorValue(database) || !p.connectorValue(id) || slices.Contains(databases, id) {
				if issues.Add(validation.Path("databases", index), fmt.Errorf("invalid or duplicate Notion database")) {
					return
				}
				continue
			}
			databases = append(databases, id)
		}
		c.Databases = databases
		if !configuredTokenEnv(c.TokenEnv) || !p.connectorValue(c.TokenEnv) {
			if issues.Add("token_env", fmt.Errorf("invalid Notion token environment name")) {
				return
			}
		}
		if c.StatusMap != nil && !c.Publish {
			if issues.Add("status_map", fmt.Errorf("status_map requires publish")) {
				return
			}
		}
		for _, transition := range slices.Sorted(maps.Keys(c.StatusMap)) {
			value := c.StatusMap[transition]
			if !github.KnownTransition(transition) || value == "" || strings.TrimSpace(value) != value || !p.connectorValue(value) {
				if issues.Add(validation.Path("status_map", transition), fmt.Errorf("invalid Notion status_map entry")) {
					return
				}
			}
		}
		if c.StatusMap["planning"] != "" && c.StatusMap["ready"] == "" {
			if issues.Add("status_map.ready", fmt.Errorf("status_map maps planning without ready")) {
				return
			}
		}
	default:
		if issues.Add("kind", fmt.Errorf("connector kind must be github, ado, http or notion")) {
			return
		}
	}
}

func (p *LoopRegistry) connectorSource(c Connector, params map[string]string) (ResolvedSource, error) {
	notionOptions := []string{"done_statuses", "status_property", "title_property", "intent_property", "criteria_property",
		"owner_property", "rank_property", "labels_property", "after_property", "context_properties"}
	var allowed []string
	switch c.Kind {
	case "github":
		allowed = []string{"repo", "label", "project", "rank_field", "status_field", "ready_statuses", "owner", "comment_claims", "plan"}
	case "ado":
		allowed = []string{"project", "query", "wiql", "ready_states", "owner", "take_assigned", "slice_type"}
	case "http":
		allowed = []string{"url", "token_env"}
	case "notion":
		allowed = append([]string{"database", "ready_statuses", "owner"}, notionOptions...)
		if c.Publish {
			allowed = append(allowed, "links_property")
		}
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
		if !github.ValidRepo(repo) || !slices.ContainsFunc(c.Repos, func(allowed string) bool { return strings.EqualFold(allowed, repo) }) || (project != "" && !slices.Contains(c.Projects, project)) {
			return ResolvedSource{}, fmt.Errorf("repository or project is not allowed")
		}
		label := params["label"]
		if label == "" {
			label = "metronome"
		}
		if strings.Contains(label, ",") || (project == "" && (params["rank_field"] != "" || params["status_field"] != "" || params["ready_statuses"] != "")) {
			return ResolvedSource{}, fmt.Errorf("use one label and supply a project for field settings")
		}
		for _, status := range strings.Split(params["ready_statuses"], ",") {
			if params["ready_statuses"] != "" && strings.TrimSpace(status) == "" {
				return ResolvedSource{}, fmt.Errorf("ready_statuses cannot contain empty entries")
			}
		}
		mode := params["comment_claims"]
		if mode != "" && mode != "read" && mode != "write" {
			return ResolvedSource{}, fmt.Errorf("comment_claims must be read or write")
		}
		if mode == "write" && !c.Publish {
			return ResolvedSource{}, fmt.Errorf("comment_claims=write requires operator-authorized publish capability")
		}
		if mode != "" && p.githubApp && c.ClaimLogin == "" {
			return ResolvedSource{}, fmt.Errorf("GitHub App comment claims require operator-bound claim_login matching the App's bot login")
		}
		plan := params["plan"]
		if plan != "" && plan != "true" && plan != "false" {
			return ResolvedSource{}, fmt.Errorf("plan must be true or false")
		}
		intake = []string{"github", "issues", "--repo=" + repo, "--label=" + label, "--instance=" + c.Instance}
		intake = optionalFlag(intake, "assignee", c.Assignee)
		resolved.Target = "github " + strings.ToLower(repo) + " instance=" + c.Instance
		if project != "" {
			ref, _ := github.ParseProject(project)
			resolved.PublishTarget = resolved.Target + fmt.Sprintf(" project=%s/%d", strings.ToLower(ref.Owner), ref.Number)
			intake = append(intake, "--project="+project)
			intake = optionalFlag(intake, "rank-field", params["rank_field"])
			if params["ready_statuses"] != "" {
				intake = append(intake, "--ready-statuses="+params["ready_statuses"])
				intake = optionalFlag(intake, "status-field", params["status_field"])
			}
			resolved.Publish = []string{"github", "publish", "--project=" + project, "--instance=" + c.Instance}
			resolved.Publish = optionalFlag(resolved.Publish, "status-field", params["status_field"])
			resolved.Publish = optionalFlag(resolved.Publish, "assignee", c.Assignee)
			resolved.PublishRepo = repo
			resolved.StateMap = github.DefaultMapping()
		}
		if mode != "" {
			intake = append(intake, "--claim-comments")
			intake = optionalFlag(intake, "claim-login", c.ClaimLogin)
		}
		if plan == "true" {
			intake = append(intake, "--plan")
		}
		if mode == "write" {
			if resolved.PublishTarget == "" {
				resolved.PublishTarget = resolved.Target
			}
			resolved.PublishTarget += " claims=comment"
			resolved.Publish = []string{"github", "publish", "--claim=comment", "--instance=" + c.Instance, "--label=" + label}
			resolved.Publish = optionalFlag(resolved.Publish, "project", project)
			resolved.Publish = optionalFlag(resolved.Publish, "assignee", c.Assignee)
			resolved.Publish = optionalFlag(resolved.Publish, "claim-login", c.ClaimLogin)
			resolved.PublishRepo = repo
			resolved.StateMap = map[string]string{}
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
		sliceType := params["slice_type"]
		if sliceType != "" && !slices.Contains(c.SliceTypes, sliceType) {
			return ResolvedSource{}, fmt.Errorf("slice_type must match one of the connector's slice_types exactly")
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
		intake = optionalFlag(intake, "slice-type", sliceType)
		resolved.Publish = append([]string{"ado", "publish"}, args...)
		resolved.Publish = append(resolved.Publish, "--assignee="+c.Assignee, "--process="+c.Process)
		resolved.Publish = optionalFlag(resolved.Publish, "take-assigned", params["take_assigned"])
		resolved.StateMap, _ = ado.ProcessMapping(c.Process)
		if c.StateMap.Flat != nil || !c.StateMap.IsZero() && len(c.StateMap.ByType) == 0 {
			resolved.StateMap = make(map[string]string, len(c.StateMap.Flat))
			maps.Copy(resolved.StateMap, c.StateMap.Flat)
			resolved.Publish = append(resolved.Publish, "--no-default-map")
			for _, transition := range slices.Sorted(maps.Keys(resolved.StateMap)) {
				resolved.Publish = append(resolved.Publish, "--map="+transition+"="+resolved.StateMap[transition])
			}
		}
		if len(c.StateMap.ByType) > 0 {
			resolved.TypeStateMaps = make(map[string]map[string]string, len(c.StateMap.ByType))
			for _, name := range slices.Sorted(maps.Keys(c.StateMap.ByType)) {
				mapping := c.StateMap.ByType[name]
				resolved.TypeStateMaps[name] = maps.Clone(mapping)
				if len(mapping) == 0 {
					resolved.Publish = append(resolved.Publish, "--map="+name+":=")
				}
				for _, transition := range slices.Sorted(maps.Keys(mapping)) {
					resolved.Publish = append(resolved.Publish, "--map="+name+":"+transition+"="+mapping[transition])
				}
			}
		}
		if sliceType != "" {
			resolved.Publish = append(resolved.Publish, "--slice-type="+sliceType, "--server-cutover")
			resolved.SliceLifecycle = true
		}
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
	case "notion":
		database, ok := notion.ID(params["database"])
		if !ok || !slices.Contains(c.Databases, database) {
			return ResolvedSource{}, fmt.Errorf("database is not allowed")
		}
		if params["ready_statuses"] == "" {
			return ResolvedSource{}, fmt.Errorf("ready_statuses is required")
		}
		for _, key := range []string{"ready_statuses", "done_statuses", "context_properties"} {
			for _, status := range strings.Split(params[key], ",") {
				if params[key] != "" && strings.TrimSpace(status) == "" {
					return ResolvedSource{}, fmt.Errorf("%s cannot contain empty entries", key)
				}
			}
		}
		if params["owner"] == "" && params["owner_property"] == "" {
			return ResolvedSource{}, fmt.Errorf("Notion sources need owner or owner_property")
		}
		args := []string{"--database=" + database, "--token-env=" + c.TokenEnv}
		intake = append([]string{"notion", "items"}, args...)
		intake = append(intake, "--ready-statuses="+params["ready_statuses"])
		for _, key := range notionOptions {
			intake = optionalFlag(intake, strings.ReplaceAll(key, "_", "-"), params[key])
		}
		resolved.Target = "notion " + database
		resolved.TokenEnv = c.TokenEnv
		if c.Publish {
			resolved.PublishTarget = resolved.Target
			resolved.Publish = append([]string{"notion", "publish"}, args...)
			resolved.Publish = optionalFlag(resolved.Publish, "status-property", params["status_property"])
			resolved.Publish = optionalFlag(resolved.Publish, "links-property", params["links_property"])
			resolved.StateMap = notion.DefaultMapping()
			if c.StatusMap != nil {
				resolved.StateMap = maps.Clone(c.StatusMap)
				resolved.Publish = append(resolved.Publish, "--no-default-map")
				for _, transition := range slices.Sorted(maps.Keys(c.StatusMap)) {
					resolved.Publish = append(resolved.Publish, "--map="+transition+"="+c.StatusMap[transition])
				}
			}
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

func (p *LoopRegistry) SourceStateMap(ws string, src flow.StoredSource) flow.EffectiveStateMap {
	if src.Paired {
		resolved, err := p.ResolveSource(ws, src.Name, src.Command, src.Params)
		if err == nil && len(resolved.Publish) > 0 && resolved.Target == src.Target && resolved.PublishTarget == src.PublishTarget {
			return flow.EffectiveStateMap{Fallback: resolved.StateMap, ByType: resolved.TypeStateMaps}
		}
	}
	return flow.EffectiveStateMap{}
}
