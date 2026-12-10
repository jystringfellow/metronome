package instance

import (
	"fmt"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/validation"
)

const (
	KindSkill  = "skill"
	KindPlugin = "plugin"
)

type SkillSource struct {
	Repo       string `json:"repo"`
	PathPrefix string `json:"path_prefix,omitempty"`
	URL        string `json:"url,omitempty"`
	TokenEnv   string `json:"token_env,omitempty"`
}
type SkillEntry struct {
	Name    string `json:"name"`
	Kind    string `json:"kind,omitempty"`
	Repo    string `json:"repo"`
	Path    string `json:"path"`
	Commit  string `json:"commit"`
	Digest  string `json:"digest"`
	Scripts string `json:"scripts,omitempty"`
}

type SkillResolver struct {
	Command []string `json:"command"`
}

func ParseSkillRef(s string) (repo, path, ref string, ok bool, err error) {
	repo, rest, found := strings.Cut(s, "//")
	if !found {
		return "", "", "", false, nil
	}
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return "", "", "", true, fmt.Errorf("skill reference must be owner/repo//path@ref")
	}
	path, ref = rest[:at], rest[at+1:]
	if !github.ValidRepo(repo) {
		return "", "", "", true, fmt.Errorf("invalid skill repository %q", repo)
	}
	if path == "" || !safeSkillPath(path) {
		return "", "", "", true, fmt.Errorf("invalid skill path %q", path)
	}
	if !skill.ValidRef(ref) {
		return "", "", "", true, fmt.Errorf("invalid skill ref %q", ref)
	}
	return repo, path, ref, true, nil
}

func (s SkillSource) SkillPathAllowed(path string) bool {
	return safeSkillPath(path) && (s.PathPrefix == "" || s.PathPrefix == "." || path == s.PathPrefix || strings.HasPrefix(path, s.PathPrefix+"/"))
}

func (s SkillSource) SourceURL() string {
	if s.URL != "" {
		return s.URL
	}
	return "https://github.com/" + s.Repo + ".git"
}
func (cfg Config) SkillLimits() skill.Limits {
	if cfg.SkillMaxBytes == nil {
		return skill.Limits{}
	}
	return skill.Limits{MaxBytes: *cfg.SkillMaxBytes}
}
func (cfg Config) Retention() time.Duration {
	if cfg.SkillRetention == nil {
		return 720 * time.Hour
	}
	d, _ := time.ParseDuration(*cfg.SkillRetention)
	return d
}
func safeSkillPath(p string) bool {
	return skill.ValidSubtree(p)
}

func (cfg Config) SkillSource(repo string) (SkillSource, bool) {
	for _, s := range cfg.SkillSources {
		if s.Repo == repo {
			return s, true
		}
	}
	return SkillSource{}, false
}
func (cfg Config) SkillSourceAllowed(repo, path string) bool {
	source, ok := cfg.SkillSource(repo)
	return ok && source.SkillPathAllowed(path)
}

