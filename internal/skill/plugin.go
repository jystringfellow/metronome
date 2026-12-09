package skill

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// PluginManifestPath is where a plugin tree declares itself. A registry entry
// of kind plugin is refused when the pinned tree has no regular file here.
const PluginManifestPath = ".claude-plugin/plugin.json"

// PluginRootVar is the variable a plugin manifest uses inside hook and tool
// server commands to name files relative to the plugin tree.
const PluginRootVar = "${CLAUDE_PLUGIN_ROOT}"

const maxPluginManifest = 1 << 20

var ErrPlugin = errors.New("invalid plugin")

// PluginReport is what hydration learns about a pinned plugin tree.
type PluginReport struct {
	// Executable is true when the plugin declares hooks or tool servers, in
	// the manifest or at their default locations.
	Executable bool
	// Executables names what made it executable, for error messages.
	Executables []string
}

var (
	// pluginPathKeys hold only paths to content the agent reads.
	pluginPathKeys = []string{"skills", "commands", "agents", "outputStyles"}
	// pluginExecKeys hold hooks or tool servers: a path to a definition
	// file, or the definitions inline.
	pluginExecKeys = []string{"hooks", "mcpServers", "lspServers"}
	// pluginExecDefaults are loaded without the manifest naming them.
	pluginExecDefaults = []string{"hooks/hooks.json", ".mcp.json", ".lsp.json"}
)

// InspectPlugin validates the plugin manifest of an archive that already
// passed Verify, whether it was fetched just now or read back from storage.
func InspectPlugin(archive []byte, limits Limits) (PluginReport, error) {
	entries, cleanup, err := readArchive(bytes.NewReader(archive), limits)
	if err != nil {
		return PluginReport{}, fmt.Errorf("%w: %w", ErrVerification, err)
	}
	defer cleanup()
	return inspectPlugin(entries)
}

type pluginTree struct {
	links map[string]string
	files map[string]Entry
}

func newPluginTree(entries []Entry) pluginTree {
	t := pluginTree{links: map[string]string{}, files: map[string]Entry{}}
	for _, e := range entries {
		if e.Mode == 0120000 {
			target, err := linkTarget(e)
			if err == nil {
				t.links[fold(e.Path)] = target
			}
			continue
		}
		t.files[fold(e.Path)] = e
	}
	return t
}

func (t pluginTree) read(e Entry) ([]byte, error) {
	if e.length() > maxPluginManifest {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrPlugin, e.Path, maxPluginManifest)
	}
	r, err := e.open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(io.LimitReader(r, maxPluginManifest+1))
}

// resolve follows symlinks inside the tree and returns the cleaned final
// path. It refuses anything that is absolute or climbs out of the tree at any
// step, directly or through a link.
func (t pluginTree) resolve(p string) (string, error) {
	bad := func() (string, error) { return "", fmt.Errorf("%w: path %q is outside the plugin tree", ErrPlugin, p) }
	if p == "" || len(p) > 4096 || strings.ContainsAny(p, "\\\x00:") || strings.HasPrefix(p, "/") {
		return bad()
	}
	pending := strings.Split(p, "/")
	var stack []string
	steps := 0
	for len(pending) > 0 {
		c := pending[0]
		pending = pending[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return bad()
			}
			stack = stack[:len(stack)-1]
			continue
		}
		stack = append(stack, c)
		if next, ok := t.links[fold(strings.Join(stack, "/"))]; ok {
			steps++
			if steps > 40 {
				return bad()
			}
			stack = stack[:len(stack)-1]
			pending = append(strings.Split(next, "/"), pending...)
		}
	}
	return strings.Join(stack, "/"), nil
}

// rootRefs validates every PluginRootVar-relative path inside s.
func (t pluginTree) rootRefs(s string) error {
	for rest := s; ; {
		i := strings.Index(rest, PluginRootVar)
		if i < 0 {
			return nil
		}
		rest = rest[i+len(PluginRootVar):]
		end := strings.IndexAny(rest, " \t\r\n\"'`;|&()<>")
		if end < 0 {
			end = len(rest)
		}
		token := rest[:end]
		if token != "" {
			if !strings.HasPrefix(token, "/") {
				// ${CLAUDE_PLUGIN_ROOT}foo is not a path inside the tree.
				return fmt.Errorf("%w: path %q is outside the plugin tree", ErrPlugin, PluginRootVar+token)
			}
			if _, err := t.resolve(strings.TrimPrefix(token, "/")); err != nil {
				return err
			}
		}
	}
}

