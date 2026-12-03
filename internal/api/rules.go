package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/jystringfellow/metronome/internal/flow"
)

func rulesVerified(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Context().Value(localRequest{}) == true || flow.VerifiedAuth(r.Context()) == nil {
			writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "rules need a verified sign-in"})
			return
		}
		handler(w, r)
	}
}

func ruleBody[T any](w http.ResponseWriter, r *http.Request, payload *T) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(payload); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("unexpected data after rule body")
	}
	return nil
}

func (s *server) registerRules(mux *routeMux) {
	mux.HandleFunc("POST /v1/workstreams/{name}/rules", rulesVerified(decodeCommand(func(r *http.Request, c call, spec flow.RuleSpec) (flow.Result, error) {
		return s.eng.AddRule(r.Context(), c.actor, c.requestID, r.PathValue("name"), spec)
	}, ruleBody)))
	mux.HandleFunc("POST /v1/workstreams/{name}/rules/{id}/remove", rulesVerified(decodeCommand(func(r *http.Request, c call, _ struct{}) (flow.Result, error) {
		return s.eng.RemoveRule(r.Context(), c.actor, c.requestID, r.PathValue("name"), r.PathValue("id"))
	}, ruleBody)))
	mux.HandleFunc("GET /v1/workstreams/{name}/rules", rulesVerified(func(w http.ResponseWriter, r *http.Request) {
		all := r.URL.Query().Get("all") == "1"
		rules, err := s.eng.Rules(r.PathValue("name"), r.Header.Get(HeaderActor), all)
		if err != nil {
			writeError(w, err)
			return
		}
		if !all {
			writeJSON(w, http.StatusOK, rules)
			return
		}
		type sharedRule struct {
			ID           string `json:"id"`
			Owner        string `json:"owner"`
			Trigger      string `json:"trigger"`
			ApproverOnly bool   `json:"approver_only"`
		}
		shared := make([]sharedRule, 0, len(rules))
		for _, rule := range rules {
			shared = append(shared, sharedRule{rule.ID, rule.Owner, rule.Trigger, rule.ApproverOnly})
		}
		writeJSON(w, http.StatusOK, shared)
	}))
}
