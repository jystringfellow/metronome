package api

import (
	"context"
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
	for operation, command := range map[string]func(context.Context, string, string, string, string) (flow.Result, error){
		"remove": s.eng.RemoveRule, "share": s.eng.ShareRule, "unshare": s.eng.UnshareRule, "copy": s.eng.CopyRule,
	} {
		mux.HandleFunc("POST /v1/workstreams/{name}/rules/{id}/"+operation, rulesVerified(decodeCommand(func(r *http.Request, c call, _ struct{}) (flow.Result, error) {
			return command(r.Context(), c.actor, c.requestID, r.PathValue("name"), r.PathValue("id"))
		}, ruleBody)))
	}
	mux.HandleFunc("GET /v1/workstreams/{name}/rules", rulesVerified(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("all") == "1" {
			writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "use shared=1 instead of all=1"})
			return
		}
		sharedOnly := query.Get("shared") == "1"
		rules, err := s.eng.Rules(r.PathValue("name"), r.Header.Get(HeaderActor), sharedOnly)
		if err != nil {
			writeError(w, err)
			return
		}
		if !sharedOnly {
			writeJSON(w, http.StatusOK, rules)
			return
		}
		type sharedRule struct {
			ID           string `json:"id"`
			Owner        string `json:"owner"`
			Trigger      string `json:"trigger"`
			ApproverOnly bool   `json:"approver_only"`
			CopyCount    int    `json:"copy_count"`
		}
		shared := make([]sharedRule, 0, len(rules))
		for _, rule := range rules {
			shared = append(shared, sharedRule{rule.ID, rule.Owner, rule.Trigger, rule.ApproverOnly, rule.CopyCount})
		}
		writeJSON(w, http.StatusOK, shared)
	}))
}
