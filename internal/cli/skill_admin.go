package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/store"
)

type skillBlobLister interface {
	SkillBlobDigests(context.Context) ([]string, error)
}

type skillAdmin struct {
	cfg     instance.Config
	storage store.SkillStorage
	getenv  func(string) string
	mint    skillTokenMinter
}

func skillInvalid(format string, args ...any) error {
	return &flow.Error{Code: flow.CodeInvalid, Message: fmt.Sprintf(format, args...)}
}

func (s *skillAdmin) source(ctx context.Context, repo, path string) (skill.FetchOptions, string, error) {
	source, err := s.cfg.AllowedSkillSource(repo)
	if err != nil {
		return skill.FetchOptions{}, "", skillInvalid("%v", err)
	}
	if path == "" || !source.SkillPathAllowed(path) {
		return skill.FetchOptions{}, "", skillInvalid("skill path %q is invalid or outside the source's path_prefix", path)
	}
	opts, err := skillFetchOptions(ctx, s.cfg, source, s.getenv, s.mint)
	if err != nil {
		return skill.FetchOptions{}, "", skillInvalid("%v", err)
	}
	opts.Path = path
	return opts, source.SourceURL(), nil
}

func (s *skillAdmin) ResolveSkillRef(ctx context.Context, ref string) (api.SkillRefResolution, error) {
	repo, path, name, ok, err := instance.ParseSkillRef(ref)
	if err != nil {
		return api.SkillRefResolution{}, skillInvalid("%v", err)
	}
	if !ok {
		return api.SkillRefResolution{}, skillInvalid("skill reference must be owner/repo//path@ref; the CLI resolves catalog names through skill_resolver")
	}
	opts, sourceURL, err := s.source(ctx, repo, path)
	if err != nil {
		return api.SkillRefResolution{}, err
	}
	commit, err := skill.ResolveRef(ctx, opts, name)
	if err != nil {
		return api.SkillRefResolution{}, &flow.Error{Code: flow.CodeConflict, Message: "skill ref " + name + " was not found in " + repo + ": " + err.Error()}
	}
	return api.SkillRefResolution{Repo: repo, Path: path, Ref: name, SourceURL: sourceURL, Commit: commit}, nil
}

func (s *skillAdmin) PinSkill(ctx context.Context, req api.SkillPinRequest) (api.SkillPinResponse, error) {
	opts, sourceURL, err := s.source(ctx, req.Repo, req.Path)
	if err != nil {
		return api.SkillPinResponse{}, err
	}
	if req.Scripts != "" && req.Scripts != "none" && req.Scripts != "sandboxed" {
		return api.SkillPinResponse{}, skillInvalid("scripts must be none or sandboxed")
	}
	if !skill.ValidRef(req.Ref) {
		return api.SkillPinResponse{}, skillInvalid("invalid skill ref")
	}
	commit, err := skill.ResolveRef(ctx, opts, req.Ref)
	if err != nil {
		return api.SkillPinResponse{}, &flow.Error{Code: flow.CodeConflict, Message: "resolve " + req.Ref + ": " + err.Error()}
	}
	opts.Commit = commit
	blob, err := fetchSkill(ctx, opts)
	if err != nil {
		return api.SkillPinResponse{}, &flow.Error{Code: flow.CodeConflict, Message: "fetch " + req.Repo + "//" + req.Path + "@" + commit + ": " + err.Error()}
	}
	if blob.ScriptBearing && req.Scripts != "sandboxed" {
		return api.SkillPinResponse{}, skillInvalid("script-bearing tree cannot be registered scripts: none; register it scripts: sandboxed (script files: %s)", strings.Join(blob.Scripts, ", "))
	}
	if err = s.storage.PutSkillBlob(ctx, store.BlobRecord(blob)); err != nil {
		return api.SkillPinResponse{}, err
	}
	if err = s.storage.PutSkillVerifiedPin(ctx, store.SkillVerifiedPin{SourceURL: sourceURL, Path: opts.Path, CommitSHA: commit, Digest: blob.Digest}); err != nil {
		return api.SkillPinResponse{}, err
	}
	res := api.SkillPinResponse{Repo: req.Repo, Path: req.Path, Ref: req.Ref, SourceURL: sourceURL, Commit: commit, Digest: blob.Digest, Size: blob.Size, ScriptBearing: blob.ScriptBearing, Files: []api.SkillFile{}}
	for _, file := range blob.Files {
		res.Files = append(res.Files, api.SkillFile{Path: file, Script: slices.Contains(blob.Scripts, file)})
	}
	for _, w := range blob.Warnings {
		res.Warnings = append(res.Warnings, api.SkillWarning{Field: w.Field, Message: w.Message})
	}
	return res, nil
}

