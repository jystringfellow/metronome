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
		return flow.SkillPin{Name: s.Name, Repo: s.Repo, SourceURL: source.SourceURL(), Path: s.Path, Commit: s.Commit, Digest: s.Digest, Scripts: scripts}, nil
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
		if s.Kind != "" && s.Kind != "skill" {
			if add(p+".kind", "must be skill") {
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
		} else if ok && source.PathPrefix != "" && source.PathPrefix != "." && s.Path != source.PathPrefix && !strings.HasPrefix(s.Path, source.PathPrefix+"/") {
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
