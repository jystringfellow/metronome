package brand

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/validation"
)

type Config struct {
	Name              *string `json:"name,omitempty"`
	Logo              string  `json:"logo,omitempty"`
	LogoDark          string  `json:"logo_dark,omitempty"`
	Favicon           string  `json:"favicon,omitempty"`
	Theme             string  `json:"theme,omitempty"`
	ShowMetronomeMark *bool   `json:"show_metronome_mark,omitempty"`
}

func (b *Config) UnmarshalJSON(data []byte) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("branding must be valid UTF-8")
	}
	type fields Config
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*fields)(b))
}

func (b Config) ShowMark() bool {
	return b.ShowMetronomeMark == nil || *b.ShowMetronomeMark
}

func (b Config) Validate() error {
	issues := &validation.Issues{}
	b.Check(issues)
	return issues.First()
}

func (b Config) Check(issues *validation.Issues) {
	if b.Name != nil {
		name := *b.Name
		if name == "" || utf8.RuneCountInString(name) > 64 {
			if issues.Add("branding.name", fmt.Errorf("branding name must be 1 to 64 characters")) {
				return
			}
		}
		if name != strings.TrimSpace(name) || !utf8.ValidString(name) || strings.ContainsFunc(name, func(r rune) bool {
			return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
		}) {
			if issues.Add("branding.name", fmt.Errorf("branding name must be trimmed and contain no control or format characters")) {
				return
			}
		}
	}
	if b.LogoDark != "" && b.Logo == "" {
		if issues.Add("branding.logo_dark", fmt.Errorf("branding logo_dark requires logo")) {
			return
		}
	}
	for _, field := range []struct{ name, path string }{
		{"logo", b.Logo}, {"logo_dark", b.LogoDark}, {"favicon", b.Favicon}, {"theme", b.Theme},
	} {
		if strings.ContainsFunc(field.path, unicode.IsControl) {
			if issues.Add("branding."+field.name, fmt.Errorf("branding %s: path contains control characters", field.name)) {
				return
			}
		}
	}
}
