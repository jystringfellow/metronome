package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
)

type SourceReader func(context.Context, string, flow.StoredSource) ([]flow.BacklogItem, error)

type SourceAdoptRequest struct {
	Refs   []string `json:"refs"`
	DryRun bool     `json:"dry_run,omitempty"`
}

func (s *server) adoptSource(w http.ResponseWriter, r *http.Request) {
	for name := range r.Header {
		if strings.EqualFold(name, HeaderRequestID) {
			writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "source adoption does not accept Idempotency-Key"})
			return
		}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	var req *SourceAdoptRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err != nil || !utf8.Valid(body) || dec.Decode(&req) != nil || req == nil || dec.Decode(new(any)) != io.EOF {
		writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "expected one UTF-8 JSON adoption request with refs and optional dry_run"})
		return
	}
	ctx := r.Context()
	actor, workstream, name := r.Header.Get(HeaderActor), r.PathValue("name"), r.PathValue("loop")
	source, err := s.eng.PrecheckSourceAdoption(ctx, actor, "", workstream, name, req.Refs)
	if err != nil {
		writeError(w, err)
		return
	}
	if s.sources == nil {
		writeError(w, &flow.Error{Code: flow.CodeConflict, Message: "stored source reader is unavailable"})
		return
	}
	items, err := s.sources(ctx, workstream, source)
	if err != nil {
		writeError(w, err)
		return
	}
	ctx = flow.WithLoopRevision(ctx, workstream, name, source.Revision)
	result, err := s.eng.AdoptSourceItems(ctx, actor, "", workstream, name, req.Refs, items, req.DryRun)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
