package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestAnonymousBoardAndLocalCalls(t *testing.T) {
	st := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: true})
	s.Ready(eng, st)
	for _, tt := range []struct {
		method, path, auth string
		status             int
	}{
		{"GET", "/v1/board", "", 200},
		{"HEAD", "/v1/events", "", 200},
		{"GET", "/v1/workstreams", "", 200},
		{"GET", "/v1/workstreams/default/publishers/example/batch", "", 401},
		{"POST", "/v1/workstreams", "", 401},
		{"GET", "/v1/board", "Bearer invalid", 401},
		{"GET", "/v1/board", "Basic invalid", 401},
	} {
		req := httptest.NewRequest(tt.method, tt.path, nil)
		if tt.auth != "" {
			req.Header.Set("Authorization", tt.auth)
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != tt.status {
			t.Errorf("%s %s: %d, want %d", tt.method, tt.path, rec.Code, tt.status)
		}
	}
	local := api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(s)}
	if err := local.Post(t.Context(), "/v1/workstreams", "", api.WorkstreamCreateRequest{Name: "example"}, nil); err != nil {
		t.Fatal(err)
	}
	events, err := st.Load(t.Context())
	if err != nil || len(events) != 1 || events[0].Actor != "pat" || events[0].Auth != nil {
		t.Fatalf("local attribution: %+v, %v", events, err)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer invalid")
	req.Header.Set(api.HeaderActor, "pat")
	rec := httptest.NewRecorder()
	api.Handler(eng).ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "{\"actor\":\"pat\",\"issuer\":\"\",\"subject\":\"\",\"authenticated\":false}\n" {
		t.Fatalf("auth off: %d %s", rec.Code, rec.Body.String())
	}
}
