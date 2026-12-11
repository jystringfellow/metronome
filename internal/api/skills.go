package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"

	"github.com/jystringfellow/metronome/internal/flow"
)

type SkillPinRequest struct {
	Repo    string `json:"repo"`
	Path    string `json:"path"`
	Ref     string `json:"ref"`
	Scripts string `json:"scripts,omitempty"`
}

type SkillFile struct {
	Path   string `json:"path"`
	Script bool   `json:"script,omitempty"`
}

type SkillWarning struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

type SkillPinResponse struct {
	Repo          string         `json:"repo"`
	Path          string         `json:"path"`
	Ref           string         `json:"ref"`
	SourceURL     string         `json:"source_url"`
	Commit        string         `json:"commit"`
	Digest        string         `json:"digest"`
	Size          int64          `json:"size"`
	ScriptBearing bool           `json:"script_bearing"`
	Files         []SkillFile    `json:"files"`
	Warnings      []SkillWarning `json:"warnings,omitempty"`
}

type SkillDiffRequest struct {
	Repo      string `json:"repo"`
	Path      string `json:"path"`
	OldCommit string `json:"old_commit"`
	Ref       string `json:"ref"`
}

type SkillDiffResponse struct {
	OldCommit string `json:"old_commit"`
	NewCommit string `json:"new_commit"`
	Diff      string `json:"diff"`
	Truncated bool   `json:"truncated,omitempty"`
}

type SkillProblem struct {
	Digest     string                `json:"digest"`
	References []flow.SkillReference `json:"references,omitempty"`
}

type SkillVerifyResponse struct {
	Checked    int            `json:"checked"`
	Referenced int            `json:"referenced"`
	Tampered   []SkillProblem `json:"tampered"`
	Missing    []SkillProblem `json:"missing"`
}

type SkillListResponse struct {
	Skills []flow.SkillPin `json:"skills"`
}

type SkillRefResolution struct {
	Repo      string `json:"repo"`
	Path      string `json:"path"`
	Ref       string `json:"ref"`
	SourceURL string `json:"source_url"`
	Commit    string `json:"commit"`
}

type SkillAdmin interface {
	ResolveSkillRef(context.Context, string) (SkillRefResolution, error)
	PinSkill(context.Context, SkillPinRequest) (SkillPinResponse, error)
	DiffSkill(context.Context, SkillDiffRequest) (SkillDiffResponse, error)
	VerifySkills(context.Context, []flow.SkillReference) (SkillVerifyResponse, error)
}

func (s *Service) SkillAdmin(admin SkillAdmin) {
	s.skills.Store(&admin)
}

func (s *Service) skillAdmin() SkillAdmin {
	if admin := s.skills.Load(); admin != nil {
		return *admin
	}
	return nil
}

func (s *server) registerSkills(mux *routeMux, service *Service) {
	mux.HandleFunc("GET /v1/skills", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, SkillListResponse{Skills: s.eng.SkillRegistry()})
	})
	admin := func(w http.ResponseWriter, r *http.Request, into any) (SkillAdmin, bool) {
		if _, scoped := flow.RunGrantFrom(r.Context()); scoped {
			writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "a run token cannot manage skills"})
			return nil, false
		}
		auth := flow.VerifiedAuth(r.Context())
		operator := r.Context().Value(boardSessionKey{}) == nil && auth != nil && auth.Request == "" && slices.Contains(s.eng.Config().Operators, r.Header.Get(HeaderActor))
		if s.authEnabled && r.Context().Value(localRequest{}) != true && !operator {
			writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "skill management requires an instance operator"})
			return nil, false
		}
		a := service.skillAdmin()
		if a == nil {
			writeError(w, &flow.Error{Code: flow.CodeConflict, Message: "this server does not manage skills"})
			return nil, false
		}
		if into != nil {
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
			dec.DisallowUnknownFields()
			if err := dec.Decode(into); err != nil {
				writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "request body: " + err.Error()})
				return nil, false
			}
		}
		return a, true
	}
	mux.HandleFunc("POST /v1/skills/pin", func(w http.ResponseWriter, r *http.Request) {
		var req SkillPinRequest
		a, ok := admin(w, r, &req)
		if !ok {
			return
		}
		res, err := a.PinSkill(r.Context(), req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("POST /v1/skills/diff", func(w http.ResponseWriter, r *http.Request) {
		var req SkillDiffRequest
		a, ok := admin(w, r, &req)
		if !ok {
			return
		}
		res, err := a.DiffSkill(r.Context(), req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("POST /v1/skills/verify", func(w http.ResponseWriter, r *http.Request) {
		a, ok := admin(w, r, nil)
		if !ok {
			return
		}
		res, err := a.VerifySkills(r.Context(), s.eng.SkillReferences())
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
}
