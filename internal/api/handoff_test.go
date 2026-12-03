package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestHandoffRoutesRefuseCredentials(t *testing.T) {
	eng, events := boardEngine(t)
	boardRequireResult(t)(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	claim, err := eng.ClaimPlan(t.Context(), "pat", "", "laptop", "", "I1")
	if err != nil {
		t.Fatal(err)
	}
	handler := api.NewService()
	handler.Ready(eng, events)
	post := func(path, body, bearer string, status int) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set(api.HeaderActor, "pat")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("POST %s: got %d, want %d", path, rec.Code, status)
		}
		return rec.Body.String()
	}
	before := eng.LastSeq()
	for _, secret := range []string{"ghp_" + strings.Repeat("x", 36), claim.RunToken} {
		body := post("/v1/handoffs", fmt.Sprintf(`{"from":"laptop","to":"cloud","note":%q}`, "note "+secret), "", http.StatusBadRequest)
		if strings.Contains(body, secret) || !strings.Contains(body, "must not contain credentials") {
			t.Fatal("note refusal did not explain the problem safely")
		}
	}
	post("/v1/handoffs", `{"from":"laptop","to":"cloud"}`, claim.RunToken, http.StatusForbidden)
	post("/v1/handoffs/H1/take-back", "", claim.RunToken, http.StatusForbidden)
	if eng.LastSeq() != before {
		t.Fatal("refused requests emitted events")
	}
}
