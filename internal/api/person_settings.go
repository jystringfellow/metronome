package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

func settingsVerified(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !proposalVerified(r) {
			writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "personal settings need a verified sign-in"})
			return
		}
		if r.URL.RawQuery != "" {
			writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "personal settings can only target the signed-in person"})
			return
		}
		handler(w, r)
	}
}

func (s *server) registerPersonSettings(mux *routeMux) {
	mux.HandleFunc("GET /v1/me/settings", settingsVerified(func(w http.ResponseWriter, r *http.Request) {
		var settings flow.PersonSettings
		s.eng.View(func(st *flow.State) { settings = st.PersonSettings(r.Header.Get(HeaderActor)) })
		writeJSON(w, http.StatusOK, settings)
	}))
	mux.HandleFunc("POST /v1/me/settings/notify-slack", settingsVerified(func(w http.ResponseWriter, r *http.Request) {
		var pref flow.SlackPreference
		if err := decodeSlackPreference(w, r, &pref); err != nil {
			writeError(w, err)
			return
		}
		result, err := s.eng.SetSlackPreference(r.Context(), r.Header.Get(HeaderActor), r.Header.Get(HeaderRequestID), pref)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
}

func decodeSlackPreference(w http.ResponseWriter, r *http.Request, pref *flow.SlackPreference) *flow.Error {
	invalid := &flow.Error{Code: flow.CodeInvalid, Message: "expected a Slack notification mode (each or off)"}
	var fields map[string]json.RawMessage
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if decoder.Decode(&fields) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return invalid
	}
	for key := range fields {
		switch strings.ToLower(key) {
		case "person", "actor", "target", "owner", "user", "as", "person_id", "user_id":
			return &flow.Error{Code: flow.CodeForbidden, Message: "personal settings can only target the signed-in person"}
		}
	}
	if len(fields) != 1 || json.Unmarshal(fields["mode"], &pref.Mode) != nil {
		return invalid
	}
	return nil
}
