package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestRemoteTaskLocalRoutesAndRedaction(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	storage := store.NewMemory()
	config := operatedConfig()
	eng, err := flow.NewEngine(ctx, config, storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService(api.AuthOptions{})
	svc.Ready(eng, storage)
	client := api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(svc)}
	for _, step := range []struct {
		path string
		body any
	}{
		{"/v1/backlog/sync", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}}}}},
		{"/v1/plan/start", api.PlanStartRequest{ItemID: "I1"}},
		{"/v1/items/I1/plan/approve", api.ApproveRequest{}},
	} {
		if err := client.Post(ctx, step.path, "", step.body, nil); err != nil {
			t.Fatal(err)
		}
	}
	external := func(method, path, auth, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set(api.HeaderActor, "pat")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		out := httptest.NewRecorder()
		svc.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, out.Code, want, out.Body.String())
		}
		return out.Body.String()
	}
	const recordPath = "/v1/runs/R1/remote-task"
	const recoverPath = "/v1/workstreams/default/dispatchers/build/recoverable-runs"
	const private = "private-status-argv"
	const recordBody = `{"task":"T1","status":["` + private + `"]}`
	external(http.MethodPost, "/v1/claims", "", `{"runner_id":"builder","dispatcher":{"origin":"stored"}}`, http.StatusBadRequest)
	hosted := flow.WithDispatcher(ctx, flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
	var claim flow.Result
	if err := client.Post(hosted, "/v1/claims", "", api.ClaimRequest{RunnerID: "builder"}, &claim); err != nil {
		t.Fatal(err)
	}
	const fingerprintPath = "/v1/runs/R1/dispatch-tokens"
	fingerprint := flow.DispatchTokenFingerprint{SHA256: strings.Repeat("ab", 32), Length: 40}
	fingerprintBody, _ := json.Marshal(struct {
		Fingerprints []flow.DispatchTokenFingerprint `json:"fingerprints"`
	}{[]flow.DispatchTokenFingerprint{fingerprint}})
	for _, auth := range []string{"", "Bearer example", "Bearer " + claim.RunToken} {
		external(http.MethodPost, recordPath, auth, recordBody, http.StatusForbidden)
		external(http.MethodPost, fingerprintPath, auth, string(fingerprintBody), http.StatusForbidden)
		external(http.MethodGet, recoverPath, auth, "", http.StatusForbidden)
	}
	if err := client.Post(ctx, fingerprintPath, "", json.RawMessage(fingerprintBody), nil); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatal("unscoped local request recorded fingerprints", err)
	}
	var fingerprintResponse json.RawMessage
	if err := client.Post(hosted, fingerprintPath, "", json.RawMessage(fingerprintBody), &fingerprintResponse); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(fingerprintResponse), fingerprint.SHA256) || strings.Contains(string(fingerprintResponse), `"fingerprints":`) {
		t.Fatal("fingerprints exposed in command response")
	}
	checkRedacted := func(body string) {
		t.Helper()
		if strings.Contains(body, private) || strings.Contains(body, `"status":`) || !strings.Contains(body, `"redacted":true`) || !strings.Contains(body, `"task":"T1"`) {
			t.Fatalf("not redacted: %s", body)
		}
	}
	for _, path := range []string{recordPath, recordPath, "/v1/runs/R1/heartbeat"} {
		var response json.RawMessage
		body := json.RawMessage(recordBody)
		if path != recordPath {
			body = json.RawMessage(`{}`)
		}
		if err := client.Post(hosted, path, "record-1", body, &response); err != nil {
			t.Fatal(err)
		}
		checkRedacted(string(response))
	}
	publicEvents := external(http.MethodGet, "/v1/events", "", "", http.StatusOK)
	checkRedacted(publicEvents)
	if strings.Contains(publicEvents, fingerprint.SHA256) || strings.Contains(publicEvents, `"fingerprints":`) {
		t.Fatal("private fingerprints exposed in public events")
	}
	if body := external(http.MethodGet, "/v1/runs/R1", "", "", http.StatusOK); strings.Contains(body, private) || strings.Contains(body, `"dispatcher"`) {
		t.Fatalf("private run data: %s", body)
	}
	for _, query := range []string{"", "?stage=execute", "?stage=plan", "?stage=release"} {
		var recovered []flow.RecoverableRun
		if err := client.Get(hosted, recoverPath+query, &recovered); err != nil {
			t.Fatal(err)
		}
		if query == "?stage=plan" || query == "?stage=release" {
			if len(recovered) != 0 {
				t.Fatalf("execute run exposed to %s recovery: %+v", query, recovered)
			}
		} else if len(recovered) != 1 || !recovered[0].DispatchTokensTracked || len(recovered[0].DispatchTokenFingerprints) != 1 || recovered[0].DispatchTokenFingerprints[0] != fingerprint || len(recovered[0].Status) != 1 || recovered[0].Status[0] != private {
			t.Fatalf("local recovery %q = %+v", query, recovered)
		}
	}
	for _, query := range []string{"?stage=", "?stage=unknown", "?stage=execute&stage=release", "?stage=%ZZ"} {
		if err := client.Get(hosted, recoverPath+query, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("invalid stage query %s: %v", query, err)
		}
	}
	now = now.Add(config.Lease)
	if _, err := eng.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	next := external(http.MethodPost, "/v1/claims", "", `{"runner_id":"builder"}`, http.StatusOK)
	if strings.Contains(next, `"dispatcher"`) || !strings.Contains(next, `"run_id":"R2"`) {
		t.Fatalf("external claim = %s", next)
	}
	var brief api.Brief
	if err := client.Get(ctx, "/v1/runs/R2/brief", &brief); err != nil || brief.History.PreviousRun != "R1" {
		t.Fatalf("next brief = %+v, %v", brief.History, err)
	}
	var previous flow.Run
	if err := client.Get(ctx, "/v1/runs/"+brief.History.PreviousRun, &previous); err != nil || previous.ClosedReason != flow.CloseLeaseExpired || !strings.Contains(previous.LastNote, "remote task T1") {
		t.Fatalf("previous run = %+v, %v", previous, err)
	}
	for _, step := range []struct {
		path string
		body any
	}{
		{"/v1/backlog/sync", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-2", Title: "Plan", Owner: "pat"}}}},
		{"/v1/plan/claims", api.PlanClaimRequest{RunnerID: "builder", ItemID: "I2"}},
		{"/v1/runs/R3/remote-task", json.RawMessage(recordBody)},
	} {
		if err := client.Post(hosted, step.path, "", step.body, nil); err != nil {
			t.Fatalf("%s: %v", step.path, err)
		}
	}
	var plans []flow.RecoverableRun
	if err := client.Get(hosted, recoverPath+"?stage=plan", &plans); err != nil || len(plans) != 1 || plans[0].RunID != "R3" || plans[0].Stage != "plan" {
		t.Fatalf("local plan recovery = %+v, %v", plans, err)
	}
}
