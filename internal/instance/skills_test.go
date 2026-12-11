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
		{"empty resolver", "skill_resolver.command", func(c *Config) { c.SkillResolver = &SkillResolver{} }},
		{"blank resolver", "skill_resolver.command", func(c *Config) { c.SkillResolver = &SkillResolver{Command: []string{" "}} }},
		{"resolver NUL", "skill_resolver.command.1", func(c *Config) { c.SkillResolver = &SkillResolver{Command: []string{"resolve", "a\x00b"}} }},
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

func TestSkillResolverAndRefParsing(t *testing.T) {
	c := skillConfig()
	c.SkillResolver = &SkillResolver{Command: []string{"./resolve-skill", "--catalog"}}
	data, _ := json.Marshal(c)
	parsed, err := ParseWith(data)
	if err != nil || !slices.Equal(parsed.SkillResolver.Command, c.SkillResolver.Command) {
		t.Fatal(parsed.SkillResolver, err)
	}
	if _, err := ParseWith([]byte(`{"version":1,"actor":"example","skill_resolver":{"command":["x"],"unknown":1}}`)); err == nil {
		t.Fatal("unknown skill_resolver field accepted")
	}
	repo, path, ref, ok, err := ParseSkillRef("acme/skills//skills/review@release/v1")
	if !ok || err != nil || repo != "acme/skills" || path != "skills/review" || ref != "release/v1" {
		t.Fatal(repo, path, ref, ok, err)
	}
	if _, _, _, ok, err := ParseSkillRef("review-catalog"); ok || err != nil {
		t.Fatal("catalog name parsed as a reference", ok, err)
	}
	for _, bad := range []string{"acme//review@main", "acme/skills//../x@main", "acme/skills//review", "acme/skills//review@", "acme/skills//review@-x", "acme/skills//review@a..b", "acme/skills//@main"} {
		if _, _, _, ok, err := ParseSkillRef(bad); !ok || err == nil {
			t.Fatalf("%q: ok=%v err=%v", bad, ok, err)
		}
	}
}

func TestSkillKindPlugin(t *testing.T) {
	c := skillConfig()
	c.Skills[0].Kind = "plugin"
	c.Skills[0].Scripts = "sandboxed"
	data, _ := json.Marshal(c)
	parsed, err := ParseWith(data)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	issues := &validation.Issues{All: true}
	decoded.Check(data, issues)
	if issues.First() != nil {
		t.Fatal("config check refused kind plugin:", issues.First())
	}
	pin, err := parsed.ResolveSkill("review", true)
	if err != nil || pin.Kind != "plugin" || pin.Scripts != "sandboxed" {
		t.Fatalf("plugin pin: %+v %v", pin, err)
	}
	if _, err := parsed.ResolveSkill("review", false); err == nil || !strings.Contains(err.Error(), "sandboxed") {
		t.Fatal("sandboxed plugin bound to an unsandboxed dispatcher:", err)
	}
	for _, kind := range []string{"", "skill"} {
		c := skillConfig()
		c.Skills[0].Kind = kind
		data, _ := json.Marshal(c)
		parsed, err := ParseWith(data)
		if err != nil {
			t.Fatal(err)
		}
		if pin, err := parsed.ResolveSkill("review", false); err != nil || pin.Kind != "" {
			t.Fatalf("kind %q must not change a skill pin: %+v %v", kind, pin, err)
		}
	}
	for _, kind := range []string{"Plugin", "tool", "skills", " plugin"} {
		c := skillConfig()
		c.Skills[0].Kind = kind
		data, _ := json.Marshal(c)
		if _, err := ParseWith(data); err == nil || !strings.Contains(err.Error(), "skills.0.kind") {
			t.Fatalf("kind %q: want skills.0.kind error, got %v", kind, err)
		}
	}
}

