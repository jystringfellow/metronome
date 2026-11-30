package api

import (
	"embed"
	"html"
	"net/http"
	"strconv"
	"strings"

	"github.com/jystringfellow/metronome/internal/brand"
)

//go:embed web/index.html web/board.js web/board.css web/favicon.svg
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

func registerBoard(mux *http.ServeMux, assets *brand.Assets) {
	page := embeddedAsset("index.html")
	if assets != nil {
		page = []byte(brandedPage(string(page), assets))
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
	mux.HandleFunc("GET /{$}", staticAsset(page, "text/html; charset=utf-8", boardCSP))
}

func brandedPage(page string, assets *brand.Assets) string {
	replace := func(old, new string) {
		if strings.Count(page, old) != 1 {
			panic("missing or duplicate board branding marker: " + old)
		}
		page = strings.Replace(page, old, new, 1)
	}
	if assets.Favicon != nil {
		icon := ` href="` + brandFavicon + `" type="` + html.EscapeString(assets.Favicon.Type) + `">`
		replace(`<link rel="icon" href="/favicon.svg" type="image/svg+xml">`, `<link rel="icon"`+icon)
	}
	if assets.Theme != nil {
		const boardStyle = `<link rel="stylesheet" href="/board.css">`
		replace(boardStyle, boardStyle+"\n  "+`<link rel="stylesheet" href="`+brandTheme+`">`)
	}
	const link = `<div class="brand"><a href="?" data-scope>`
	_, tail, _ := strings.Cut(page, link)
	mark, _, found := strings.Cut(tail, `Metronome</a>`)
	if !found || !strings.HasSuffix(mark, "</svg>") {
		panic("missing board brand link")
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
		replacement += `<span class="powered muted">Powered by ` + mark + `Metronome</span>`
	}
	replace(link+mark+`Metronome</a>`, replacement)
	replace(`<title>Metronome</title>`, `<title>`+name+`</title>`)
	replace(`<meta name="application-name" content="Metronome">`, `<meta name="application-name" content="`+name+`">`)
	return page
}