func (cfg Config) ResolveSkill(name string, sandboxed bool) (flow.SkillPin, error) {
	if name == "" {
		return flow.SkillPin{}, nil
	}
	for _, s := range cfg.Skills {
		if s.Name != name {
			continue
		}
		if s.Scripts == "sandboxed" && !sandboxed {
			return flow.SkillPin{}, fmt.Errorf("sandboxed skill requires sandboxed: true")
		}
		source, ok := cfg.SkillSource(s.Repo)
		if !ok {
			break
		}
		scripts := s.Scripts
		if scripts == "" {
			scripts = "none"
		}
		pin := flow.SkillPin{Name: s.Name, Repo: s.Repo, SourceURL: source.SourceURL(), Path: s.Path, Commit: s.Commit, Digest: s.Digest, Scripts: scripts}
		if s.Kind == KindPlugin {
			pin.Kind = KindPlugin
		}
		return pin, nil
	}
	return flow.SkillPin{}, fmt.Errorf("unknown skill")
}
func (cfg Config) checkSkills(issues *validation.Issues) {
	add := func(p, m string) bool { return issues.Add(p, fmt.Errorf("%s: %s", p, m), m) }
	if cfg.SkillMaxBytes != nil && *cfg.SkillMaxBytes <= 0 {
		if add("skill_max_bytes", "must be positive") {
			return
		}
	} else if _, err := skill.ResolveLimits(cfg.SkillLimits()); err != nil {
		if add("skill_max_bytes", err.Error()) {
			return
		}
	}
	if cfg.Retention() <= 0 {
		if add("skill_retention", "must be a positive duration") {
			return
		}
	}
	sources := map[string]bool{}
	for i, s := range cfg.SkillSources {
		p := validation.Path("skill_sources", i)
		if !github.ValidRepo(s.Repo) || sources[s.Repo] {
			if add(p+".repo", "invalid or duplicate repository") {
				return
			}
		}
		sources[s.Repo] = true
		if !safeSkillPath(s.PathPrefix) {
			if add(p+".path_prefix", "invalid relative path") {
				return
			}
		}
		if err := skill.ValidateSource(s.SourceURL(), ""); err != nil {
			if add(p+".url", err.Error()) {
				return
			}
		}
		if s.TokenEnv != "" && (!configuredTokenEnv(s.TokenEnv) || skill.ValidateSource(s.SourceURL(), s.TokenEnv) != nil) {
			if add(p+".token_env", "requires a valid credential name and HTTPS") {
				return
			}
		}
	}
	names := map[string]bool{}
	for i, s := range cfg.Skills {
		p := validation.Path("skills", i)
		if !flow.ValidWorkstreamName(s.Name) || names[s.Name] {
			if add(p+".name", "invalid or duplicate name") {
				return
			}
		}
		names[s.Name] = true
		if s.Kind != "" && s.Kind != KindSkill && s.Kind != KindPlugin {
			if add(p+".kind", "must be skill or plugin") {
				return
			}
		}
		source, ok := cfg.SkillSource(s.Repo)
		if !ok {
			if add(p+".repo", "source is not allowlisted") {
				return
			}
		}
		if !safeSkillPath(s.Path) {
			if add(p+".path", "invalid relative path") {
				return
			}
		} else if ok && !source.SkillPathAllowed(s.Path) {
			if add(p+".path", "outside allowed path prefix") {
				return
			}
		}
		if !skill.ValidCommit(s.Commit) {
			if add(p+".commit", "must be a full 40-character SHA") {
				return
			}
		}
		if !skill.ValidDigest(s.Digest) {
			if add(p+".digest", "must be sha256 followed by 64 lowercase hex digits") {
				return
			}
		}
		if s.Scripts != "" && s.Scripts != "none" && s.Scripts != "sandboxed" {
			if add(p+".scripts", "must be none or sandboxed") {
				return
			}
		}
	}
	if r := cfg.SkillResolver; r != nil {
		if len(r.Command) == 0 || strings.TrimSpace(r.Command[0]) == "" {
			if add("skill_resolver.command", "must name a command") {
				return
			}
		}
		for i, arg := range r.Command {
			if strings.ContainsRune(arg, 0) {
				if add(validation.Path("skill_resolver.command", i), "must not contain NUL") {
					return
				}
			}
		}
	}
	for i, w := range cfg.Workstreams {
		for j, d := range w.Dispatch {
			if _, err := cfg.ResolveSkill(d.Skill, d.Sandboxed); err != nil {
				field := "skill"
				for _, s := range cfg.Skills {
					if s.Name == d.Skill && s.Scripts == "sandboxed" && !d.Sandboxed {
						field = "sandboxed"
					}
				}
				if add(validation.Path("workstreams", i, "dispatch", j)+"."+field, err.Error()) {
					return
				}
			}
		}
	}
}

func (cfg Config) FileDispatcherSkill(ws, name string) string {
	for _, w := range cfg.Workstreams {
		if w.Name == ws {
			for _, d := range w.Dispatch {
				if d.Name == name {
					return d.Skill
				}
			}
		}
	}
	return ""
}

func (cfg Config) SecretProfiles() []Connector {
	out := append([]Connector(nil), cfg.Connectors...)
	for _, s := range cfg.SkillSources {
		if s.TokenEnv != "" {
			out = append(out, Connector{TokenEnv: s.TokenEnv})
		}
	}
	return out
}

func (cfg Config) FileDispatcherSandboxed(ws, name string) bool {
	for _, w := range cfg.Workstreams {
		if w.Name == ws {
			for _, d := range w.Dispatch {
				if d.Name == name {
					return d.Sandboxed
				}
			}
		}
	}
	return false
}
