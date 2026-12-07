package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestHandoffPreviewRoutes(t *testing.T) {
	eng, events := boardEngine(t)
	boardRequireResult(t)(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	claim, err := eng.ClaimPlan(t.Context(), "pat", "", "laptop", "", "I1")
	if err != nil {
		t.Fatal(err)
	}
	handler := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{"person": "pat", "outsider": "sam"}, AnonymousReads: true})
	handler.Ready(eng, events)
	requestID := "preview-key"
	call := func(method, path, body, bearer string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set(api.HeaderRequestID, requestID)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, status, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	previewPath := "/v1/handoffs/preview?from=laptop&to=cloud&workstream=default"
	takeBackPath := "/v1/handoffs/H1/take-back"
	before := eng.LastSeq()
	for _, path := range []string{previewPath, takeBackPath + "/preview"} {
		call(http.MethodGet, path, "", "", http.StatusUnauthorized)
		call(http.MethodGet, path, "", claim.RunToken, http.StatusForbidden)
	}
	call(http.MethodGet, previewPath+"&release_running=perhaps", "", "person", http.StatusBadRequest)
	call(http.MethodPost, "/v1/handoffs", `{"from":"laptop","to":"cloud","expected":{"runs":true}}`, "person", http.StatusBadRequest)
	call(http.MethodPost, takeBackPath, `{"expected":{"runs":[]}}`, "person", http.StatusBadRequest)
	var preview flow.HandoffPreview
	data := call(http.MethodGet, previewPath+"&release_running=true", "", "person", http.StatusOK)
	if err := json.Unmarshal(data, &preview); err != nil || len(preview.Items) != 1 || len(preview.Runs) != 1 ||
		preview.Items[0].ID != "I1" || preview.Items[0].Ref != "ACME-1" || preview.Items[0].Title != "Export" ||
		preview.Items[0].Assignment != nil || preview.Runs[0].ID != "R1" || preview.Runs[0].ItemID != "I1" || eng.LastSeq() != before {
		t.Fatalf("preview: %s (%v)", data, err)
	}
	if repeated := call(http.MethodGet, previewPath+"&release_running=true", "", "person", http.StatusOK); string(repeated) != string(data) || eng.LastSeq() != before {
		t.Fatalf("repeated handoff preview: %s", repeated)
	}
	data = call(http.MethodGet, previewPath, "", "outsider", http.StatusOK)
	if string(data) != "{\"items\":[],\"runs\":[],\"notes\":[]}\n" {
		t.Fatal(string(data))
	}
	call(http.MethodPost, "/v1/handoffs", `{"from":"laptop","to":"cloud","expected":{}}`, "person", http.StatusConflict)
	if eng.LastSeq() != before {
		t.Fatal("mismatched request appended events")
	}
	data = call(http.MethodPost, "/v1/handoffs", `{"from":"laptop","to":"cloud","expected":{"items":["I1"],"runs":[]}}`, "person", http.StatusOK)
	var result flow.Result
	if err := json.Unmarshal(data, &result); err != nil || result.Duplicate || len(result.Events) != 1 || !strings.Contains(string(result.Events[0].Data), `"handoff_id":"H1"`) {
		t.Fatalf("after preview: %s (%v)", data, err)
	}
	before = eng.LastSeq()
	requestID = "restore-preview-key"
	data = call(http.MethodGet, previewPath, "", "person", http.StatusOK)
	if err := json.Unmarshal(data, &preview); err != nil || len(preview.Items) != 0 || len(preview.Runs) != 0 ||
		len(preview.Notes) != 1 || preview.Notes[0] != "ACME-1 (I1): already_on_runner" || eng.LastSeq() != before {
		t.Fatalf("handoff skip preview: %s (%v)", data, err)
	}
	call(http.MethodGet, takeBackPath+"/preview", "", "outsider", http.StatusForbidden)
	data = call(http.MethodGet, takeBackPath+"/preview", "", "person", http.StatusOK)
	var take flow.TakeBackPreview
	if err := json.Unmarshal(data, &take); err != nil || len(take.Items) != 1 || take.Items[0].ID != "I1" || take.Items[0].Restored != nil || eng.LastSeq() != before {
		t.Fatalf("take-back preview: %s (%v)", data, err)
	}
	if repeated := call(http.MethodGet, takeBackPath+"/preview", "", "person", http.StatusOK); string(repeated) != string(data) || eng.LastSeq() != before {
		t.Fatalf("repeated take-back preview: %s", repeated)
	}
	call(http.MethodPost, takeBackPath, `{"expected":{}}`, "person", http.StatusConflict)
	if eng.LastSeq() != before {
		t.Fatal("mismatched take-back appended events")
	}
	data = call(http.MethodPost, takeBackPath, "", "person", http.StatusOK)
	var restored flow.Result
	if err := json.Unmarshal(data, &restored); err != nil || restored.Duplicate || eng.LastSeq() != before+1 {
		t.Fatalf("bodyless take-back: %s (%v)", data, err)
	}
	data = call(http.MethodGet, takeBackPath+"/preview", "", "person", http.StatusOK)
	if err := json.Unmarshal(data, &take); err != nil || len(take.Items) != 0 ||
		len(take.Notes) != 1 || take.Notes[0] != "ACME-1 (I1): changed" || eng.LastSeq() != before+1 {
		t.Fatalf("take-back skip preview: %s (%v)", data, err)
	}
}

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
