package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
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
	Routes      []flow.TeamRoute `json:"routes,omitempty"`
	Repos       *[]string        `json:"repos,omitempty"`
	CarryRepos  []string         `json:"carry_repos,omitempty"`
	Since       time.Time        `json:"since,omitzero"`
	After       *flow.PRCursor   `json:"after,omitempty"`
	Carry       []string         `json:"carry"`
	Limit       int              `json:"limit"`
	Workstreams []string         `json:"workstreams,omitempty"`
	flow.TeamStagesPolicy
}

func (req *TeamNotifyCandidatesRequest) UnmarshalJSON(data []byte) error {
	var selectors struct {
		Routes     json.RawMessage `json:"routes"`
		Repos      json.RawMessage `json:"repos"`
		CarryRepos json.RawMessage `json:"carry_repos"`
	}
	if err := json.Unmarshal(data, &selectors); err != nil {
		return err
	}
	if selectors.Routes != nil && (selectors.Repos != nil || selectors.CarryRepos != nil) {
		return fmt.Errorf("candidate query cannot mix routes and repos")
	}
	type request TeamNotifyCandidatesRequest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*request)(req))
}

type TeamNotifyReposRequest struct {
	Since       time.Time `json:"since"`
	After       string    `json:"after,omitempty"`
	Limit       int       `json:"limit"`
	Workstreams []string  `json:"workstreams,omitempty"`
	Carry       []string  `json:"carry,omitempty"`
	flow.TeamStagesPolicy
}

type TeamNotifyEndedRequest struct {
	PR      string    `json:"pr"`
	State   string    `json:"state"`
	Staged  bool      `json:"staged,omitempty"`
	Draft   bool      `json:"draft,omitempty"`
	ReachAt time.Time `json:"reach_at,omitzero"`
}

type TeamNotifyRecordRequest struct {
	State        *string                `json:"state,omitempty"`
	Notices      []flow.TeamNotice      `json:"notices,omitempty"`
	StageNotices []flow.TeamStageNotice `json:"stage_notices,omitempty"`
}

