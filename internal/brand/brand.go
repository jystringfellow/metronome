package brand

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/validation"
)

type Image struct {
	Data []byte
	Type string
}

type Assets struct {
	Name                    string
	Logo, LogoDark, Favicon *Image
	Theme                   []byte
	ShowMark                bool
}

func Load(cfg *Config, dir string) (*Assets, error) {
	issues := &validation.Issues{}
	return LoadWith(cfg, dir, issues), issues.First()
}

func LoadWith(cfg *Config, dir string, issues *validation.Issues) *Assets {
	if cfg == nil {
		return nil
	}
	before := len(issues.List)
	assets := &Assets{Name: "Metronome", ShowMark: cfg.ShowMark()}
	if cfg.Name != nil {
		assets.Name = *cfg.Name
	}
	for _, file := range []struct {
		field, path string
		image       **Image
	}{
		{"logo", cfg.Logo, &assets.Logo},
		{"logo_dark", cfg.LogoDark, &assets.LogoDark},
		{"favicon", cfg.Favicon, &assets.Favicon},
		{"theme", cfg.Theme, nil},
	} {
		if file.path == "" || (issues.All && strings.ContainsFunc(file.path, unicode.IsControl)) {
			continue
		}
		path := file.path
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		var err error
		if file.image == nil {
			assets.Theme, err = loadTheme(path)
		} else {
			*file.image, err = loadImage(path)
		}
		if err != nil {
			if issues.Add("branding."+file.field, fmt.Errorf("branding %s %q: %w", file.field, file.path, err), "cannot load branding asset") {
				return nil
			}
		}
	}
	if len(issues.List) != before {
		return nil
	}
	return assets
}

func readFile(path string, limit int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("must be a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("file is empty")
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds the %d KiB limit", limit/1024)
	}
	return data, nil
}

func loadImage(path string) (*Image, error) {
	var contentType string
	switch strings.ToLower(filepath.Ext(path)) {
	case ".svg":
		contentType = "image/svg+xml"
	case ".png":
		contentType = "image/png"
	case ".webp":
		contentType = "image/webp"
	default:
		return nil, fmt.Errorf("expected a .svg, .png or .webp file")
	}
	data, err := readFile(path, 256<<10)
	if err != nil {
		return nil, err
	}
	if contentType == "image/svg+xml" {
		if err := validateSVG(data); err != nil {
			return nil, err
		}
	} else if http.DetectContentType(data) != contentType {
		return nil, fmt.Errorf("content does not match %s", contentType)
	}
	return &Image{Data: data, Type: contentType}, nil
}

func validateSVG(data []byte) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("SVG must be UTF-8")
	}
	decoder := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	depth, root := 0, false
	for {
		token, err := decoder.Token()
		if err == io.EOF && root && depth == 0 {
			return nil
		}
		if err != nil {
			return fmt.Errorf("expected a well-formed SVG: %w", err)
		}
		switch t := token.(type) {
		case xml.Directive:
			return fmt.Errorf("SVG directives (including DOCTYPE) are not allowed")
		case xml.StartElement:
			if depth == 0 {
				if root || t.Name.Local != "svg" || t.Name.Space != "http://www.w3.org/2000/svg" {
					return fmt.Errorf("expected a single SVG root in the SVG namespace")
				}
				root = true
			}
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.Trim(t, " \t\r\n")) != 0 {
				return fmt.Errorf("unexpected text outside the SVG root")
			}
		}
	}
}

var cssCommentOrString = regexp.MustCompile(`(?s)/\*.*?\*/|"[^"\r\n\f]*"|'[^'\r\n\f]*'`)

func loadTheme(path string) ([]byte, error) {
	if !strings.EqualFold(filepath.Ext(path), ".css") {
		return nil, fmt.Errorf("expected a .css file")
	}
	data, err := readFile(path, 64<<10)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) || bytes.ContainsRune(data, 0) {
		return nil, fmt.Errorf("CSS must be UTF-8 without NUL characters")
	}
	if bytes.ContainsRune(data, '\\') {
		return nil, fmt.Errorf("CSS backslash escapes are not allowed")
	}
	css := strings.ToLower(cssCommentOrString.ReplaceAllStringFunc(string(data), func(token string) string {
		if strings.HasPrefix(token, "/*") {
			return ""
		}
		return token
	}))
	if strings.Contains(css, "@import") {
		return nil, fmt.Errorf("CSS @import is not allowed")
	}
	for {
		_, rest, found := strings.Cut(css, "url(")
		if !found {
			return data, nil
		}
		arg, after, closed := strings.Cut(rest, ")")
		arg = strings.Trim(arg, " \t\r\n\f")
		if len(arg) >= 2 && (arg[0] == '"' || arg[0] == '\'') && arg[0] == arg[len(arg)-1] {
			arg = arg[1 : len(arg)-1]
		}
		if !closed || !strings.HasPrefix(arg, "/") || strings.HasPrefix(arg, "//") ||
			strings.ContainsAny(arg, `"'(`) || strings.ContainsFunc(arg, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}) {
			return nil, fmt.Errorf("CSS url() must use a same-origin path starting with one slash")
		}
		css = after
	}
}
