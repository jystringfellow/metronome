package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
)

type NotifyBatchRequest struct {
	Carry []string `json:"carry"`
	Limit int      `json:"limit"`
}

type NotifyBatchResponse struct {
	Workstream string          `json:"workstream"`
	Waits      []flow.WaitPair `json:"waits"`
}

type NotifyRecordRequest struct {
	Waits []flow.NotifiedPair `json:"waits"`
}

type RuleBatchRequest struct {
	Carry []string `json:"carry"`
	Limit int      `json:"limit"`
}

type RuleBatchResponse struct {
	Workstream string          `json:"workstream"`
	Matches    []flow.RulePair `json:"matches"`
}

type RuleRecordRequest struct {
	Matches []flow.RuleMatchRecord `json:"matches"`
}

type RuleRecordResponse = flow.RuleRecordResult

type TeamNotifyCandidatesRequest struct {
	Routes      []flow.TeamRoute `json:"routes"`
	After       *flow.PRCursor   `json:"after,omitempty"`
	Carry       []string         `json:"carry"`
	Limit       int              `json:"limit"`
	Workstreams []string         `json:"workstreams,omitempty"`
}

type TeamNotifyReposRequest struct {
	Since       time.Time `json:"since"`
	After       string    `json:"after,omitempty"`
	Limit       int       `json:"limit"`
	Workstreams []string  `json:"workstreams,omitempty"`
	Carry       []string  `json:"carry,omitempty"`
}

type TeamNotifyEndedRequest struct {
	PR    string `json:"pr"`
	State string `json:"state"`
}

type TeamNotifyRecordRequest struct {
	Notices []flow.TeamNotice `json:"notices"`
}

func localNotify[T any](defaults T, handle func(*http.Request, T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(localRequest{}) != true {
			writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "notify requires an in-process loop"})
			return
		}
		var body []byte
		var err error
		if r.Body != nil {
			body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		}
		body = bytes.TrimLeft(body, " \t\r\n")
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		req := defaults
		if err != nil || len(body) == 0 || body[0] != '{' || !utf8.Valid(body) || dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
			writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "invalid notify request body"})
			return
		}
		result, err := handle(r, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func registerNotify(mux *routeMux, eng *flow.Engine) {
	mux.HandleFunc("POST /v1/workstreams/{name}/notify/rules/batch", localNotify(RuleBatchRequest{Limit: 100}, func(r *http.Request, req RuleBatchRequest) (any, error) {
		ws := r.PathValue("name")
		matches, err := eng.RuleBatch(ws, req.Carry, req.Limit)
		return RuleBatchResponse{Workstream: ws, Matches: matches}, err
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/notify/rules/record", localNotify(RuleRecordRequest{}, func(r *http.Request, req RuleRecordRequest) (any, error) {
		actor := r.Header.Get(HeaderActor)
		if actor == "" {
			return nil, &flow.Error{Code: flow.CodeInvalid, Message: "missing " + HeaderActor + " header"}
		}
		return eng.RecordRuleMatchesNotified(r.Context(), actor, r.PathValue("name"), req.Matches)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/notify/batch", localNotify(NotifyBatchRequest{Limit: 100}, func(r *http.Request, req NotifyBatchRequest) (any, error) {
		ws := r.PathValue("name")
		waits, err := eng.NotifyBatch(ws, req.Carry, req.Limit)
		return NotifyBatchResponse{Workstream: ws, Waits: waits}, err
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/notify/record", localNotify(NotifyRecordRequest{}, func(r *http.Request, req NotifyRecordRequest) (any, error) {
		actor := r.Header.Get(HeaderActor)
		if actor == "" {
			return nil, &flow.Error{Code: flow.CodeInvalid, Message: "missing " + HeaderActor + " header"}
		}
		return eng.RecordWaitsNotified(r.Context(), actor, r.PathValue("name"), req.Waits)
	}))
	mux.HandleFunc("POST /v1/team-notify/repos", localNotify(TeamNotifyReposRequest{Limit: 200}, func(_ *http.Request, req TeamNotifyReposRequest) (any, error) {
		return eng.TeamNotifyRepos(req.Since, req.After, req.Carry, req.Workstreams, req.Limit)
	}))
	mux.HandleFunc("POST /v1/team-notify/candidates", localNotify(TeamNotifyCandidatesRequest{Limit: 50}, func(_ *http.Request, req TeamNotifyCandidatesRequest) (any, error) {
		return eng.TeamNotifyCandidates(req.Routes, req.After, req.Carry, req.Workstreams, req.Limit)
	}))
	mux.HandleFunc("POST /v1/team-notify/ended", localNotify(TeamNotifyEndedRequest{}, func(r *http.Request, req TeamNotifyEndedRequest) (any, error) {
		actor := r.Header.Get(HeaderActor)
		if actor == "" {
			return nil, &flow.Error{Code: flow.CodeInvalid, Message: "missing " + HeaderActor + " header"}
		}
		return eng.RecordPREnded(r.Context(), actor, req.PR, req.State)
	}))
	mux.HandleFunc("POST /v1/team-notify/record", localNotify(TeamNotifyRecordRequest{}, func(r *http.Request, req TeamNotifyRecordRequest) (any, error) {
		actor := r.Header.Get(HeaderActor)
		if actor == "" {
			return nil, &flow.Error{Code: flow.CodeInvalid, Message: "missing " + HeaderActor + " header"}
		}
		return eng.RecordTeamNotices(r.Context(), actor, req.Notices)
	}))
}
