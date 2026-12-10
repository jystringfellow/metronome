package api_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func gateEngine(t *testing.T) (*flow.Engine, *httptest.Server) {
	t.Helper()
	eng, err := flow.NewEngine(context.Background(), operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(api.Handler(eng))
	t.Cleanup(server.Close)
	return eng, server
}

func TestReleaseSettingsRoutePartial(t *testing.T) {
	_, server := gateEngine(t)
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "operator"}
	var result flow.Result
	if err := client.Post(t.Context(), "/v1/workstreams/default/release", "", map[string]string{"claim_tiers": "all"}, &result); err != nil {
		t.Fatal(err)
	}
	if err := client.Post(t.Context(), "/v1/workstreams/default/release", "", map[string]bool{"slice_gate": false}, &result); err != nil {
		t.Fatal(err)
	}
	var streams []flow.WorkstreamView
	if err := client.Get(t.Context(), "/v1/workstreams", &streams); err != nil || len(streams) != 1 || streams[0].Release != (flow.ReleaseSettings{ClaimTiers: "all"}) {
		t.Fatal(streams, err)
	}
	if streams[0].Sources["release.claim_tiers"] != flow.SettingSourceWorkstream || streams[0].Sources["release.slice_gate"] != flow.SettingSourceWorkstream {
		t.Fatal(streams[0].Sources)
	}
	err := client.Post(t.Context(), "/v1/workstreams/default/release", "", map[string]bool{"slice_gate": true}, &result)
	if err == nil || !strings.Contains(err.Error(), "not yet implemented") {
		t.Fatal(err)
	}
	if err := client.Get(t.Context(), "/v1/workstreams", &streams); err != nil || len(streams) != 1 || streams[0].Release != (flow.ReleaseSettings{ClaimTiers: "all"}) {
		t.Fatal(streams, err)
	}
}
