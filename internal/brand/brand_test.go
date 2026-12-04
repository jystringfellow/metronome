package brand

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/validation"
)

func TestCheckBrandAssetsIndependently(t *testing.T) {
	config := &Config{Logo: "invalid\npath", LogoDark: "missing.svg", Favicon: "missing.png", Theme: "missing.css"}
	issues := &validation.Issues{All: true}
	config.Check(issues)
	if assets := LoadWith(config, t.TempDir(), issues.Scope("instance", "")); assets != nil {
		t.Fatal("invalid assets were loaded")
	}
	var paths []string
	for _, issue := range issues.List {
		paths = append(paths, issue.Path)
	}
	if !slices.Equal(paths, []string{"branding.logo", "instance.branding.logo_dark", "instance.branding.favicon", "instance.branding.theme"}) {
		t.Fatalf("paths = %v", paths)
	}
}

const svg = `<svg xmlns="http://www.w3.org/2000/svg"><path d="M0 0h8v8z"/></svg>`

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	if assets, err := Load(nil, dir); assets != nil || err != nil {
		t.Fatalf("default load: %+v, %v", assets, err)
	}
	doc, err := os.ReadFile("../../docs/theming.md")
	if err != nil {
		t.Fatal(err)
	}
	_, after, found := strings.Cut(string(doc), "```css\n")
	example, _, closed := strings.Cut(after, "```")
	if !found || !closed {
		t.Fatal("missing example theme")
	}
	css := example + `:root { background-image: URL('/brand/logo'); }`
	var raster bytes.Buffer
	if err := png.Encode(&raster, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	webp := "RIFF\x10\x00\x00\x00WEBPVP8L\x05\x00\x00\x00\x2f\x00\x00\x00\x00\x00"
	for name, body := range map[string]string{"logo.SVG": svg, "dark.webp": webp, "icon.png": raster.String(), "theme.css": css} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("logo.SVG", filepath.Join(dir, "light.svg")); err != nil {
		t.Fatal(err)
	}
	assets, err := Load(&Config{Logo: "light.svg", LogoDark: "dark.webp", Favicon: filepath.Join(dir, "icon.png"), Theme: "theme.css"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if assets.Name != "Metronome" || !assets.ShowMark || string(assets.Theme) != css {
		t.Fatalf("branding: %+v", assets)
	}
	for _, tt := range []struct {
		image       *Image
		media, body string
	}{{assets.Logo, "image/svg+xml", svg}, {assets.LogoDark, "image/webp", webp}, {assets.Favicon, "image/png", raster.String()}} {
		if tt.image == nil || tt.image.Type != tt.media || string(tt.image.Data) != tt.body {
			t.Errorf("want %s, got %+v", tt.media, tt.image)
		}
	}
}

func TestInvalidAssets(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "directory.svg"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, body, message string }{
		{"missing.svg", "", "no such file"},
		{"directory.svg", "", "regular file"},
		{"empty.png", "", "empty"},
		{"large.svg", strings.Repeat("x", 256<<10+1), "256 KiB"},
		{"large.css", strings.Repeat("x", 64<<10+1), "64 KiB"},
		{"wrong.svg", "\x89PNG\r\n\x1a\n", "SVG"},
		{"wrong.png", svg, "image/png"},
		{"wrong.webp", "RIFF\x10\x00\x00\x00WAVE", "image/webp"},
		{"wrong.gif", "", ".svg, .png or .webp"},
		{"no-namespace.svg", `<svg/>`, "SVG namespace"},
		{"malformed.svg", strings.TrimSuffix(svg, "</svg>"), "well-formed"},
		{"multiple.svg", svg + svg, "single SVG root"},
		{"doctype.svg", `<!DOCTYPE svg>` + svg, "DOCTYPE"},
		{"import.css", `@IMPORT "/brand/theme.css";`, "@import"},
		{"absolute.css", `a { background: URL("https://example.com/image.png"); }`, "same-origin"},
		{"protocol-relative.css", `a { background: url(//example.com/icon.png); }`, "same-origin"},
		{"newline.css", "a { background: url('/\t/example.com/icon.png'); }", "same-origin"},
		{"quoted-comment.css", `a{content:"/*";background:url("https://example.com/icon.png");content:"*/"}`, "same-origin"},
		{"escape.css", `a { background: \75 rl(//example.com/icon.png); }`, "backslash"},
		{"utf8.css", "a{\xff}", "UTF-8"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name != "missing.svg" && tt.name != "directory.svg" {
				if err := os.WriteFile(filepath.Join(dir, tt.name), []byte(tt.body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := &Config{Logo: tt.name}
			field := "logo"
			if filepath.Ext(tt.name) == ".css" {
				cfg.Logo, cfg.Theme, field = "", tt.name, "theme"
			}
			if _, err := Load(cfg, dir); err == nil || !strings.Contains(err.Error(), "branding "+field+` "`+tt.name+`"`) ||
				!strings.Contains(err.Error(), tt.message) {
				t.Fatalf("want %q, got %v", tt.message, err)
			}
		})
	}
}
