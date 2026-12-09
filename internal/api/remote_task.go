package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

func remoteTaskForbidden() error {
	return &flow.Error{Code: flow.CodeForbidden, Message: "remote task recovery is only available in-process"}
}

func remoteTaskRoute(r *http.Request) bool {
	parts := strings.Split(r.URL.Path, "/")
	return (r.Method == http.MethodPost && len(parts) == 5 && parts[1] == "v1" && parts[2] == "runs" && (parts[4] == "remote-task" || parts[4] == "dispatch-tokens")) ||
		((r.Method == http.MethodGet || r.Method == http.MethodHead) && len(parts) == 7 && parts[1] == "v1" && parts[2] == "workstreams" && parts[4] == "dispatchers" && parts[6] == "recoverable-runs")
}

func localOnly(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Context().Value(localRequest{}) != true || r.Header.Get("Authorization") != "" {
			writeError(w, remoteTaskForbidden())
			return
		}
		handler(w, r)
	}
}

func (s *server) registerRemoteTaskRoutes(mux *routeMux) {
	type fingerprintRequest struct {
		Fingerprints []flow.DispatchTokenFingerprint `json:"fingerprints"`
	}
	mux.HandleFunc("POST /v1/runs/{id}/dispatch-tokens", localOnly(command(func(r *http.Request, c call, req fingerprintRequest) (flow.Result, error) {
		return s.eng.RecordDispatchTokens(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Fingerprints)
	})))

	type recordRequest struct {
		Task   string   `json:"task"`
		Status []string `json:"status"`
	}
	mux.HandleFunc("POST /v1/runs/{id}/remote-task", localOnly(command(func(r *http.Request, c call, req recordRequest) (flow.Result, error) {
		return s.eng.RecordRemoteTask(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Task, req.Status)
	})))
	mux.HandleFunc("GET /v1/workstreams/{name}/dispatchers/{dispatcher}/recoverable-runs", localOnly(func(w http.ResponseWriter, r *http.Request) {
		ref := flow.DispatcherFrom(r.Context())
		if ref == nil || ref.Workstream != r.PathValue("name") || ref.Name != r.PathValue("dispatcher") {
			writeError(w, remoteTaskForbidden())
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		stages, present := query["stage"]
		if err != nil || (present && (len(stages) != 1 || (stages[0] != "execute" && stages[0] != "plan" && stages[0] != "release"))) {
			writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "stage must be execute, plan or release"})
			return
		}
		stage := "execute"
		if present {
			stage = stages[0]
		}
		writeJSON(w, http.StatusOK, s.eng.RecoverableRuns(*ref, r.Header.Get(HeaderActor), stage, s.eng.Now()))
	}))
}

func redactRemoteEvents(events []flow.Event) []flow.Event {
	cloned := false
	for index, event := range events {
		if event.Type != flow.EvRemoteTaskRecorded && event.Type != flow.EvDispatchTokensRecorded {
			continue
		}
		if !cloned {
			events = slices.Clone(events)
			cloned = true
		}
		var data struct {
			RunID    string `json:"run_id"`
			Task     string `json:"task"`
			Redacted bool   `json:"redacted"`
		}
		_ = json.Unmarshal(event.Data, &data)
		data.Redacted = true
		events[index].Data, _ = json.Marshal(data)
	}
	return events
}
