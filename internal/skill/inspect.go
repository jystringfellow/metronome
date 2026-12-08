package skill

import (
	"bytes"
	"encoding/binary"
	"io"
	"path"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Extensions includes build and binary artifacts as well as common interpreters.
const Extensions = ".py .pyw .pyc .sh .bash .zsh .fish .js .jsx .mjs .cjs .ts .tsx .rb .ps1 .psm1 .psd1 .bat .cmd .com .jar .class .exe .dll .so .dylib .wasm .pl .pm .php .lua .r .vbs .vbe .wsf .msi .scr .app .deb .rpm .bin"

func script(p string, mode uint32, b []byte) bool {
	p = strings.ToLower(p)
	base := path.Base(p)
	if mode&0111 != 0 && mode != 0120000 {
		return true
	}
	if strings.Contains("/"+p, "/scripts/") || strings.Contains(" "+Extensions+" ", " "+path.Ext(p)+" ") && path.Ext(p) != "" {
		return true
	}
	if base == "makefile" || base == "gnumakefile" || base == "package.json" || base == ".claude.json" || base == ".codex.toml" || base == "opencode.json" || base == ".mcp.json" || base == "mcp.json" || base == "mcp.yaml" || base == "mcp.yml" {
		return true
	}
	for _, dir := range []string{".claude/", ".codex/", ".gemini/", ".cursor/", ".vscode/", ".github/hooks/", ".agent/", ".agents/", ".kiro/", ".continue/", ".roo/", ".opencode/"} {
		if strings.Contains("/"+p, "/"+dir) && (strings.Contains(p, "hook") || strings.Contains(base, "settings") || strings.Contains(base, "config") || strings.Contains(base, "mcp")) {
			return true
		}
	}
	b = bytes.TrimPrefix(b, []byte{0xef, 0xbb, 0xbf})
	if bytes.HasPrefix(b, []byte("#!")) || bytes.HasPrefix(b, []byte{0x7f, 'E', 'L', 'F'}) || bytes.HasPrefix(b, []byte("MZ")) {
		return true
	}
	if len(b) >= 4 {
		switch binary.BigEndian.Uint32(b) {
		case 0xfeedface, 0xcefaedfe, 0xfeedfacf, 0xcffaedfe, 0xcafebabe, 0xbebafeca, 0xcafebabf, 0xbfbafeca:
			return true
		}
	}
	return false
}
func inspect(entries []Entry) ([]string, []Warning, error) {
	var scripts []string
	var warnings []Warning
	for _, e := range entries {
		r, err := e.open()
		if err != nil {
			return nil, nil, err
		}
		b, err := io.ReadAll(io.LimitReader(r, 4096))
		r.Close()
		if err != nil {
			return nil, nil, err
		}
		if script(e.Path, e.Mode, b) {
			scripts = append(scripts, e.Path)
		}
		if e.Path == "SKILL.md" && e.Mode != 0120000 {
			r, err = e.open()
			if err != nil {
				return nil, nil, err
			}
			data, err := io.ReadAll(r)
			r.Close()
			if err != nil {
				return nil, nil, err
			}
			warnings = guidance(data)
		}
	}
	return scripts, warnings, nil
}
func guidance(data []byte) []Warning {
	body := data
	var meta struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	if front, rest, ok := frontMatter(data); ok {
		if err := yaml.Unmarshal(front, &meta); err != nil {
			meta.Name = ""
			meta.Description = ""
		}
		body = rest
	}
	var out []Warning
	add := func(field, msg string) { out = append(out, Warning{field, msg}) }
	lines := bytes.Count(body, []byte{'\n'})
	if len(body) > 0 && body[len(body)-1] != '\n' {
		lines++
	}
	if lines > 500 {
		add("body", "SKILL.md body exceeds 500 lines")
	}
	if (len(body)+3)/4 > 5000 {
		add("body", "SKILL.md body exceeds 5000 estimated tokens (ceil(bytes/4))")
	}
	if utf8.RuneCountInString(meta.Name) > 64 {
		add("name", "skill name exceeds 64 characters")
	}
	if utf8.RuneCountInString(meta.Description) > 1024 {
		add("description", "skill description exceeds 1024 characters")
	}
	return out
}

func frontMatter(data []byte) ([]byte, []byte, bool) {
	start := 0
	if bytes.HasPrefix(data, []byte("---\n")) {
		start = 4
	} else if bytes.HasPrefix(data, []byte("---\r\n")) {
		start = 5
	} else {
		return nil, data, false
	}
	for offset := start; offset < len(data); {
		end := bytes.IndexByte(data[offset:], '\n')
		next := len(data)
		if end < 0 {
			end = len(data)
		} else {
			end += offset
			next = end + 1
		}
		if bytes.Equal(bytes.TrimSuffix(data[offset:end], []byte{'\r'}), []byte("---")) {
			return data[start:offset], data[next:], true
		}
		offset = next
	}
	return nil, data, false
}