func (s *skillAdmin) DiffSkill(ctx context.Context, req api.SkillDiffRequest) (api.SkillDiffResponse, error) {
	opts, _, err := s.source(ctx, req.Repo, req.Path)
	if err != nil {
		return api.SkillDiffResponse{}, err
	}
	if !skill.ValidCommit(req.OldCommit) {
		return api.SkillDiffResponse{}, skillInvalid("old commit must be a full 40-character SHA")
	}
	if !skill.ValidRef(req.Ref) {
		return api.SkillDiffResponse{}, skillInvalid("invalid skill ref")
	}
	commit, err := skill.ResolveRef(ctx, opts, req.Ref)
	if err != nil {
		return api.SkillDiffResponse{}, &flow.Error{Code: flow.CodeConflict, Message: "resolve " + req.Ref + ": " + err.Error()}
	}
	diff, truncated, err := skill.Diff(ctx, opts, strings.ToLower(req.OldCommit), commit, 0)
	if err != nil {
		return api.SkillDiffResponse{}, &flow.Error{Code: flow.CodeConflict, Message: "diff: " + err.Error()}
	}
	return api.SkillDiffResponse{OldCommit: strings.ToLower(req.OldCommit), NewCommit: commit, Diff: diff, Truncated: truncated}, nil
}

func (s *skillAdmin) VerifySkills(ctx context.Context, refs []flow.SkillReference) (api.SkillVerifyResponse, error) {
	lister, ok := s.storage.(skillBlobLister)
	if !ok {
		return api.SkillVerifyResponse{}, &flow.Error{Code: flow.CodeConflict, Message: "store cannot list skill blobs"}
	}
	digests, err := lister.SkillBlobDigests(ctx)
	if err != nil {
		return api.SkillVerifyResponse{}, err
	}
	res := api.SkillVerifyResponse{Tampered: []api.SkillProblem{}, Missing: []api.SkillProblem{}}
	valid, tampered := map[string]bool{}, map[string]int{}
	for _, digest := range digests {
		_, err := s.storage.GetSkillBlob(ctx, digest)
		switch {
		case err == nil:
			valid[digest] = true
		case errors.Is(err, store.ErrSkillNotFound):
			continue
		case errors.Is(err, skill.ErrVerification) || errors.Is(err, skill.ErrLimit):
			tampered[digest] = len(res.Tampered)
			res.Tampered = append(res.Tampered, api.SkillProblem{Digest: digest})
		default:
			return api.SkillVerifyResponse{}, err
		}
		res.Checked++
	}
	missing := map[string]int{}
	referenced := map[string]bool{}
	for _, ref := range refs {
		referenced[ref.Digest] = true
		if i, ok := tampered[ref.Digest]; ok {
			res.Tampered[i].References = append(res.Tampered[i].References, ref)
			continue
		}
		if valid[ref.Digest] {
			continue
		}
		i, ok := missing[ref.Digest]
		if !ok {
			i = len(res.Missing)
			missing[ref.Digest] = i
			res.Missing = append(res.Missing, api.SkillProblem{Digest: ref.Digest})
		}
		res.Missing[i].References = append(res.Missing[i].References, ref)
	}
	res.Referenced = len(referenced)
	return res, nil
}
