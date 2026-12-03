package api_test

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func checkLegacyBoard(t *testing.T, response boardResponse, board api.Board) {
	t.Helper()
	type previousBoard struct {
		ReleaseRuns  []flow.Run             `json:"release_runs,omitempty"`
		PlanRuns     []flow.Run             `json:"plan_runs,omitempty"`
		LeaseSeconds int64                  `json:"lease_seconds"`
		Workstreams  []flow.WorkstreamView  `json:"workstreams"`
		Limits       flow.Limits            `json:"limits"`
		Usage        flow.Usage             `json:"usage"`
		Items        []flow.Item            `json:"items"`
		Slices       []flow.Slice           `json:"slices"`
		Runs         []flow.Run             `json:"runs"`
		Flags        []flow.Flag            `json:"flags"`
		Loops        []supervise.LoopStatus `json:"loops"`
		LoopsSince   *time.Time             `json:"loops_since,omitempty"`
	}
	previous := boardDecode[previousBoard](t, response)
	if len(previous.Items) != 1 || !reflect.DeepEqual(previous.Items, board.Items) {
		t.Fatal("legacy board decoder did not receive identical items")
	}
}

const boardPageCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

var pageNonce = regexp.MustCompile(`'nonce-([A-Za-z0-9+/_-]+)'`)

func TestBoardRedirects(t *testing.T) {
	eng, storage := boardEngine(t)
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}})
	svc.Ready(eng, storage)
	for _, handler := range []struct {
		name string
		http.Handler
		missing int
	}{{"auth off", api.Handler(eng), 404}, {"OIDC", svc, 401}} {
		t.Run(handler.name, func(t *testing.T) {
			for _, fixture := range []struct {
				path, location string
				status         int
			}{
				{"/?workstream=W&item=X&label=L&filter=F", "/items/X?workstream=W&label=L&filter=F", 301},
				{"/?item=X", "/items/X", 301},
				{"/?item=a%20b&workstream=W", "/items/a%20b?workstream=W", 301},
				{"/?label=A+B&%69tem=X&item=Y&label=A%2bB&flag", "/items/X?label=A+B&label=A%2bB&flag", 301},
				{"/ui-v2", "/", 301},
				{"/ui-v2?workstream=W", "/?workstream=W", 301},
				{"/ui-v2/", "/", 301},
				{"/ui-v2/?workstream=W&label=L", "/?workstream=W&label=L", 301},
				{"/ui-v2/?", "/?", 301},
				{"/ui-v2/items/X", "/items/X", 301},
				{"/ui-v2/items/X?workstream=W&filter=F", "/items/X?workstream=W&filter=F", 301},
				{"/?workstream=W", "", 200},
				{"/?item=", "", 200},
				{"/?item=a/b", "", 200},
				{"/?item=..", "", 200},
				{"/ui-v2/assets/", "", handler.missing},
				{"/ui-v2/assets/index.js", "", handler.missing},
				{"/ui-v2/assets/index.css", "", handler.missing},
			} {
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					t.Run(fmt.Sprintf("%s %s", method, fixture.path), func(t *testing.T) {
						rec := httptest.NewRecorder()
						handler.ServeHTTP(rec, httptest.NewRequest(method, fixture.path, nil))
						if location := rec.Header().Get("Location"); rec.Code != fixture.status || location != fixture.location {
							t.Errorf("got %d Location %q, want %d Location %q", rec.Code, location, fixture.status, fixture.location)
						}
						if fixture.status == 200 && (rec.Header().Get("Content-Type") != "text/html; charset=utf-8" ||
							(method == http.MethodGet && !strings.Contains(rec.Body.String(), `<div id="root">`))) {
							t.Error("expected React page")
						}
					})
				}
			}
		})
	}
}

func boardEngine(t *testing.T) (*flow.Engine, *store.Memory) {
	t.Helper()
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	return eng, storage
}

func boardFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func boardAssetPaths(t *testing.T) []string {
	t.Helper()
	var paths []string
	err := fs.WalkDir(os.DirFS("."), "board/assets", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			paths = append(paths, strings.TrimPrefix(name, "board"))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func boardBrand() *brand.Assets {
	logo := &brand.Image{Type: "image/svg+xml", Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20 20"><circle cx="10" cy="10" r="9"/></svg>`)}
	return &brand.Assets{Name: `Acme <Delivery> & "Co"`, Logo: logo, LogoDark: logo, ShowMark: true, Favicon: logo}
}

func TestBoardBranding(t *testing.T) {
	eng, storage := boardEngine(t)
	for _, fixture := range []struct {
		name                    string
		assets                  *brand.Assets
		mark, powered, darkLogo bool
	}{
		{"default", nil, true, false, false},
		{"full", boardBrand(), true, true, true},
		{"mark", &brand.Assets{Name: "Acme", ShowMark: true}, true, false, false},
		{"no mark", &brand.Assets{Name: "Acme"}, false, false, false},
		{"logo only", &brand.Assets{Name: "Acme", Logo: boardBrand().Logo}, false, false, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			if fixture.powered {
				fixture.assets.Theme = []byte(":root { --accent: red; }")
			}
			svc := api.NewService()
			svc.Brand(fixture.assets)
			svc.Ready(eng, storage)
			rec := httptest.NewRecorder()
			svc.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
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
				built := strings.Index(body, `href="/assets/index.css"`)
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

func boardThemeDefaults(t *testing.T, file string) (light, dark map[string]string) {
	t.Helper()
	declaration := regexp.MustCompile(`(--[a-z0-9-]+):\s*([^;]+);`)
	read := func(block string) map[string]string {
		props := map[string]string{}
		for _, match := range declaration.FindAllStringSubmatch(block, -1) {
			props[match[1]] = strings.TrimSpace(match[2])
		}
		return props
	}
	before, after, found := strings.Cut(string(boardFile(t, file)), "@media (prefers-color-scheme: dark)")
	if !found {
		t.Fatalf("no dark theme in %s", file)
	}
	light, dark = read(before), read(strings.SplitN(after, "}", 2)[0])
	return light, dark
}

func TestBoardDependencies(t *testing.T) {
	var manifest struct {
		Dependencies, DevDependencies, Engines map[string]string
	}
	if err := json.Unmarshal(boardFile(t, "../../ui/package.json"), &manifest); err != nil {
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
	pin := strings.TrimSpace(string(boardFile(t, "../../ui/.nvmrc")))
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(pin) || manifest.Engines["node"] != pin {
		t.Errorf("Node is not pinned consistently: %q vs %q", pin, manifest.Engines["node"])
	}
	if !json.Valid(boardFile(t, "../../ui/package-lock.json")) {
		t.Error("invalid lockfile")
	}
}

func TestBoardRoutesUnchanged(t *testing.T) {
	eng, _ := boardEngine(t)
	for _, fixture := range []struct{ target, content, body string }{
		{"/v1/whoami", "application/json", "{\"actor\":\"pat\",\"issuer\":\"\",\"subject\":\"\",\"authenticated\":false}\n"},
		{"/v1/workstreams/default/owners", "application/json", "{\"owners\":[]}\n"},
		{"/v1/workstreams/default/sources", "application/json", "[]\n"},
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