func TestSkillSourceOwnerScopes(t *testing.T) {
	cfg := Config{SkillResolver: &SkillResolver{Command: []string{"resolver"}}, SkillSources: []SkillSource{
		{Repo: "acme", ResolverTrusted: true, GitHubApp: true, PathPrefix: "skills"},
		{Repo: "example/pinned", URL: "https://example.com/pinned.git"},
	}}
	source, ok := cfg.SkillSource("Acme/anything")
	if !ok || source.Repo != "Acme/anything" || source.SourceURL() != "https://github.com/Acme/anything.git" || !source.GitHubApp || source.ResolverTrusted || !source.SkillPathAllowed("skills/x") || source.SkillPathAllowed("other") {
		t.Fatalf("owner source %+v ok=%v", source, ok)
	}
	for _, repo := range []string{"acmeco/anything", "example/other", "acme", "acme/a/b", "other/pinned"} {
		if _, err := cfg.AllowedSkillSource(repo); err == nil || !strings.Contains(err.Error(), "owner") {
			t.Fatalf("%s: %v", repo, err)
		}
	}
	if source, ok := cfg.SkillSource("example/pinned"); !ok || source.URL != "https://example.com/pinned.git" {
		t.Fatalf("exact source %+v", source)
	}
}

func TestSkillSourceExactEntryWinsAnyCase(t *testing.T) {
	cfg := Config{SkillResolver: &SkillResolver{Command: []string{"resolver"}}, SkillSources: []SkillSource{
		{Repo: "acme", ResolverTrusted: true, TokenEnv: "EXAMPLE_ACME_OWNER", PathPrefix: "owner"},
		{Repo: "acme/skills", URL: "https://mirror.example.com/acme/skills.git", TokenEnv: "EXAMPLE_ACME_SKILLS", PathPrefix: "skills/narrow"},
	}}
	for _, repo := range []string{"acme/skills", "ACME/skills", "Acme/Skills", "acme/SKILLS"} {
		source, ok := cfg.SkillSource(repo)
		if !ok || source.OwnerOnly() || source.SourceURL() != "https://mirror.example.com/acme/skills.git" || source.TokenEnv != "EXAMPLE_ACME_SKILLS" || !source.SkillPathAllowed("skills/narrow/x") || source.SkillPathAllowed("owner/x") {
			t.Fatalf("%s: resolved %+v ok=%v, want the exact entry", repo, source, ok)
		}
	}
	if source, ok := cfg.SkillSource("ACME/other"); !ok || source.TokenEnv != "EXAMPLE_ACME_OWNER" {
		t.Fatalf("owner fallback %+v ok=%v", source, ok)
	}
}

func TestSkillSourceExactDuplicateAnyCase(t *testing.T) {
	c := skillConfig()
	c.SkillSources = append(c.SkillSources, SkillSource{Repo: "ACME/Skills"})
	data, _ := json.Marshal(c)
	if _, err := ParseWith(data); err == nil || !strings.Contains(err.Error(), "skill_sources.1.repo") {
		t.Fatalf("want skill_sources.1.repo, got %v", err)
	}
}

func TestSkillOwnerGitHubAppRefusesURL(t *testing.T) {
	owner := func(url string) Config {
		return Config{Version: 1, Actor: "example", SkillResolver: &SkillResolver{Command: []string{"resolver"}}, SkillSources: []SkillSource{{Repo: "acme", ResolverTrusted: true, GitHubApp: true, URL: url}}}
	}
	for _, url := range []string{"https://mirror.example.com", "https://github.com.example.com", "https://githbu.com"} {
		data, _ := json.Marshal(owner(url))
		decoded, err := Decode(data)
		if err != nil {
			t.Fatal(err)
		}
		issues := &validation.Issues{All: true}
		decoded.Check(data, issues)
		err = issues.First()
		if err == nil || !strings.Contains(err.Error(), "skill_sources.0.url") || !strings.Contains(err.Error(), `"acme"`) {
			t.Fatalf("%s: want refusal naming owner acme, got %v", url, err)
		}
		if strings.Contains(err.Error(), url) {
			t.Fatalf("%s: diagnostic echoed the url: %v", url, err)
		}
	}
	data, _ := json.Marshal(owner(""))
	if _, err := ParseWith(data); err != nil {
		t.Fatalf("github_app owner without url: %v", err)
	}
}
