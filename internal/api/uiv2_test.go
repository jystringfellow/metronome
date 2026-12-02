package api_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"regexp"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

const originalBoardCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

var pageNonce = regexp.MustCompile(`'nonce-([A-Za-z0-9+/_-]+)'`)

func uiV2Engine(t *testing.T) (*flow.Engine, *store.Memory) {
	t.Helper()
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	return eng, storage
}

func uiV2File(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func uiV2AssetPaths(t *testing.T) []string {
	t.Helper()
	var paths []string
	err := fs.WalkDir(os.DirFS("."), "ui-v2/assets", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			paths = append(paths, "/"+name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestUIV2Page(t *testing.T) {
	server := testServer(t, store.NewMemory())
	for _, target := range []string{"/ui-v2/", "/ui-v2/items/I1"} {
		resp, body := request(t, server, http.MethodGet, target)
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/html; charset=utf-8" {
			t.Fatalf("GET %s: %d %v", target, resp.StatusCode, resp.Header)
		}
		for _, marker := range []string{`<div id="root">`, `<script type="module" crossorigin src="/ui-v2/assets/`} {
			if !bytes.Contains(body, []byte(marker)) {
				t.Errorf("%s: missing %s", target, marker)
			}
		}
		for _, banned := range []string{"<form", "<select", "<textarea", "<style", "://"} {
			if strings.Contains(strings.ToLower(string(body)), banned) {
				t.Errorf("%s: contains %s", target, banned)
			}
		}
		resp, body = request(t, server, http.MethodHead, target)
		if resp.StatusCode != 200 || len(body) != 0 {
			t.Errorf("HEAD %s: %d with %d bytes", target, resp.StatusCode, len(body))
		}
	}
	eng, _ := uiV2Engine(t)
	for _, query := range []string{"", "?workstream=x"} {
		rec := httptest.NewRecorder()
		api.Handler(eng).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui-v2"+query, nil))
		if rec.Code != 301 || rec.Header().Get("Location") != "/ui-v2/"+query {
			t.Errorf("redirect: %d %v", rec.Code, rec.Header())
		}
	}
	seen := map[string]bool{}
	types := map[string]string{".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".svg": "image/svg+xml"}
	for _, target := range uiV2AssetPaths(t) {
		seen[target] = true
		resp, body := request(t, server, http.MethodGet, target)
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != types[path.Ext(target)] ||
			resp.Header.Get("Cache-Control") != "no-cache" || resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
			!bytes.Equal(body, uiV2File(t, target[1:])) {
			t.Errorf("%s: %d %v", target, resp.StatusCode, resp.Header)
		}
	}
	if !seen["/ui-v2/assets/index.js"] || !seen["/ui-v2/assets/index.css"] {
		t.Fatal("missing required bundle assets")
	}
	for _, target := range []string{"/ui-v2/assets/x", "/ui-v2/items/", "/ui-v2/items/I1/extra", "/ui-v2/other"} {
		if resp, _ := request(t, server, http.MethodGet, target); resp.StatusCode != 404 {
			t.Errorf("%s: got %d, want 404", target, resp.StatusCode)
		}
	}
}

func TestUIV2PageCSP(t *testing.T) {
	server := testServer(t, store.NewMemory())
	root, _ := request(t, server, http.MethodGet, "/")
	if root.Header.Get("Content-Security-Policy") != originalBoardCSP {
		t.Fatalf("legacy CSP changed: %v", root.Header)
	}
	previous := ""
	for range 2 {
		resp, body := request(t, server, http.MethodGet, "/ui-v2/")
		csp := resp.Header.Get("Content-Security-Policy")
		match := pageNonce.FindStringSubmatch(csp)
		if match == nil || match[1] == previous {
			t.Fatalf("missing or reused nonce: %s", csp)
		}
		nonce := match[1]
		if csp != strings.Replace(originalBoardCSP, "style-src 'self'", "style-src 'self' 'nonce-"+nonce+"'", 1) ||
			resp.Header.Get("Cache-Control") != "no-store" ||
			!bytes.Contains(body, []byte(`<meta name="csp-nonce" content="`+nonce+`">`)) || bytes.Contains(body, []byte("METRONOME_STYLE_NONCE")) {
			t.Fatalf("wrong page CSP, cache or nonce: %v", resp.Header)
		}
		previous = nonce
	}
}

func uiV2Brand() *brand.Assets {
	logo := &brand.Image{Type: "image/svg+xml", Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20 20"><circle cx="10" cy="10" r="9"/></svg>`)}
	return &brand.Assets{Name: `Acme <Delivery> & "Co"`, Logo: logo, LogoDark: logo, ShowMark: true, Favicon: logo}
}

func TestUIV2Branding(t *testing.T) {
	eng, storage := uiV2Engine(t)
	for _, fixture := range []struct {
		name                    string
		assets                  *brand.Assets
		mark, powered, darkLogo bool
	}{
		{"default", nil, true, false, false},
		{"full", uiV2Brand(), true, true, true},
		{"mark", &brand.Assets{Name: "Acme", ShowMark: true}, true, false, false},
		{"no mark", &brand.Assets{Name: "Acme"}, false, false, false},
		{"logo only", &brand.Assets{Name: "Acme", Logo: uiV2Brand().Logo}, false, false, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			if fixture.powered {
				fixture.assets.Theme = []byte(":root { --accent: red; }")
			}
			svc := api.NewService()
			svc.Brand(fixture.assets)
			svc.Ready(eng, storage)
			rec := httptest.NewRecorder()
			svc.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui-v2/", nil))
			body := rec.Body.String()
			if rec.Code != 200 || strings.Contains(body, `class="mark"`) != fixture.mark ||
				strings.Contains(body, "Powered by ") != fixture.powered || strings.Contains(body, `<source srcset="/brand/logo-dark"`) != fixture.darkLogo {
				t.Fatalf("unexpected branding: %s", body)
			}
			markers := []string{`<title>Acme</title>`, `content="Acme"`}
			if fixture.assets == nil {
				markers = []string{`<title>Metronome</title>`, `content="Metronome"`, `href="/favicon.svg"`}
				if strings.Contains(body, "/brand/") {
					t.Fatal("default page links to hosted assets")
				}
			} else if fixture.powered {
				const escaped = `Acme &lt;Delivery&gt; &amp; &#34;Co&#34;`
				markers = []string{`<title>` + escaped + `</title>`, `name="application-name" content="` + escaped + `"`,
					`href="/brand/favicon" type="image/svg+xml"`, `<img class="brand-logo" src="/brand/logo"`}
				built := strings.Index(body, `href="/ui-v2/assets/index.css"`)
				if built < 0 || strings.Index(body, `href="/brand/theme.css"`) <= built || strings.Contains(body, fixture.assets.Name) {
					t.Fatal("bad theme order or raw brand name")
				}
			}
			for _, marker := range markers {
				if !strings.Contains(body, marker) {
					t.Errorf("missing %s", marker)
				}
			}
		})
	}
}

func uiV2ThemeDefaults(t *testing.T, file string) (light, dark map[string]string) {
	t.Helper()
	declaration := regexp.MustCompile(`(--[a-z0-9-]+):\s*([^;]+);`)
	read := func(block string) map[string]string {
		props := map[string]string{}
		for _, match := range declaration.FindAllStringSubmatch(block, -1) {
			props[match[1]] = strings.TrimSpace(match[2])
		}
		return props
	}
	before, after, found := strings.Cut(string(uiV2File(t, file)), "@media (prefers-color-scheme: dark)")
	if !found {
		t.Fatalf("no dark theme in %s", file)
	}
	light, dark = read(before), read(strings.SplitN(after, "}", 2)[0])
	return light, dark
}

func TestUIV2ThemeDefaults(t *testing.T) {
	legacyLight, legacyDark := uiV2ThemeDefaults(t, "web/board.css")
	for _, name := range []string{"--info", "--info-bg"} {
		legacyDark[name] = legacyLight[name]
	}
	light, dark := uiV2ThemeDefaults(t, "../../ui/src/theme-defaults.css")
	_, table, _ := strings.Cut(string(uiV2File(t, "../../docs/theming.md")), "| Group | Supported custom properties |")
	table, _, _ = strings.Cut(table, "\n\n")
	properties := regexp.MustCompile("`(--[a-z0-9-]+)`").FindAllStringSubmatch(table, -1)
	if len(properties) != 24 {
		t.Fatalf("theme table lists %d properties, want 24", len(properties))
	}
	for _, property := range properties {
		name := property[1]
		if light[name] == "" || light[name] != legacyLight[name] || dark[name] != legacyDark[name] {
			t.Errorf("%s: light %q vs %q, dark %q vs %q", name, light[name], legacyLight[name], dark[name], legacyDark[name])
		}
	}
}

func TestUIV2Dependencies(t *testing.T) {
	var manifest struct {
		Dependencies, DevDependencies, Engines map[string]string
	}
	if err := json.Unmarshal(uiV2File(t, "../../ui/package.json"), &manifest); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"react", "react-dom", "@mui/material", "@emotion/react", "@emotion/styled", "@emotion/cache"} {
		if manifest.Dependencies[name] == "" {
			t.Errorf("missing runtime dependency: %s", name)
		}
		delete(manifest.Dependencies, name)
	}
	delete(manifest.Dependencies, "@mui/icons-material")
	if len(manifest.Dependencies) != 0 {
		t.Errorf("extra runtime dependencies: %v", manifest.Dependencies)
	}
	for name := range manifest.DevDependencies {
		if name != "vite" && name != "@vitejs/plugin-react" && name != "typescript" && !strings.HasPrefix(name, "@types/") {
			t.Errorf("not build tooling: %s", name)
		}
	}
	pin := strings.TrimSpace(string(uiV2File(t, "../../ui/.nvmrc")))
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(pin) || manifest.Engines["node"] != pin {
		t.Errorf("Node is not pinned consistently: %q vs %q", pin, manifest.Engines["node"])
	}
	if !json.Valid(uiV2File(t, "../../ui/package-lock.json")) {
		t.Error("invalid lockfile")
	}
}

func TestUIV2RoutesUnchanged(t *testing.T) {
	eng, _ := uiV2Engine(t)
	for _, fixture := range []struct{ target, content, body string }{
		{"/v1/whoami", "application/json", "{\"actor\":\"pat\",\"issuer\":\"\",\"subject\":\"\",\"authenticated\":false}\n"},
		{"/v1/workstreams/default/owners", "application/json", "{\"owners\":[]}\n"},
		{"/v1/workstreams/default/sources", "application/json", "[]\n"},
		{"/", "text/html; charset=utf-8", string(uiV2File(t, "web/index.html"))},
	} {
		req := httptest.NewRequest(http.MethodGet, fixture.target, nil)
		req.Header.Set(api.HeaderActor, "pat")
		rec := httptest.NewRecorder()
		api.Handler(eng).ServeHTTP(rec, req)
		if rec.Code != 200 || rec.Header().Get("Content-Type") != fixture.content || rec.Body.String() != fixture.body {
			t.Errorf("%s: %d %v %s", fixture.target, rec.Code, rec.Header(), rec.Body)
		}
	}
}
