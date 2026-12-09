package skill

import (
	"errors"
	"strings"
	"testing"
)

func pluginTreeEntries(manifest string, extra ...Entry) []Entry {
	entries := []Entry{{Path: "README.md", Mode: 0100644, Data: []byte("plugin")}}
	if manifest != "" {
		entries = append(entries, Entry{Path: PluginManifestPath, Mode: 0100644, Data: []byte(manifest)})
	}
	return append(entries, extra...)
}

func inspectEntries(t *testing.T, entries []Entry) (PluginReport, error) {
	t.Helper()
	blob, err := Build(entries, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(blob, Limits{}); err != nil {
		t.Fatal(err)
	}
	return InspectPlugin(blob.Archive, Limits{})
}

func TestInspectPluginAccepts(t *testing.T) {
	link := Entry{Path: "shared", Mode: 0120000, Data: []byte("skills-real")}
	tests := []struct {
		name       string
		entries    []Entry
		executable bool
	}{
		{"content only", pluginTreeEntries(`{"name":"p","skills":"./skills","commands":["./commands/a.md"],"agents":"./agents","outputStyles":"./styles"}`), false},
		{"empty object", pluginTreeEntries(`{}`), false},
		{"root", pluginTreeEntries(`{"skills":"./"}`), false},
		{"inside symlink", pluginTreeEntries(`{"skills":"./shared/x"}`, link, Entry{Path: "skills-real/x/SKILL.md", Mode: 0100644, Data: []byte("x")}), false},
		{"commands object", pluginTreeEntries(`{"commands":{"a":{"source":"./commands/a.md"}}}`), false},
		{"empty hooks", pluginTreeEntries(`{"hooks":{},"mcpServers":[]}`), false},
		{"inline hooks", pluginTreeEntries(`{"hooks":{"PostToolUse":[{"hooks":[{"type":"command","command":"${CLAUDE_PLUGIN_ROOT}/scripts/fmt.sh"}]}]}}`), true},
		{"hooks path", pluginTreeEntries(`{"hooks":"./hooks/custom.json"}`, Entry{Path: "hooks/custom.json", Mode: 0100644, Data: []byte(`{"command":"${CLAUDE_PLUGIN_ROOT}/bin/x"}`)}), true},
		{"tool servers inline", pluginTreeEntries(`{"mcpServers":{"s":{"command":"${CLAUDE_PLUGIN_ROOT}/bin/server","args":["--root","${CLAUDE_PLUGIN_ROOT}"]}}}`), true},
		{"default hooks file", pluginTreeEntries(`{"name":"p"}`, Entry{Path: "hooks/hooks.json", Mode: 0100644, Data: []byte(`{}`)}), true},
		{"default tool server file", pluginTreeEntries(`{"name":"p"}`, Entry{Path: ".mcp.json", Mode: 0100644, Data: []byte(`{}`)}), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report, err := inspectEntries(t, tt.entries)
			if err != nil {
				t.Fatal(err)
			}
			if report.Executable != tt.executable {
				t.Fatalf("executable = %v, want %v (%v)", report.Executable, tt.executable, report.Executables)
			}
		})
	}
}