func (t pluginTree) walkStrings(v any) error {
	switch x := v.(type) {
	case string:
		return t.rootRefs(x)
	case []any:
		for _, e := range x {
			if err := t.walkStrings(e); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, e := range x {
			if err := t.walkStrings(e); err != nil {
				return err
			}
		}
	}
	return nil
}

func emptyRaw(raw json.RawMessage) bool {
	switch s := strings.TrimSpace(string(raw)); s {
	case "", "null", `""`, "[]", "{}":
		return true
	}
	return false
}

// declaredPaths collects the paths a content field names: a string, a list,
// or an object whose entries give a "source".
func declaredPaths(key string, v any) ([]string, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case string:
		return []string{x}, nil
	case []any:
		var out []string
		for _, e := range x {
			p, err := declaredPaths(key, e)
			if err != nil {
				return nil, err
			}
			out = append(out, p...)
		}
		return out, nil
	case map[string]any:
		var out []string
		if s, ok := x["source"]; ok {
			p, err := declaredPaths(key, s)
			if err != nil {
				return nil, err
			}
			return p, nil
		}
		for _, name := range sortedKeys(x) {
			if obj, ok := x[name].(map[string]any); ok {
				if s, ok := obj["source"]; ok {
					p, err := declaredPaths(key, s)
					if err != nil {
						return nil, err
					}
					out = append(out, p...)
				}
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: %q must be a path, a list of paths, or an object with a source", ErrPlugin, key)
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func inspectPlugin(entries []Entry) (PluginReport, error) {
	t := newPluginTree(entries)
	manifest, ok := t.files[fold(PluginManifestPath)]
	if !ok {
		return PluginReport{}, fmt.Errorf("%w: missing plugin manifest %s", ErrPlugin, PluginManifestPath)
	}
	data, err := t.read(manifest)
	if err != nil {
		return PluginReport{}, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), &fields); err != nil || fields == nil {
		return PluginReport{}, fmt.Errorf("%w: unparseable plugin manifest %s: must be a JSON object", ErrPlugin, PluginManifestPath)
	}
	decode := func(key string) (any, error) {
		var v any
		if err := json.Unmarshal(fields[key], &v); err != nil {
			return nil, fmt.Errorf("%w: unparseable %q in %s", ErrPlugin, key, PluginManifestPath)
		}
		return v, nil
	}
	var report PluginReport
	for _, key := range pluginPathKeys {
		if _, present := fields[key]; !present {
			continue
		}
		v, err := decode(key)
		if err != nil {
			return PluginReport{}, err
		}
		paths, err := declaredPaths(key, v)
		if err != nil {
			return PluginReport{}, err
		}
		for _, p := range paths {
			if _, err := t.resolve(p); err != nil {
				return PluginReport{}, fmt.Errorf("%w (declared by %q)", err, key)
			}
		}
	}
	for _, key := range pluginExecKeys {
		raw, present := fields[key]
		if !present {
			continue
		}
		v, err := decode(key)
		if err != nil {
			return PluginReport{}, err
		}
		if emptyRaw(raw) {
			continue
		}
		if err := t.execField(key, v); err != nil {
			return PluginReport{}, err
		}
		report.Executables = append(report.Executables, key)
	}
	for _, p := range pluginExecDefaults {
		resolved, err := t.resolve(p)
		if err != nil {
			continue
		}
		if e, ok := t.files[fold(resolved)]; ok {
			if err := t.fileRootRefs(e); err != nil {
				return PluginReport{}, err
			}
			if !slices.Contains(report.Executables, p) {
				report.Executables = append(report.Executables, p)
			}
		}
	}
	report.Executable = len(report.Executables) > 0
	return report, nil
}

// execField validates a hooks or tool server field: paths to definition
// files, inline definitions, or a list mixing both.
func (t pluginTree) execField(key string, v any) error {
	switch x := v.(type) {
	case string:
		resolved, err := t.resolve(x)
		if err != nil {
			return fmt.Errorf("%w (declared by %q)", err, key)
		}
		if e, ok := t.files[fold(resolved)]; ok {
			return t.fileRootRefs(e)
		}
		return nil
	case []any:
		for _, e := range x {
			if err := t.execField(key, e); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		return t.walkStrings(x)
	}
	return fmt.Errorf("%w: %q must be a path, a list, or an inline object", ErrPlugin, key)
}

func (t pluginTree) fileRootRefs(e Entry) error {
	data, err := t.read(e)
	if err != nil {
		return err
	}
	return t.rootRefs(string(data))
}
