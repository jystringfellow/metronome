package flow

import (
	"errors"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/githubapp"
)

// DispatcherLinkTemplates optionally supplies links for file-defined dispatchers.
type DispatcherLinkTemplates interface {
	FileDispatcherLinkTemplate(workstream, name string) string
}

func linkText(raw string) bool {
	return utf8.ValidString(raw) && !strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) })
}

func linkOrigin(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	ip, _ := netip.ParseAddr(host)
	return host != "" && u.User == nil && (u.Scheme == "https" || u.Scheme == "http" && (host == "localhost" || ip.IsLoopback()))
}

// linkPlaceholders scans once so values containing braces are never re-expanded.
func linkPlaceholders(raw string, value func(string) string) (string, bool) {
	var out strings.Builder
	for len(raw) > 0 {
		i := strings.IndexAny(raw, "{}")
		if i < 0 {
			out.WriteString(raw)
			break
		}
		out.WriteString(raw[:i])
		raw = raw[i:]
		end := strings.IndexByte(raw, '}')
		if raw[0] != '{' || end < 0 {
			return "", false
		}
		key := raw[1:end]
		if key != "task" && key != "run" && key != "slice" {
			return "", false
		}
		out.WriteString(value(key))
		raw = raw[end+1:]
	}
	return out.String(), true
}

func staticLink(raw string) (*url.URL, bool) {
	// Braces must follow the entire authority, even when no path is present.
	scheme := strings.Index(raw, "://")
	if scheme < 0 {
		return nil, false
	}
	authorityEnd := len(raw)
	if i := strings.IndexAny(raw[scheme+3:], "/?"); i >= 0 {
		authorityEnd = scheme + 3 + i
	}
	if strings.ContainsAny(raw[:authorityEnd], "{}") {
		return nil, false
	}
	replaced, ok := linkPlaceholders(raw, func(string) string { return "x" })
	if !ok {
		return nil, false
	}
	u, err := url.Parse(replaced)
	return u, err == nil
}

// ValidateLinkTemplate validates static URL syntax without returning operator input.
func ValidateLinkTemplate(raw string) error {
	if raw == "" {
		return nil
	}
	invalid := errors.New("invalid link template")
	if !linkText(raw) || strings.Contains(raw, "#") {
		return invalid
	}
	u, ok := staticLink(raw)
	if !ok || !linkOrigin(u) || u.ForceQuery {
		return invalid
	}
	escaped := strings.ToLower(u.EscapedPath())
	if strings.Contains(escaped, "%2f") || strings.Contains(escaped, "%25") || strings.Contains(u.Path, "//") || strings.ContainsAny(u.Path, "\\?#;") || !utf8.ValidString(u.Path) || strings.ContainsFunc(u.Path, unicode.IsControl) {
		return invalid
	}
	for _, segment := range strings.Split(u.Path, "/") {
		if segment == "." || segment == ".." {
			return invalid
		}
	}
	return nil
}

func safeLinkValue(cfg Config, value string) bool {
	return !HoldsRunToken(value) && githubapp.Redact(value) == value && (cfg.SafeIdentity == nil || cfg.SafeIdentity(value)) &&
		!strings.Contains(value, filepath.Join(filepath.Clean(os.TempDir()), "metronome-run-")) && !strings.Contains(value, "/tmp/metronome-run-")
}

// RemoteRunURL builds a board-only link from recorded task attribution. Failure
// omits the link; private status commands are never used as link input.
func (s *State) RemoteRunURL(cfg Config, run *Run) string {
	if run == nil || run.Closed || run.RemoteTask == "" || run.Dispatcher == nil {
		return ""
	}
	ref := run.Dispatcher
	var template string
	switch ref.Origin {
	case "stored":
		ws := s.Workstreams[ref.Workstream]
		if ws == nil {
			return ""
		}
		dispatcher := ws.Dispatchers[ref.Name]
		if dispatcher == nil || dispatcher.Revision != ref.Revision {
			return ""
		}
		template = dispatcher.LinkTemplate
	case "config":
		if ref.Revision != 0 {
			return ""
		}
		if links, ok := cfg.Loops.(DispatcherLinkTemplates); ok {
			template = links.FileDispatcherLinkTemplate(ref.Workstream, ref.Name)
		}
	default:
		return ""
	}
	if template == "" || ValidateLinkTemplate(template) != nil || strings.Contains(template, "{slice}") && run.SliceID == "" || !safeLinkValue(cfg, run.RemoteTask) || !safeLinkValue(cfg, template) {
		return ""
	}
	expected, _ := staticLink(template)
	value := func(key string) string {
		switch key {
		case "task":
			return run.RemoteTask
		case "run":
			return run.ID
		default:
			return run.SliceID
		}
	}
	path, query, hasQuery := strings.Cut(template, "?")
	expanded, _ := linkPlaceholders(path, func(key string) string { return url.PathEscape(value(key)) })
	if hasQuery {
		expandedQuery, _ := linkPlaceholders(query, func(key string) string { return strings.ReplaceAll(url.QueryEscape(value(key)), "+", "%20") })
		expanded += "?" + expandedQuery
	}
	u, err := url.Parse(expanded)
	if err != nil || !linkOrigin(u) || u.Scheme != expected.Scheme || u.Host != expected.Host || u.Fragment != "" || strings.Contains(expanded, "#") || !linkText(expanded) || !safeLinkValue(cfg, expanded) {
		return ""
	}
	// Decode each segment once to catch encoded dots assembled with values.
	// Splitting before decoding preserves escaped task slashes as segment data.
	for _, segment := range strings.Split(u.EscapedPath(), "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == "." || decoded == ".." {
			return ""
		}
	}
	return expanded
}