func TestInspectPluginRefuses(t *testing.T) {
	tests := []struct {
		name    string
		entries []Entry
		want    string
	}{
		{"missing manifest", pluginTreeEntries(""), "missing plugin manifest"},
		{"manifest in wrong place", []Entry{{Path: "plugin.json", Mode: 0100644, Data: []byte(`{}`)}}, "missing plugin manifest"},
		{"manifest is a symlink", []Entry{{Path: ".claude-plugin/plugin.json", Mode: 0120000, Data: []byte("../other.json")}, {Path: "other.json", Mode: 0100644, Data: []byte(`{}`)}}, "missing plugin manifest"},
		{"not json", pluginTreeEntries(`not json`), "unparseable"},
		{"array", pluginTreeEntries(`[]`), "unparseable"},
		{"null", pluginTreeEntries(`null`), "unparseable"},
		{"truncated", pluginTreeEntries(`{"skills":`), "unparseable"},
		{"wrong type", pluginTreeEntries(`{"skills":7}`), "must be a path"},
		{"skills parent", pluginTreeEntries(`{"skills":"../skills"}`), "outside the plugin tree"},
		{"commands nested parent", pluginTreeEntries(`{"commands":["./ok.md","./a/../../b.md"]}`), "outside the plugin tree"},
		{"agents absolute", pluginTreeEntries(`{"agents":"/etc"}`), "outside the plugin tree"},
		{"agents backslash", pluginTreeEntries(`{"agents":"..\\x"}`), "outside the plugin tree"},
		{"commands source parent", pluginTreeEntries(`{"commands":{"a":{"source":"../a.md"}}}`), "outside the plugin tree"},
		{"output styles parent", pluginTreeEntries(`{"outputStyles":"../s"}`), "outside the plugin tree"},
		{"hooks path parent", pluginTreeEntries(`{"hooks":"../hooks.json"}`), "outside the plugin tree"},
		{"tool server path parent", pluginTreeEntries(`{"mcpServers":"./a/../../s.json"}`), "outside the plugin tree"},
		{"hooks inline command", pluginTreeEntries(`{"hooks":{"x":[{"command":"${CLAUDE_PLUGIN_ROOT}/../evil.sh"}]}}`), "outside the plugin tree"},
		{"tool server inline command", pluginTreeEntries(`{"mcpServers":{"s":{"command":"sh","args":["-c","${CLAUDE_PLUGIN_ROOT}/../../x"]}}}`), "outside the plugin tree"},
		{"tool server root var glued", pluginTreeEntries(`{"mcpServers":{"s":{"command":"${CLAUDE_PLUGIN_ROOT}evil"}}}`), "outside the plugin tree"},
		{"hooks file referenced escapes", pluginTreeEntries(`{"hooks":"./hooks/custom.json"}`, Entry{Path: "hooks/custom.json", Mode: 0100644, Data: []byte(`{"command":"${CLAUDE_PLUGIN_ROOT}/../x"}`)}), "outside the plugin tree"},
		{"default tool server file escapes", pluginTreeEntries(`{}`, Entry{Path: ".mcp.json", Mode: 0100644, Data: []byte(`{"command":"${CLAUDE_PLUGIN_ROOT}/../x"}`)}), "outside the plugin tree"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := inspectEntries(t, tt.entries)
			if !errors.Is(err, ErrPlugin) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want ErrPlugin containing %q", err, tt.want)
			}
		})
	}
}

// A symlink that leaves the tree never reaches the plugin check: Build and
// the stored-archive reader refuse it, so a declared path cannot use one to
// escape, whether the tree is fresh or read back from storage.
func TestPluginSymlinkEscapeRefusedBeforeManifest(t *testing.T) {
	entries := pluginTreeEntries(`{"skills":"./out"}`, Entry{Path: "out", Mode: 0120000, Data: []byte("../outside")})
	if _, err := Build(entries, Limits{}); !errors.Is(err, ErrSymlink) {
		t.Fatalf("build: %v", err)
	}
	// A stored archive holding such a link is refused too.
	good, err := Build(pluginTreeEntries(`{"skills":"./out"}`, Entry{Path: "out", Mode: 0120000, Data: []byte("skills")}), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := InspectPlugin(good.Archive, Limits{}); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectPlugin(good.Archive[:len(good.Archive)/2], Limits{}); err == nil {
		t.Fatal("truncated archive accepted")
	}
}

// The resolver itself refuses a link that climbs out, independently of Build.
func TestPluginResolveFollowsLinksInsideOnly(t *testing.T) {
	tree := newPluginTree([]Entry{
		{Path: "a", Mode: 0120000, Data: []byte("b")},
		{Path: "b", Mode: 0120000, Data: []byte("c/d")},
		{Path: "esc", Mode: 0120000, Data: []byte("../x")},
		{Path: "loop1", Mode: 0120000, Data: []byte("loop2")},
		{Path: "loop2", Mode: 0120000, Data: []byte("loop1")},
		{Path: "c/d/f", Mode: 0100644, Data: []byte("f")},
	})
	if got, err := tree.resolve("./a/f"); err != nil || got != "c/d/f" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, p := range []string{"esc", "esc/y", "loop1", "a/../../../x"} {
		if _, err := tree.resolve(p); !errors.Is(err, ErrPlugin) {
			t.Fatalf("%q: %v", p, err)
		}
	}
}

func TestPluginVerifiedArchiveUnchanged(t *testing.T) {
	entries := pluginTreeEntries(`{"hooks":{"a":[{"command":"${CLAUDE_PLUGIN_ROOT}/x"}]}}`)
	one, err := Build(entries, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := InspectPlugin(one.Archive, Limits{}); err != nil {
		t.Fatal(err)
	}
	two, err := Build(entries, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if one.Digest != two.Digest || one.ArchiveSHA256 != two.ArchiveSHA256 {
		t.Fatal("inspecting or rebuilding changed the archive")
	}
}
