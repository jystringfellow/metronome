package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

const (
	SkillRefNew        = "new"
	SkillRefRegistered = "registered"
	SkillRefMoved      = "moved"
)

type DispatcherSetRequest struct {
	flow.DispatcherPatch
	SkillRef    *string `json:"skill_ref,omitempty"`
	SkillCommit *string `json:"skill_commit,omitempty"`
}

type DispatcherSkillRequest struct {
	SkillRef string `json:"skill_ref"`
}

type DispatcherSkillPreview struct {
	Status string `json:"status"`
	Name   string `json:"name"`
	SkillRefResolution
	OldCommit string `json:"old_commit,omitempty"`
	Diff      string `json:"diff,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

func (s *server) dispatcherSkillAdmin() (SkillAdmin, error) {
	if s.service != nil {
		if admin := s.service.skillAdmin(); admin != nil {
			return admin, nil
		}
	}
	return nil, &flow.Error{Code: flow.CodeConflict, Message: "this server does not manage skills"}
}

func (s *server) planSkillRef(ctx context.Context, actor, ws, name, ref string, withDiff bool) (DispatcherSkillPreview, flow.SkillPin, error) {
	var preview DispatcherSkillPreview
	if err := s.eng.CanManageWorkstream(ctx, actor, ws); err != nil {
		return preview, flow.SkillPin{}, err
	}
	admin, err := s.dispatcherSkillAdmin()
	if err != nil {
		return preview, flow.SkillPin{}, err
	}
	exists, bound := false, ""
	var own flow.SkillPin
	s.eng.View(func(st *flow.State) {
		if w := st.Workstreams[ws]; w != nil && w.Dispatchers[name] != nil {
			d := w.Dispatchers[name]
			exists, bound, own = true, d.Skill, d.SkillPin
			if d.Pending != nil {
				bound, own = d.Pending.Spec.Skill, d.Pending.SkillPin
			}
		}
	})
	if !exists {
		return preview, flow.SkillPin{}, &flow.Error{Code: flow.CodeNotFound, Message: fmt.Sprintf("unknown dispatcher %q", name)}
	}
	target, err := admin.ResolveSkillRef(ctx, ref)
	if err != nil {
		return preview, flow.SkillPin{}, err
	}
	preview.SkillRefResolution = target
	var candidates []flow.SkillPin
	var byReference map[string]bool
	var taken *flow.SkillPin
	derived := path.Base(target.Path)
	s.eng.View(func(st *flow.State) {
		for _, pin := range st.Skills {
			if pin.Repo == target.Repo && pin.Path == target.Path {
				candidates = append(candidates, pin)
			}
		}
		if pin, ok := st.Skills[derived]; ok {
			taken = &pin
		}
		byReference = map[string]bool{}
		for skillName, set := range st.SkillsByReference {
			byReference[skillName] = set
		}
	})
	slices.SortFunc(candidates, func(a, b flow.SkillPin) int {
		if (a.Name == bound) != (b.Name == bound) {
			if a.Name == bound {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	// A dispatcher keeps its own commit when the shared entry moves, so compare against that commit too.
	ownMoved := bound != "" && own.Repo == target.Repo && own.Path == target.Path && own.Commit != "" && own.Commit != target.Commit
	diff := func(old string) error {
		if !withDiff {
			return nil
		}
		diff, err := admin.DiffSkill(ctx, SkillDiffRequest{Repo: target.Repo, Path: target.Path, OldCommit: old, Ref: target.Commit})
		if err != nil {
			return err
		}
		preview.Diff, preview.Truncated = diff.Diff, diff.Truncated
		return nil
	}
	if i := slices.IndexFunc(candidates, func(pin flow.SkillPin) bool { return pin.Commit == target.Commit }); i >= 0 {
		preview.Status, preview.Name = SkillRefRegistered, candidates[i].Name
		if ownMoved {
			preview.Status, preview.OldCommit = SkillRefMoved, own.Commit
			if err := diff(own.Commit); err != nil {
				return preview, flow.SkillPin{}, err
			}
		}
		return preview, candidates[i], nil
	}
	if bound != "" && own.Name == bound && own.Repo == target.Repo && own.Path == target.Path && own.Commit == target.Commit && byReference[bound] {
		preview.Status, preview.Name = SkillRefRegistered, bound
		return preview, own, nil
	}
	if len(candidates) > 0 {
		existing := candidates[0]
		preview.Status, preview.Name, preview.OldCommit = SkillRefMoved, existing.Name, existing.Commit
		if !byReference[existing.Name] {
			return preview, flow.SkillPin{}, &flow.Error{Code: flow.CodeConflict, Message: fmt.Sprintf("skill %q is declared in the instance file at %s and %s now resolves to %s; re-pin it with skill update", existing.Name, existing.Commit, target.Ref, target.Commit)}
		}
		if ownMoved {
			preview.OldCommit = own.Commit
		}
		if err := diff(preview.OldCommit); err != nil {
			return preview, flow.SkillPin{}, err
		}
		return preview, existing, nil
	}
	if !flow.ValidWorkstreamName(derived) {
		return preview, flow.SkillPin{}, &flow.Error{Code: flow.CodeInvalid, Message: "cannot name a skill after path " + target.Path + "; register it with skill add"}
	}
	if taken != nil {
		return preview, flow.SkillPin{}, &flow.Error{Code: flow.CodeConflict, Message: fmt.Sprintf("skill name %q is already registered for %s//%s; register this skill with skill add under another name", derived, taken.Repo, taken.Path)}
	}
	preview.Status, preview.Name = SkillRefNew, derived
	return preview, flow.SkillPin{}, nil
}

func (s *server) bindSkillRef(ctx context.Context, actor, requestID, ws, name string, req DispatcherSetRequest) (flow.Result, error) {
	if req.Skill != nil {
		return flow.Result{}, &flow.Error{Code: flow.CodeInvalid, Message: "skill and skill_ref cannot be used together"}
	}
	// The ref may have moved since this request committed; a retry replays the original bind instead of re-resolving it.
	if s.eng.Seen(requestID) {
		return s.eng.BindDispatcherSkill(ctx, actor, requestID, ws, name, req.DispatcherPatch, flow.SkillPin{}, "")
	}
	plan, existing, err := s.planSkillRef(ctx, actor, ws, name, *req.SkillRef, false)
	if err != nil {
		return flow.Result{}, err
	}
	if req.SkillCommit != nil && strings.ToLower(*req.SkillCommit) != plan.Commit {
		return flow.Result{}, &flow.Error{Code: flow.CodeConflict, Message: plan.Ref + " now resolves to " + plan.Commit + ", not the reviewed " + *req.SkillCommit + "; review it again; nothing changed"}
	}
	if plan.Status == SkillRefMoved && req.SkillCommit == nil {
		return flow.Result{}, &flow.Error{Code: flow.CodeConflict, Message: fmt.Sprintf("skill %q is pinned at %s and %s now resolves to %s; review the diff and confirm the new commit; nothing changed", plan.Name, plan.OldCommit, plan.Ref, plan.Commit)}
	}
	pin := existing
	if existing.Commit != plan.Commit {
		admin, err := s.dispatcherSkillAdmin()
		if err != nil {
			return flow.Result{}, err
		}
		scripts := "sandboxed"
		if plan.Status == SkillRefMoved {
			scripts = existing.Scripts
		}
		res, err := admin.PinSkill(ctx, SkillPinRequest{Repo: plan.Repo, Path: plan.Path, Ref: plan.Commit, Scripts: scripts})
		if err != nil {
			return flow.Result{}, err
		}
		if plan.Status == SkillRefNew {
			scripts = "none"
			if res.ScriptBearing {
				scripts = "sandboxed"
			}
		}
		if scripts == "" {
			scripts = "none"
		}
		pin = flow.SkillPin{Name: plan.Name, Repo: plan.Repo, SourceURL: res.SourceURL, Path: plan.Path, Commit: res.Commit, Digest: res.Digest, Scripts: scripts}
	}
	return s.eng.BindDispatcherSkill(ctx, actor, requestID, ws, name, req.DispatcherPatch, pin, existing.Commit)
}

func (s *server) previewDispatcherSkill(w http.ResponseWriter, r *http.Request) {
	var req DispatcherSkillRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "request body: " + err.Error()})
		return
	}
	preview, _, err := s.planSkillRef(r.Context(), r.Header.Get(HeaderActor), r.PathValue("name"), r.PathValue("loop"), req.SkillRef, true)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}
