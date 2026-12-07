package api

import "net/http"

type routeMux struct {
	*http.ServeMux
	patterns   []string
	boardCache *boardCache
}

func (mux *routeMux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !rejectReservedRequestID(w, r) {
		mux.ServeMux.ServeHTTP(w, r)
	}
}

func (mux *routeMux) HandleFunc(pattern string, handler http.HandlerFunc) {
	mux.ServeMux.HandleFunc(pattern, handler)
	mux.patterns = append(mux.patterns, pattern)
}
