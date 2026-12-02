package api

import (
	"crypto/rand"
	"embed"
	"html"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/jystringfellow/metronome/internal/brand"
)

//go:embed ui-v2
var uiV2Files embed.FS

var uiV2Assets = loadUIV2Assets()

func loadUIV2Assets() map[string]http.HandlerFunc {
	assets := make(map[string]http.HandlerFunc)
	types := map[string]string{".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".svg": "image/svg+xml"}
	err := fs.WalkDir(uiV2Files, "ui-v2/assets", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		contentType, ok := types[path.Ext(name)]
		if !ok {
			panic("unknown board asset type: " + name)
		}
		assets["/"+name] = staticAsset(readUIV2File(name), contentType, "")
		return nil
	})
	if err != nil {
		panic(err)
	}
	return assets
}

func readUIV2File(name string) []byte {
	data, err := uiV2Files.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return data
}

func uiV2Public(path string) bool {
	return path == "/ui-v2" || path == "/ui-v2/" || uiV2Assets[path] != nil
}

func uiV2ItemRoute(r *http.Request) bool {
	id, found := strings.CutPrefix(r.URL.Path, "/ui-v2/items/")
	return found && r.URL.RawPath == "" && id != "" && id != "." && id != ".." && !strings.Contains(id, "/")
}

func registerUIV2(mux *routeMux, branding *brand.Assets) {
	page := string(readUIV2File("ui-v2/index.html"))
	if branding != nil {
		page = brandedUIV2Page(page, branding)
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
	mux.HandleFunc("GET /ui-v2/{$}", servePage)
	mux.HandleFunc("GET /ui-v2/items/{id}", servePage)
	mux.HandleFunc("GET /ui-v2", func(w http.ResponseWriter, r *http.Request) {
		target := "/ui-v2/"
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	})
	for name, serve := range uiV2Assets {
		mux.HandleFunc("GET "+name, serve)
	}
}

func brandedUIV2Page(page string, assets *brand.Assets) string {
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
		const style = `<link rel="stylesheet" crossorigin href="/ui-v2/assets/index.css">`
		replace(style, style+"\n  "+`<link rel="stylesheet" href="`+brandTheme+`">`)
	}
	const link = `<a class="brand-link" href="/ui-v2/">`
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
