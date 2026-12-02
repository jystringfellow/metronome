package api

import "net/http"

type routeMux struct {
	*http.ServeMux
	patterns []string
}

func (mux *routeMux) HandleFunc(pattern string, handler http.HandlerFunc) {
	mux.ServeMux.HandleFunc(pattern, handler)
	mux.patterns = append(mux.patterns, pattern)
}
