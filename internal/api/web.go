package api

import (
	"crypto/rand"
	"embed"
	"html"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/jystringfellow/metronome/internal/brand"
)

//go:embed web/favicon.svg
var webAssets embed.FS

const (
	boardCSP      = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	brandCSP      = "default-src 'none'; style-src 'unsafe-inline'; sandbox"
	brandLogo     = "/brand/logo"
	brandDarkLogo = "/brand/logo-dark"
	brandFavicon  = "/brand/favicon"
	brandTheme    = "/brand/theme.css"
)

func embeddedAsset(name string) []byte {
	data, err := webAssets.ReadFile("web/" + name)
	if err != nil {
		panic(err)
	}
	return data
}

func asset(name, contentType string) http.HandlerFunc {
	return staticAsset(embeddedAsset(name), contentType, "")
}

func staticAsset(data []byte, contentType, csp string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if csp != "" {
			w.Header().Set("Content-Security-Policy", csp)
		}
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	}
}

//go:embed board
var boardFiles embed.FS

var boardAssets = loadBoardAssets()

func loadBoardAssets() map[string]http.HandlerFunc {
	assets := make(map[string]http.HandlerFunc)
	types := map[string]string{".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".svg": "image/svg+xml"}
	err := fs.WalkDir(boardFiles, "board/assets", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		contentType, ok := types[path.Ext(name)]
		if !ok {
			panic("unknown board asset type: " + name)
		}
		assets[strings.TrimPrefix(name, "board")] = staticAsset(readBoardFile(name), contentType, "")
		return nil
	})
	if err != nil {
		panic(err)
	}
	return assets
}

func readBoardFile(name string) []byte {
	data, err := boardFiles.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return data
}

func registerBoard(mux *routeMux, assets *brand.Assets) {
	page := string(readBoardFile("board/index.html"))
	if assets != nil {
		page = brandedPage(page, assets)
		for _, route := range []struct {
			path  string
			image *brand.Image
		}{{brandLogo, assets.Logo}, {brandDarkLogo, assets.LogoDark}, {brandFavicon, assets.Favicon}} {
			if route.image != nil {
				mux.HandleFunc("GET "+route.path, staticAsset(route.image.Data, route.image.Type, brandCSP))
			}
		}
		if assets.Theme != nil {
			mux.HandleFunc("GET "+brandTheme, staticAsset(assets.Theme, "text/css; charset=utf-8", brandCSP))
		}
	}
	const placeholder = `<meta name="csp-nonce" content="METRONOME_STYLE_NONCE">`
	if strings.Count(page, placeholder) != 1 {
		panic("missing or duplicate board style nonce")
	}
	prefix, suffix, _ := strings.Cut(page, placeholder)
	prefix += `<meta name="csp-nonce" content="`
	suffix = `">` + suffix
	servePage := func(w http.ResponseWriter, r *http.Request) {
		nonce := rand.Text()
		body := prefix + nonce + suffix
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Content-Security-Policy", strings.Replace(boardCSP, "style-src 'self'", "style-src 'self' 'nonce-"+nonce+"'", 1))
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(body))
		}
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		query, _ := url.ParseQuery(r.URL.RawQuery)
		if id := query.Get("item"); validBoardItemID(id) {
			target := "/items/" + url.PathEscape(id)
			pairs := strings.Split(r.URL.RawQuery, "&")
			remaining := pairs[:0]
			for _, pair := range pairs {
				key, _, _ := strings.Cut(pair, "=")
				if decoded, _ := url.QueryUnescape(key); decoded != "item" {
					remaining = append(remaining, pair)
				}
			}
			if raw := strings.Join(remaining, "&"); raw != "" {
				target += "?" + raw
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
		servePage(w, r)
	})
	mux.HandleFunc("GET /items/{id}", servePage)
	mux.HandleFunc("GET /ui-v2", redirectKeepingQuery("/"))
	mux.HandleFunc("GET /ui-v2/{$}", redirectKeepingQuery("/"))
	mux.HandleFunc("GET /ui-v2/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		redirectKeepingQuery("/items/"+url.PathEscape(r.PathValue("id")))(w, r)
	})
	for name, serve := range boardAssets {
		mux.HandleFunc("GET "+name, serve)
	}
}

func redirectKeepingQuery(path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target := path
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	}
}

func boardPublic(path string) bool {
	return path == "/ui-v2" || path == "/ui-v2/" || boardAssets[path] != nil
}

func boardItemRoute(r *http.Request) bool {
	if r.URL.RawPath != "" {
		return false
	}
	for _, prefix := range []string{"/items/", "/ui-v2/items/"} {
		if id, found := strings.CutPrefix(r.URL.Path, prefix); found {
			return validBoardItemID(id)
		}
	}
	return false
}

func validBoardItemID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.Contains(id, "/")
}

func brandedPage(page string, assets *brand.Assets) string {
	replace := func(old, new string) {
		if strings.Count(page, old) != 1 {
			panic("missing or duplicate board branding marker: " + old)
		}
		page = strings.Replace(page, old, new, 1)
	}
	if assets.Favicon != nil {
		replace(`<link rel="icon" href="/favicon.svg" type="image/svg+xml">`, `<link rel="icon" href="`+brandFavicon+`" type="`+html.EscapeString(assets.Favicon.Type)+`">`)
	}
	if assets.Theme != nil {
		const style = `<link rel="stylesheet" crossorigin href="/assets/index.css">`
		replace(style, style+"\n  "+`<link rel="stylesheet" href="`+brandTheme+`">`)
	}
	const link = `<a class="brand-link" href="/">`
	_, tail, _ := strings.Cut(page, link)
	mark, _, found := strings.Cut(tail, `Metronome</a>`)
	if !found || !strings.HasPrefix(mark, "<svg ") || !strings.HasSuffix(mark, "</svg>") {
		panic("missing board brand mark")
	}
	name := html.EscapeString(assets.Name)
	replacement := link
	if assets.Logo != nil {
		replacement += `<picture>`
		if assets.LogoDark != nil {
			replacement += `<source srcset="` + brandDarkLogo + `" media="(prefers-color-scheme: dark)">`
		}
		replacement += `<img class="brand-logo" src="` + brandLogo + `" alt=""></picture>`
	} else if assets.ShowMark {
		replacement += mark
	}
	replacement += name + `</a>`
	if assets.Logo != nil && assets.ShowMark {
		replacement += `<span class="powered">Powered by ` + mark + `Metronome</span>`
	}
	replace(link+mark+`Metronome</a>`, replacement)
	replace(`<title>Metronome</title>`, `<title>`+name+`</title>`)
	replace(`<meta name="application-name" content="Metronome">`, `<meta name="application-name" content="`+name+`">`)
	return page
}