func (req *TeamNotifyRecordRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		State        json.RawMessage `json:"state"`
		Notices      json.RawMessage `json:"notices"`
		StageNotices json.RawMessage `json:"stage_notices"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	if (wire.Notices == nil) == (wire.StageNotices == nil) {
		return fmt.Errorf("record requires exactly one of notices or stage_notices")
	}
	req.State = nil
	if wire.State != nil {
		state, ok := flow.DecodeTeamNoticeState(wire.State)
		if !ok {
			return fmt.Errorf("invalid team notice state")
		}
		req.State = &state
	}
	payload, target := wire.Notices, any(&req.Notices)
	if wire.StageNotices != nil {
		payload, target = wire.StageNotices, &req.StageNotices
	}
	decoder = json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

type TeamNotifyStateResponse struct {
	State string `json:"state"`
}

type TeamNotifyReopenedRequest struct {
	PR string `json:"pr"`
}

type TeamNotifyObserveRequest struct {
	Observations []flow.PRRouteObservation `json:"observations"`
}

func redactTeamThreads(events []flow.Event) []flow.Event {
	cloned := false
	for index, event := range events {
		if event.Type == flow.EvTeamNoticeStateUpdated {
			if !cloned {
				events = slices.Clone(events)
				cloned = true
			}
			events[index].Data = json.RawMessage(`{"redacted":true}`)
			continue
		}
		if event.Type != flow.EvPRStageNoticesRecorded {
			continue
		}
		var data struct {
			Notices  []map[string]json.RawMessage `json:"notices"`
			Redacted bool                         `json:"redacted,omitempty"`
		}
		if err := json.Unmarshal(event.Data, &data); err != nil {
			data.Notices, data.Redacted = nil, true
		}
		for _, notice := range data.Notices {
			for field := range notice {
				if strings.EqualFold(field, "thread") {
					delete(notice, field)
					data.Redacted = true
				}
			}
		}
		if data.Redacted {
			if !cloned {
				events = slices.Clone(events)
				cloned = true
			}
			events[index].Data, _ = json.Marshal(data)
		}
	}
	return events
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
			limit := int64(1 << 20)
			if _, ok := any(defaults).(TeamNotifyRecordRequest); ok {
				limit += 6*flow.MaxTeamNoticeState + (1 << 10)
			}
			body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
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

func registerNotify(mux *routeMux, eng *flow.Engine, service *Service) {
	mux.HandleFunc("GET /v1/team-notify/state", func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(localRequest{}) != true {
			writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "notify requires an in-process loop"})
			return
		}
		writeJSON(w, http.StatusOK, TeamNotifyStateResponse{State: eng.TeamNoticeState()})
	})
	mux.HandleFunc("GET /v1/team-notify/unroutable", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		limit := 50
		var err error
		if query.Has("limit") {
			limit, err = strconv.Atoi(query.Get("limit"))
		}
		var after *flow.PRCursor
		if value := query.Get("after"); value != "" {
			repo, number, ok := strings.Cut(value, "#")
			parsed, parseErr := strconv.Atoi(number)
			normalized, normalizeErr := flow.NormalisePRs([]string{value})
			if !ok || parseErr != nil || parsed < 1 || strconv.Itoa(parsed) != number || normalizeErr != nil || len(normalized) != 1 || normalized[0] != value {
				err = fmt.Errorf("invalid PR cursor")
			}
			after = &flow.PRCursor{Repo: repo, Number: parsed}
		}
		if err != nil || limit < 1 || limit > 100 {
			writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "invalid unroutable page query"})
			return
		}
		page := flow.TeamUnroutablePage{PRs: []flow.UnroutablePR{}, Exhausted: true}
		if scope := service.teamNotifyScope.Load(); scope != nil {
			page, err = eng.TeamNotifyUnroutable(scope.since, scope.workstreams, after, limit)
			if err != nil {
				writeError(w, err)
				return
			}
			health := service.health.Load()
			for index := range page.PRs {
				row := &page.PRs[index]
				row.PR, row.Head, row.Base, row.Reason = health.Sanitize(row.PR), health.Sanitize(row.Head), health.Sanitize(row.Base), health.Sanitize(row.Reason)
			}
		}
		writeJSON(w, http.StatusOK, page)
	})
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
		result, err := eng.TeamNotifyRepos(req.Since, req.After, req.Carry, req.Workstreams, req.Limit, req.TeamStagesPolicy)
		if err == nil && req.RoutePaths {
			service.TeamNotifyScope(req.Since, req.Workstreams)
		}
		return result, err
	}))
	mux.HandleFunc("POST /v1/team-notify/candidates", localNotify(TeamNotifyCandidatesRequest{Limit: 50}, func(_ *http.Request, req TeamNotifyCandidatesRequest) (any, error) {
		if req.RoutePaths && req.Repos != nil && req.Routes == nil {
			return eng.TeamNotifyPathCandidates(*req.Repos, req.CarryRepos, req.Since, req.After, req.Carry, req.Workstreams, req.Limit, req.TeamStagesPolicy)
		}
		if req.Repos != nil || req.CarryRepos != nil || !req.Since.IsZero() {
			return nil, &flow.Error{Code: flow.CodeInvalid, Message: "invalid team candidate query"}
		}
		return eng.TeamNotifyCandidates(req.Routes, req.After, req.Carry, req.Workstreams, req.Limit, req.TeamStagesPolicy)
	}))
	mux.HandleFunc("POST /v1/team-notify/observe", localNotify(TeamNotifyObserveRequest{}, func(r *http.Request, req TeamNotifyObserveRequest) (any, error) {
		actor := r.Header.Get(HeaderActor)
		if actor == "" {
			return nil, &flow.Error{Code: flow.CodeInvalid, Message: "missing " + HeaderActor + " header"}
		}
		return eng.ObservePRRoutes(r.Context(), actor, req.Observations)
	}))
	mux.HandleFunc("POST /v1/team-notify/ended", localNotify(TeamNotifyEndedRequest{}, func(r *http.Request, req TeamNotifyEndedRequest) (any, error) {
		actor := r.Header.Get(HeaderActor)
		if actor == "" {
			return nil, &flow.Error{Code: flow.CodeInvalid, Message: "missing " + HeaderActor + " header"}
		}
		return eng.RecordPREnded(r.Context(), actor, req.PR, req.State, req.Staged, req.Draft, req.ReachAt)
	}))
	mux.HandleFunc("POST /v1/team-notify/reopened", localNotify(TeamNotifyReopenedRequest{}, func(r *http.Request, req TeamNotifyReopenedRequest) (any, error) {
		actor := r.Header.Get(HeaderActor)
		if actor == "" {
			return nil, &flow.Error{Code: flow.CodeInvalid, Message: "missing " + HeaderActor + " header"}
		}
		return eng.RecordPRReopened(r.Context(), actor, req.PR)
	}))
	mux.HandleFunc("POST /v1/team-notify/record", localNotify(TeamNotifyRecordRequest{}, func(r *http.Request, req TeamNotifyRecordRequest) (any, error) {
		actor := r.Header.Get(HeaderActor)
		if actor == "" {
			return nil, &flow.Error{Code: flow.CodeInvalid, Message: "missing " + HeaderActor + " header"}
		}
		if (req.Notices == nil) == (req.StageNotices == nil) {
			return nil, &flow.Error{Code: flow.CodeInvalid, Message: "record requires exactly one of notices or stage_notices"}
		}
		if req.StageNotices != nil {
			return eng.RecordStageNotices(r.Context(), actor, req.StageNotices, req.State)
		}
		return eng.RecordTeamNotices(r.Context(), actor, req.Notices, req.State)
	}))
}
