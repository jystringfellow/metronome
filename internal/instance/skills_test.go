package instance

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/validation"
)

func skillConfig() Config {
	return Config{Version: 1, Actor: "example", SkillSources: []SkillSource{{Repo: "acme/skills", PathPrefix: "skills"}}, Skills: []SkillEntry{{Name: "review", Repo: "acme/skills", Path: "skills/review", Commit: strings.Repeat("a", 40), Digest: "sha256:" + strings.Repeat("b", 64)}}}
}
func TestSkillStaticValidation(t *testing.T) {
	tests := []struct {
		name, path string
		change     func(*Config)
	}{
		{"unlisted", "skills.0.repo", func(c *Config) { c.Skills[0].Repo = "acme/other" }},
		{"prefix", "skills.0.path", func(c *Config) { c.Skills[0].Path = "skills-other/review" }},
		{"parent", "skills.0.path", func(c *Config) { c.Skills[0].Path = "skills/../review" }},
		{"absolute", "skills.0.path", func(c *Config) { c.Skills[0].Path = "/skills/review" }},
		{"short", "skills.0.commit", func(c *Config) { c.Skills[0].Commit = "aaaaaaa" }},
		{"branch", "skills.0.commit", func(c *Config) { c.Skills[0].Commit = "main" }},
		{"tag", "skills.0.commit", func(c *Config) { c.Skills[0].Commit = "v1.0" }},
		{"digest", "skills.0.digest", func(c *Config) { c.Skills[0].Digest = "sha256:bad" }},
		{"duplicate", "skills.1.name", func(c *Config) { c.Skills = append(c.Skills, c.Skills[0]) }},
		{"zero bytes", "skill_max_bytes", func(c *Config) { v := int64(0); c.SkillMaxBytes = &v }},
		{"negative bytes", "skill_max_bytes", func(c *Config) { v := int64(-1); c.SkillMaxBytes = &v }},
		{"zero retention", "skill_retention", func(c *Config) { v := "0s"; c.SkillRetention = &v }},
		{"negative retention", "skill_retention", func(c *Config) { v := "-1h"; c.SkillRetention = &v }},
		{"http token", "skill_sources.0.token_env", func(c *Config) {
			c.SkillSources[0].URL = "http://example.com/skills.git"
			c.SkillSources[0].TokenEnv = "EXAMPLE_SOURCE"
		}},
		{"file token", "skill_sources.0.token_env", func(c *Config) {
			c.SkillSources[0].URL = "file:///tmp/skills.git"
			c.SkillSources[0].TokenEnv = "EXAMPLE_SOURCE"
		}},
		{"sandbox", "workstreams.0.dispatch.0.sandboxed", func(c *Config) {
			c.Skills[0].Scripts = "sandboxed"
			d := DefaultDispatcher()
			d.Name, d.Runner, d.Command, d.Skill = "worker", "runner", []string{"worker"}, "review"
			c.Workstreams = []Workstream{{Name: "example", Dispatch: []Dispatcher{d}}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := skillConfig()
			tt.change(&c)
			data, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = ParseWith(data); err == nil || !strings.Contains(err.Error(), tt.path) {
				t.Fatalf("load: want %s, got %v", tt.path, err)
			}
			decoded, err := Decode(data)
			if err != nil {
				t.Fatal(err)
			}
			issues := &validation.Issues{All: true}
			decoded.Check(data, issues)
			if !strings.Contains(issues.First().Error(), tt.path) {
				t.Fatalf("check: want %s: %v", tt.path, issues.First())
			}
		})
	}
	c := skillConfig()
	data, _ := json.Marshal(c)
	parsed, err := ParseWith(data)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Retention().Hours() != 720 || parsed.SkillLimits().MaxBytes != 0 {
		t.Fatal("defaults changed")
	}
	// Static checks do not infer script content from paths or contact the source.
	c.Skills[0].Path = "skills/scripts"
	data, _ = json.Marshal(c)
	if _, err := ParseWith(data); err != nil {
		t.Fatal(err)
	}
}
func TestSkillCredentialNames(t *testing.T) {
	data := []byte(`{"skill_sources":[{"token_env":"EXAMPLE_SOURCE"}],"connectors":[{"kind":"http","token_envs":["EXAMPLE_SOURCE","EXAMPLE_OTHER"]}]}`)
	if got := TokenEnvNames(data); !slices.Equal(got, []string{"EXAMPLE_OTHER", "EXAMPLE_SOURCE"}) {
		t.Fatal(got)
	}
	for _, name := range []string{"METRONOME_SKILL_DIR", "METRONOME_SKILL_REF", "METRONOME_SKILL_ARCHIVE", "METRONOME_SKILL_QUERY", "METRONOME_GITHUB_TOKEN", "METRONOME_GITHUB_TOKEN_ACME"} {
		if ValidDBEnv(name) || ValidDBEnv(strings.ToLower(name)) {
			t.Fatal(name)
		}
	}
}
func TestSkillDecodePaths(t *testing.T) {
	for _, tt := range []struct{ body, path string }{
		{`{"skill_sources":[{"repo":false}]}`, "skill_sources.0.repo"},
		{`{"skills":[{"commit":4}]}`, "skills.0.commit"},
		{`{"skills":[{"unknown":true}]}`, "skills.0.unknown"},
		{`{"skill_retention":3}`, "skill_retention"},
	} {
		_, err := Decode([]byte(tt.body))
		if err == nil {
			t.Fatal("decoded invalid config")
		}
		p, _ := DecodeIssue([]byte(tt.body), err)
		if p != tt.path {
			t.Fatalf("%s: got %s", tt.path, p)
		}
	}
}
