package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/store"
)

var fetchSkill = skill.Fetch

// skillTokenMinter returns a read token and the web host of the App that minted it.
type skillTokenMinter func(ctx context.Context, owner, repo string) (token, host string, err error)

func (a *app) skillTokenMinter() skillTokenMinter {
	return func(ctx context.Context, owner, repo string) (string, string, error) {
		if err := a.loadGitHubApp(); err != nil {
			return "", "", err
		}
		if a.auth == nil || a.auth.source == nil {
			return "", "", errors.New("GitHub App is not configured")
		}
		token, err := a.auth.source.ScopedToken(ctx, owner, []string{owner + "/" + repo}, map[string]string{"contents": "read"})
		if err != nil {
			return "", "", err
		}
		return token, a.auth.source.WebURL(), nil
	}
}

func skillFetchOptions(ctx context.Context, cfg instance.Config, source instance.SkillSource, getenv func(string) string, mint skillTokenMinter) (skill.FetchOptions, error) {
	opts := skill.FetchOptions{URL: source.SourceURL(), Limits: cfg.SkillLimits()}
	if !source.GitHubApp {
		opts.TokenEnv, opts.Getenv = source.TokenEnv, getenv
		return opts, nil
	}
	owner, repo, _ := strings.Cut(source.Repo, "/")
	if mint == nil {
		return skill.FetchOptions{}, fmt.Errorf("skill source owner %q uses the GitHub App, which is not configured", owner)
	}
	token, host, err := mint(ctx, owner, repo)
	if err != nil {
		if errors.Is(err, githubapp.ErrNotInstalled) {
			return skill.FetchOptions{}, fmt.Errorf("skill source owner %q has no installation of the GitHub App", owner)
		}
		return skill.FetchOptions{}, fmt.Errorf("skill source owner %q: could not mint a read token: %s", owner, githubapp.Redact(err.Error()))
	}
	// The token goes only to the host that issued it; the pinned SourceURL stays config-derived.
	opts.URL = strings.TrimRight(host, "/") + "/" + source.Repo + ".git"
	opts.Token = token
	return opts, nil
}

func hydrateSkills(ctx context.Context, cfg instance.Config, st store.SkillStorage, getenv func(string) string, mint skillTokenMinter) (map[string]flow.SkillPin, error) {
	pins := map[string]flow.SkillPin{}
	for i, entry := range cfg.Skills {
		source, _ := cfg.SkillSource(entry.Repo)
		tuple := store.SkillVerifiedPin{SourceURL: source.SourceURL(), Path: entry.Path, CommitSHA: entry.Commit, Digest: entry.Digest}
		_, err := st.GetSkillVerifiedPin(ctx, tuple)
		cached := err == nil
		if err != nil && !errors.Is(err, store.ErrSkillNotFound) {
			return nil, fmt.Errorf("skills.%d: %w", i, err)
		}
		var blob store.SkillBlob
		if cached {
			blob, err = st.GetSkillBlob(ctx, entry.Digest)
			if err != nil {
				if !errors.Is(err, store.ErrSkillNotFound) && !errors.Is(err, skill.ErrVerification) && !errors.Is(err, skill.ErrLimit) {
					return nil, fmt.Errorf("skills.%d: %w", i, err)
				}
				cached = false
			}
		}
		if !cached {
			opts, err := skillFetchOptions(ctx, cfg, source, getenv, mint)
			if err != nil {
				return nil, fmt.Errorf("skills.%d: %w", i, err)
			}
			opts.Commit, opts.Path = entry.Commit, entry.Path
			fetched, err := fetchSkill(ctx, opts)
			if err != nil {
				return nil, fmt.Errorf("skills.%d: %w", i, err)
			}
			if fetched.Digest != entry.Digest {
				return nil, fmt.Errorf("skills.%d.digest: fetched content does not match", i)
			}
			blob = store.BlobRecord(fetched)
		}
		if blob.ScriptBearing && entry.Scripts != "sandboxed" {
			return nil, fmt.Errorf("skills.%d.scripts: script-bearing tree requires sandboxed", i)
		}
		if entry.Kind == instance.KindPlugin {
			report, err := skill.InspectPlugin(blob.Archive, cfg.SkillLimits())
			if err != nil {
				return nil, fmt.Errorf("skills.%d: %w", i, err)
			}
			if report.Executable && entry.Scripts != "sandboxed" {
				return nil, fmt.Errorf("skills.%d.scripts: plugin declares %s and requires sandboxed", i, strings.Join(report.Executables, ", "))
			}
		}
		if !cached {
			if err = st.PutSkillBlob(ctx, blob); err != nil {
				return nil, fmt.Errorf("skills.%d: %w", i, err)
			}
			if err = st.PutSkillVerifiedPin(ctx, tuple); err != nil {
				return nil, fmt.Errorf("skills.%d: %w", i, err)
			}
		}
		pin, err := cfg.ResolveSkill(entry.Name, true)
		if err != nil {
			return nil, fmt.Errorf("skills.%d: %w", i, err)
		}
		pins[entry.Name] = pin
	}
	return pins, nil
}
