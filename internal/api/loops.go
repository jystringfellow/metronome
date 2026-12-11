package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
)

type CollaboratorsResponse struct {
	Collaborators []string `json:"collaborators"`
}

type AccessRequestsResponse struct {
	Requests  []flow.AccessRequest `json:"requests"`
	CanDecide bool                 `json:"can_decide"`
}

type AccessRequestBody struct {
	Message string `json:"message,omitempty"`
}

type AccessDecisionBody struct {
	Reason string `json:"reason,omitempty"`
}

type OwnersResponse struct {
	Owners []string `json:"owners"`
}

type PeopleSuggestionsResponse struct {
	People []string `json:"people"`
}

type MembersResponse struct {
	Members []flow.MemberView `json:"members"`
}

type RepoRenameRequest struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type OwnerRequest struct {
	Actor string `json:"actor"`
}

type DispatcherView struct {
	flow.StoredDispatcher
	Paused bool `json:"paused"`
}

type PublisherView struct {
	flow.StoredPublisher
	Notes []string `json:"notes,omitempty"`
}

func StoredPublisherLoopName(workstream, name string) string {
	return "stored publisher " + workstream + "/" + name
}

type SourceView struct {
	flow.StoredSource
	StateMap      map[string]string            `json:"state_map,omitzero"`
	TypeStateMaps map[string]map[string]string `json:"type_state_maps,omitempty"`
}

func listSources(eng *flow.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		var views []SourceView
		eng.View(func(st *flow.State) {
			ws := st.Workstreams[name]
			if ws == nil {
				return
			}
			views = make([]SourceView, 0, len(ws.Sources))
			for _, sourceName := range slices.Sorted(maps.Keys(ws.Sources)) {
				source := *ws.Sources[sourceName]
				source.Params = maps.Clone(source.Params)
				views = append(views, SourceView{StoredSource: source})
			}
		})
		if views == nil {
			writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "unknown workstream"})
			return
		}
		for index := range views {
			mapping := eng.SourceStateMap(name, views[index].StoredSource)
			views[index].StateMap, views[index].TypeStateMaps = mapping.Fallback, mapping.ByType
		}
		writeJSON(w, http.StatusOK, views)
	}
}

func managementCommand[T any](fn func(*http.Request, call, T) (flow.Result, error), defaults ...func() T) http.HandlerFunc {
	return decodeCommand(fn, func(w http.ResponseWriter, r *http.Request, req *T) error {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			return err
		}
		if !utf8.Valid(body) {
			return errors.New("expected UTF-8 JSON")
		}
		if len(defaults) != 0 {
			*req = defaults[0]()
		}
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(req); err != nil {
			var field *json.UnmarshalTypeError
			// Older Go releases prefix the field with the embedded struct name.
			if errors.As(err, &field) && slices.Contains([]string{"command", "SourceSpec.command", "SourcePatch.command", "DispatcherPatch.SourcePatch.command", "PublisherSpec.SourceSpec.command", "PublisherPatch.SourcePatch.command"}, field.Field) {
				return errors.New("raw commands are not accepted; name a command registered by the operator")
			}
			return errors.New("invalid or unknown management fields")
		}
		if err := dec.Decode(new(any)); err != io.EOF {
			return errors.New("expected exactly one JSON value")
		}
		return nil
	})
}

func managementRead[T any](eng *flow.Engine, view func(*flow.Workstream) T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		eng.View(func(st *flow.State) {
			ws := st.Workstreams[r.PathValue("name")]
			if ws == nil {
				writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "unknown workstream"})
				return
			}
			writeJSON(w, http.StatusOK, view(ws))
		})
	}
}

func registerLoopRoutes[S, P any](mux *routeMux, kind string,
	list http.HandlerFunc,
	add func(context.Context, string, string, string, S) (flow.Result, error),
	set func(context.Context, string, string, string, string, P) (flow.Result, error),
	remove func(context.Context, string, string, string, string) (flow.Result, error),
	defaults ...func() S,
) {
	path := "/v1/workstreams/{name}/" + kind
	mux.HandleFunc("GET "+path, list)
	mux.HandleFunc("POST "+path, managementCommand(func(r *http.Request, c call, spec S) (flow.Result, error) {
		return add(r.Context(), c.actor, c.requestID, r.PathValue("name"), spec)
	}, defaults...))
	mux.HandleFunc("POST "+path+"/{loop}", managementCommand(func(r *http.Request, c call, patch P) (flow.Result, error) {
		return set(r.Context(), c.actor, c.requestID, r.PathValue("name"), r.PathValue("loop"), patch)
	}))
	mux.HandleFunc("POST "+path+"/{loop}/remove", managementCommand(func(r *http.Request, c call, _ struct{}) (flow.Result, error) {
		return remove(r.Context(), c.actor, c.requestID, r.PathValue("name"), r.PathValue("loop"))
	}))
}

const DefaultDispatcherCancelWait = 10 * time.Second

