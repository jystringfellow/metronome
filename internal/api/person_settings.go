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
	invalid := &flow.Error{Code: flow.CodeInvalid, Message: "expected mode each, off, or digest with every set to 1h, 4h, or 24h"}
	fields := make(map[string]json.RawMessage)
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return invalid
	}
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		var value json.RawMessage
		if err != nil || !ok || fields[key] != nil || decoder.Decode(&value) != nil {
			return invalid
		}
		fields[key] = value
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim('}') || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return invalid
	}
	for key := range fields {
		switch strings.ToLower(key) {
		case "person", "actor", "target", "owner", "user", "as", "person_id", "user_id":
			return &flow.Error{Code: flow.CodeForbidden, Message: "personal settings can only target the signed-in person"}
		}
	}
	if json.Unmarshal(fields["mode"], &pref.Mode) != nil {
		return invalid
	}
	if pref.Mode == "digest" {
		if len(fields) != 2 || json.Unmarshal(fields["every"], &pref.Every) != nil {
			return invalid
		}
	} else if len(fields) != 1 {
		return invalid
	}
	if !pref.Valid() {
		return invalid
	}
	return nil
}
