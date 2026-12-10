package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

func (a *app) dispatcherSkillRef(ctx context.Context, w io.Writer, value, configPath string) (string, error) {
	if _, _, _, ok, err := instance.ParseSkillRef(value); err != nil {
		return "", usagef("%v", err)
	} else if ok {
		return value, nil
	}
	var registry api.SkillListResponse
	if err := a.client.Get(ctx, "/v1/skills", &registry); err != nil {
		return "", err
	}
	if slices.ContainsFunc(registry.Skills, func(pin flow.SkillPin) bool { return pin.Name == value }) {
		return "", nil
	}
	if configPath == "" {
		return "", usagef("%q is neither a registered skill nor owner/repo//path@ref; pass --config FILE to resolve a catalog name through skill_resolver", value)
	}
	cfg, err := instance.Load(configPath)
	if err != nil {
		return "", err
	}
	resolved, err := a.resolveSkillQuery(ctx, cfg, value)
	if err != nil {
		return "", err
	}
	repo, path, _, ok, err := instance.ParseSkillRef(resolved)
	if !ok || err != nil {
		return "", fmt.Errorf("skill_resolver output %q is not owner/repo//path@ref", resolved)
	}
	source, ok := cfg.SkillSource(repo)
	if !ok {
		return "", fmt.Errorf("skill source %q is not allowlisted in skill_sources", repo)
	}
	if !source.SkillPathAllowed(path) {
		return "", fmt.Errorf("skill path %q is outside the source's path_prefix", path)
	}
	fmt.Fprintf(w, "skill_resolver: %s -> %s\n", value, resolved)
	return resolved, nil
}

func (a *app) previewDispatcherSkill(ctx context.Context, w io.Writer, dispatcher, ref string, yes bool) (api.DispatcherSkillPreview, error) {
	var preview api.DispatcherSkillPreview
	if err := a.client.Post(ctx, dispatcher+"/skill-preview", "", api.DispatcherSkillRequest{SkillRef: ref}, &preview); err != nil {
		return preview, err
	}
	if preview.Status != api.SkillRefMoved {
		return preview, nil
	}
	fmt.Fprintf(w, "diff %s..%s (%s//%s)\n", preview.OldCommit, preview.Commit, preview.Repo, preview.Path)
	if preview.Diff == "" {
		fmt.Fprintln(w, "no content changes")
	} else {
		fmt.Fprint(w, preview.Diff)
		if !strings.HasSuffix(preview.Diff, "\n") {
			fmt.Fprintln(w)
		}
	}
	if preview.Truncated {
		fmt.Fprintln(w, "(diff truncated)")
	}
	if yes {
		return preview, nil
	}
	notConfirmed := fmt.Errorf("re-pin of skill %s to %s not confirmed; nothing changed", preview.Name, preview.Commit)
	if !a.terminal() {
		return preview, usagef("no terminal to confirm on; review the diff and rerun with --yes; nothing changed")
	}
	fmt.Fprintf(a.errOut, "Re-pin skill %s from %s to %s? [y/N] ", preview.Name, preview.OldCommit, preview.Commit)
	line, err := bufio.NewReader(a.stdin).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	if err != nil && err != io.EOF || answer != "y" && answer != "yes" {
		return preview, notConfirmed
	}
	return preview, nil
}

func printSkillBinding(w io.Writer, binding flow.SkillBinding, change *flow.DispatcherChange) {
	pin := binding.Pin
	switch binding.Outcome {
	case flow.SkillBindingRegistered:
		fmt.Fprintf(w, "registered skill %s: %s//%s\n", pin.Name, pin.Repo, pin.Path)
	case flow.SkillBindingUpdated:
		fmt.Fprintf(w, "re-pinned skill %s: %s//%s from %s\n", pin.Name, pin.Repo, pin.Path, binding.OldCommit)
	default:
		fmt.Fprintf(w, "skill %s is already registered at %s; the registry is unchanged\n", pin.Name, pin.Commit)
	}
	fmt.Fprintf(w, "commit  %s\ndigest  %s\nscripts %s\n", pin.Commit, pin.Digest, pin.Scripts)
	if binding.Outcome == flow.SkillBindingBound && change != nil && change.Outcome == "unchanged" {
		fmt.Fprintln(w, "dispatcher already bound to this pin; nothing else changed")
	}
}