type DispatcherCanceller func(ctx context.Context, staged flow.DispatcherChange, pendingSeq int64) *flow.DispatcherChange

func (s *server) setDispatcher(ctx context.Context, actor, requestID, ws, name string, req DispatcherSetRequest) (flow.Result, error) {
	var result flow.Result
	var err error
	switch {
	case req.SkillRef != nil:
		result, err = s.bindSkillRef(ctx, actor, requestID, ws, name, req)
	case req.SkillCommit != nil:
		return flow.Result{}, &flow.Error{Code: flow.CodeInvalid, Message: "skill_commit requires skill_ref"}
	default:
		result, err = s.eng.SetDispatcher(ctx, actor, requestID, ws, name, req.DispatcherPatch)
	}
	if err != nil || result.Dispatcher == nil {
		return result, err
	}
	var pendingSeq int64
	for _, ev := range result.Events {
		if ev.Type == flow.EvDispatcherUpdatePending {
			pendingSeq = ev.Seq
		}
	}
	if pendingSeq == 0 || s.service == nil {
		return result, nil
	}
	canceller, wait := s.service.dispatcherCanceller()
	if canceller == nil {
		return result, nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if change := canceller(waitCtx, *result.Dispatcher, pendingSeq); change != nil {
		result.Dispatcher = change
	}
	return result, nil
}

func (s *server) registerManagement(mux *routeMux) {
	eng := s.eng
	mux.HandleFunc("POST /v1/repos/rename", managementCommand(func(r *http.Request, c call, req RepoRenameRequest) (flow.Result, error) {
		return eng.RenameRepo(r.Context(), c.actor, c.requestID, req.From, req.To)
	}))
	for action, fn := range map[string]func(context.Context, string, string, string) (flow.Result, error){"archive": eng.ArchiveWorkstream, "unarchive": eng.UnarchiveWorkstream} {
		mux.HandleFunc("POST /v1/workstreams/{name}/"+action, managementCommand(func(r *http.Request, c call, _ struct{}) (flow.Result, error) {
			return fn(r.Context(), c.actor, c.requestID, r.PathValue("name"))
		}))
	}
	mux.HandleFunc("POST /v1/workstreams/{name}/sources/{loop}/adopt", s.adoptSource)
	const owners = "/v1/workstreams/{name}/owners"
	mux.HandleFunc("GET "+owners, managementRead(eng, func(ws *flow.Workstream) OwnersResponse {
		return OwnersResponse{Owners: append([]string{}, ws.Owners...)}
	}))
	mux.HandleFunc("POST "+owners+"/add", managementCommand(func(r *http.Request, c call, req OwnerRequest) (flow.Result, error) {
		if _, board := r.Context().Value(boardSessionKey{}).(boardSession); board {
			return eng.AddOwnerCheckingMember(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.Actor)
		}
		return eng.AddOwner(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.Actor)
	}))
	mux.HandleFunc("POST "+owners+"/remove", managementCommand(func(r *http.Request, c call, req OwnerRequest) (flow.Result, error) {
		if _, board := r.Context().Value(boardSessionKey{}).(boardSession); board {
			return eng.RemoveOwnerKeepingOne(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.Actor)
		}
		return eng.RemoveOwner(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.Actor)
	}))
	mux.HandleFunc("GET /v1/workstreams/{name}/people/suggestions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		people, err := eng.PeopleSuggestions(r.Context(), r.Header.Get(HeaderActor), r.PathValue("name"), r.URL.Query().Get("q"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, PeopleSuggestionsResponse{People: people})
	})
	const members = "/v1/workstreams/{name}/members"
	mux.HandleFunc("GET "+members, func(w http.ResponseWriter, r *http.Request) {
		eng.View(func(st *flow.State) {
			name := r.PathValue("name")
			if st.Workstreams[name] == nil {
				writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "unknown workstream"})
				return
			}
			writeJSON(w, http.StatusOK, MembersResponse{Members: st.WorkstreamMembers(eng.Config(), name)})
		})
	})
	for action, fn := range map[string]func(context.Context, string, string, string, string) (flow.Result, error){
		"add": eng.AddMember, "remove": eng.RemoveMember,
	} {
		mux.HandleFunc("POST "+members+"/"+action, managementCommand(func(r *http.Request, c call, req OwnerRequest) (flow.Result, error) {
			return fn(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.Actor)
		}))
	}
	const collaborators = "/v1/workstreams/{name}/collaborators"
	mux.HandleFunc("GET "+collaborators, func(w http.ResponseWriter, r *http.Request) {
		eng.View(func(st *flow.State) {
			name := r.PathValue("name")
			if st.Workstreams[name] == nil {
				writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "unknown workstream"})
				return
			}
			writeJSON(w, http.StatusOK, CollaboratorsResponse{Collaborators: st.ActiveCollaborators(eng.Config(), name)})
		})
	})
	for action, fn := range map[string]func(context.Context, string, string, string, string) (flow.Result, error){
		"add": eng.AddCollaborator, "remove": eng.RemoveCollaborator,
	} {
		mux.HandleFunc("POST "+collaborators+"/"+action, managementCommand(func(r *http.Request, c call, req OwnerRequest) (flow.Result, error) {
			return fn(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.Actor)
		}))
	}
	const access = "/v1/workstreams/{name}/access"
	mux.HandleFunc("GET "+access, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		eng.View(func(st *flow.State) {
			name, viewer := r.PathValue("name"), r.Header.Get(HeaderActor)
			if st.Workstreams[name] == nil {
				writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "unknown workstream"})
				return
			}
			writeJSON(w, http.StatusOK, AccessRequestsResponse{Requests: st.AccessRequestsFor(eng.Config(), name, viewer), CanDecide: st.CanDecideAccess(eng.Config(), name, viewer)})
		})
	})
	mux.HandleFunc("POST "+access+"/request", managementCommand(func(r *http.Request, c call, req AccessRequestBody) (flow.Result, error) {
		return eng.RequestAccess(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.Message)
	}))
	for action, fn := range map[string]func(context.Context, string, string, string, string, string) (flow.Result, error){
		"approve": eng.ApproveAccess, "decline": eng.DeclineAccess,
	} {
		mux.HandleFunc("POST "+access+"/{id}/"+action, managementCommand(func(r *http.Request, c call, req AccessDecisionBody) (flow.Result, error) {
			return fn(r.Context(), c.actor, c.requestID, r.PathValue("name"), r.PathValue("id"), req.Reason)
		}))
	}
	mux.HandleFunc("POST "+access+"/{id}/withdraw", managementCommand(func(r *http.Request, c call, _ struct{}) (flow.Result, error) {
		return eng.WithdrawAccess(r.Context(), c.actor, c.requestID, r.PathValue("name"), r.PathValue("id"))
	}))
	registerLoopRoutes(mux, "sources", listSources(eng), eng.AddSource, eng.SetSource, eng.RemoveSource)
	registerLoopRoutes(mux, "dispatchers", managementRead(eng, func(ws *flow.Workstream) []DispatcherView {
		views := make([]DispatcherView, 0, len(ws.Dispatchers))
		for _, name := range slices.Sorted(maps.Keys(ws.Dispatchers)) {
			views = append(views, DispatcherView{StoredDispatcher: *ws.Dispatchers[name], Paused: ws.Paused[name]})
		}
		return views
	}), eng.AddDispatcher, s.setDispatcher, eng.RemoveDispatcher, flow.DefaultDispatcherSpec)
	const dispatcher = "/v1/workstreams/{name}/dispatchers/{loop}"
	for action, fn := range map[string]func(context.Context, string, string, string, string) (flow.Result, error){
		"pause": eng.PauseDispatcher, "resume": eng.ResumeDispatcher,
	} {
		mux.HandleFunc("POST "+dispatcher+"/"+action, managementCommand(func(r *http.Request, c call, _ struct{}) (flow.Result, error) {
			return fn(r.Context(), c.actor, c.requestID, r.PathValue("name"), r.PathValue("loop"))
		}))
	}
	registerLoopRoutes(mux, "publishers", managementRead(eng, func(ws *flow.Workstream) []PublisherView {
		notes := map[string][]string{}
		if s.health != nil {
			for _, loop := range s.health.Snapshot().Loops {
				if loop.Origin == "stored" && loop.Kind == "publish" && loop.Workstream == ws.Name && loop.Name == StoredPublisherLoopName(ws.Name, loop.Target) {
					notes[loop.Target] = loop.Notes
				}
			}
		}
		views := make([]PublisherView, 0, len(ws.Publishers))
		for _, name := range slices.Sorted(maps.Keys(ws.Publishers)) {
			view := *ws.Publishers[name]
			view.Params = maps.Clone(view.Params)
			views = append(views, PublisherView{StoredPublisher: view, Notes: notes[name]})
		}
		return views
	}), eng.AddPublisher, eng.SetPublisher, eng.RemovePublisher, flow.DefaultPublisherSpec)
	for action, fn := range map[string]func(context.Context, string, string, string, string) (flow.Result, error){
		"pause": eng.PausePublisher, "resume": eng.ResumePublisher,
	} {
		mux.HandleFunc("POST /v1/workstreams/{name}/publishers/{loop}/"+action, managementCommand(func(r *http.Request, c call, _ struct{}) (flow.Result, error) {
			return fn(r.Context(), c.actor, c.requestID, r.PathValue("name"), r.PathValue("loop"))
		}))
	}
	mux.HandleFunc("POST "+dispatcher+"/skill-preview", s.previewDispatcherSkill)
	mux.HandleFunc("GET "+dispatcher+"/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		status, err := eng.DispatcherStatus(r.PathValue("name"), r.PathValue("loop"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	})
}
