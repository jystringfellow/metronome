package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/store"
)

var fetchSkill = skill.Fetch

func hydrateSkills(ctx context.Context, cfg instance.Config, st store.SkillStorage, getenv func(string) string) (map[string]flow.SkillPin, error) {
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
			fetched, err := fetchSkill(ctx, skill.FetchOptions{URL: source.SourceURL(), Commit: entry.Commit, Path: entry.Path, TokenEnv: source.TokenEnv, Getenv: getenv, Limits: cfg.SkillLimits()})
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
