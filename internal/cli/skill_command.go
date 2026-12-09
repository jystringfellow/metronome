package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
)

const skillUsage = "usage: skill list [--json] | skill add NAME OWNER/REPO//PATH@REF|CATALOG-NAME --config FILE [--scripts none|sandboxed] [--print] | skill update NAME [@REF] --config FILE [--scripts none|sandboxed] [--print] | skill verify [--json]"

var skillResolverTimeout = 30 * time.Second

func (a *app) skillCommand(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef(skillUsage)
	}
	switch args[0] {
	case "list":
		return a.skillList(ctx, args[1:])
	case "add", "update":
		return a.skillPin(ctx, args[0], args[1:])
	case "verify":
		return a.skillVerify(ctx, args[1:])
	}
	return usagef(skillUsage)
}

func (a *app) skillList(ctx context.Context, args []string) error {
	fs := newFlags("skill list")
	asJSON := fs.Bool("json", false, "")
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	var res api.SkillListResponse
	if err := a.client.Get(ctx, "/v1/skills", &res); err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(a.out, res)
	}
	if len(res.Skills) == 0 {
		fmt.Fprintln(a.out, "no skills registered")
		return nil
	}
	tw := tabwriter.NewWriter(a.out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSOURCE\tPATH\tDIGEST\tSCRIPTS")
	for _, pin := range res.Skills {
		ref, _, _ := strings.Cut(flow.SkillRef(pin), " ")
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", pin.Name, ref, pin.Path, pin.Digest, pin.Scripts)
	}
	return tw.Flush()
}

func (a *app) skillVerify(ctx context.Context, args []string) error {
	fs := newFlags("skill verify")
	asJSON := fs.Bool("json", false, "")
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	var res api.SkillVerifyResponse
	if err := a.client.Post(ctx, "/v1/skills/verify", a.requestID, nil, &res); err != nil {
		return err
	}
	if *asJSON {
		if err := writeJSON(a.out, res); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(a.out, "checked %d stored skill blob(s); %d referenced digest(s)\n", res.Checked, res.Referenced)
		for _, p := range res.Tampered {
			fmt.Fprintf(a.out, "tampered %s%s\n", p.Digest, skillReferenceText(p.References))
		}
		for _, p := range res.Missing {
			fmt.Fprintf(a.out, "missing %s%s\n", p.Digest, skillReferenceText(p.References))
		}
	}
	if len(res.Tampered) > 0 || len(res.Missing) > 0 {
		return fmt.Errorf("%d tampered and %d missing skill blob(s)", len(res.Tampered), len(res.Missing))
	}
	if !*asJSON {
		fmt.Fprintln(a.out, "all skill blobs verify")
	}
	return nil
}

func skillReferenceText(refs []flow.SkillReference) string {
	if len(refs) == 0 {
		return " (unreferenced)"
	}
	parts := make([]string, len(refs))
	for i, ref := range refs {
		parts[i] = strings.ReplaceAll(ref.Kind, "_", " ") + " " + ref.Name
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

func (a *app) skillPin(ctx context.Context, verb string, args []string) error {
	fs := newFlags("skill " + verb)
	configPath := fs.String("config", "", "")
	scripts := fs.String("scripts", "none", "")
	printOnly := fs.Bool("print", false, "")
	pos, err := positionalArgs(fs, args)
	if err != nil {
		return err
	}
	if verb == "add" && len(pos) != 2 || verb == "update" && (len(pos) < 1 || len(pos) > 2) {
		return usagef(skillUsage)
	}
	scriptsSet := false
	fs.Visit(func(f *flag.Flag) { scriptsSet = scriptsSet || f.Name == "scripts" })
	if *scripts != "none" && *scripts != "sandboxed" {
		return usagef("--scripts must be none or sandboxed")
	}
	if *configPath == "" {
		return usagef("--config FILE is required: skill %s edits or patches the instance file", verb)
	}
	data, err := instance.ReadConfig(*configPath)
	if err != nil {
		return err
	}
	cfg, err := instance.ParseWith(data)
	if err != nil {
		return fmt.Errorf("%s: %w", *configPath, err)
	}
	name := pos[0]
	if !flow.ValidWorkstreamName(name) {
		return usagef("invalid skill name %q", name)
	}
	index := slices.IndexFunc(cfg.Skills, func(e instance.SkillEntry) bool { return e.Name == name })
	var entry instance.SkillEntry
	var ref string
	switch verb {
	case "add":
		if index >= 0 {
			return fmt.Errorf("skill %q is already registered; use skill update", name)
		}
		entry = instance.SkillEntry{Name: name, Kind: "skill", Scripts: *scripts}
		var ok bool
		entry.Repo, entry.Path, ref, ok, err = instance.ParseSkillRef(pos[1])
		if err != nil {
			return usagef("%v", err)
		}
		if !ok {
			resolved, err := a.resolveSkillQuery(ctx, cfg, pos[1])
			if err != nil {
				return err
			}
			entry.Repo, entry.Path, ref, ok, err = instance.ParseSkillRef(resolved)
			if !ok || err != nil {
				return fmt.Errorf("skill_resolver output %q is not owner/repo//path@ref", resolved)
			}
			fmt.Fprintf(a.out, "skill_resolver: %s -> %s\n", pos[1], resolved)
		}
	case "update":
		if index < 0 {
			return fmt.Errorf("skill %q is not registered; use skill add", name)
		}
		entry = cfg.Skills[index]
		if scriptsSet {
			entry.Scripts = *scripts
		}
		ref = "HEAD"
		if len(pos) == 2 {
			r, ok := strings.CutPrefix(pos[1], "@")
			if !ok || r == "" {
				return usagef("ref must be written @REF")
			}
			ref = r
		}
	}
	source, ok := cfg.SkillSource(entry.Repo)
	if !ok {
		return fmt.Errorf("skill source %q is not allowlisted in skill_sources", entry.Repo)
	}
	if !source.SkillPathAllowed(entry.Path) {
		return fmt.Errorf("skill path %q is outside the source's path_prefix", entry.Path)
	}
	if verb == "update" {
		var diff api.SkillDiffResponse
		if err := a.client.Post(ctx, "/v1/skills/diff", a.requestID, api.SkillDiffRequest{Repo: entry.Repo, Path: entry.Path, OldCommit: entry.Commit, Ref: ref}, &diff); err != nil {
			return err
		}
		fmt.Fprintf(a.out, "diff %s..%s (%s//%s)\n", diff.OldCommit, diff.NewCommit, entry.Repo, entry.Path)
		if diff.Diff == "" {
			fmt.Fprintln(a.out, "no content changes")
		} else {
			fmt.Fprint(a.out, diff.Diff)
			if !strings.HasSuffix(diff.Diff, "\n") {
				fmt.Fprintln(a.out)
			}
		}
		if diff.Truncated {
			fmt.Fprintln(a.out, "(diff truncated)")
		}
		if diff.NewCommit == entry.Commit && !scriptsSet {
			fmt.Fprintf(a.out, "skill %s is already pinned at %s\n", name, entry.Commit)
			return nil
		}
		ref = diff.NewCommit
	}
	var res api.SkillPinResponse
	if err := a.client.Post(ctx, "/v1/skills/pin", a.requestID, api.SkillPinRequest{Repo: entry.Repo, Path: entry.Path, Ref: ref, Scripts: entry.Scripts}, &res); err != nil {
		return err
	}
	printSkillPin(a.out, name, res)
	entry.Commit, entry.Digest = res.Commit, res.Digest
	skills := slices.Clone(cfg.Skills)
	if index >= 0 {
		skills[index] = entry
	} else {
		skills = append(skills, entry)
	}
	value, err := json.MarshalIndent(skills, "  ", "  ")
	if err != nil {
		return err
	}
	patched, err := replaceTopLevel(data, "skills", value)
	if err != nil {
		return fmt.Errorf("%s: %w", *configPath, err)
	}
	if _, err := instance.ParseWith(patched); err != nil {
		return fmt.Errorf("updated instance file would be invalid: %w", err)
	}
	if *printOnly {
		fmt.Fprintf(a.out, "patch for %s: set\n  \"skills\": %s\n", *configPath, value)
		return nil
	}
	if err := writeFilePreservingMode(*configPath, patched); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "wrote skill %s to %s; deploy the reviewed file to register it\n", name, *configPath)
	return nil
}

func printSkillPin(w io.Writer, name string, res api.SkillPinResponse) {
	fmt.Fprintf(w, "skill %s: %s//%s@%s\n", name, res.Repo, res.Path, res.Ref)
	fmt.Fprintf(w, "commit  %s\n", res.Commit)
	fmt.Fprintf(w, "digest  %s\n", res.Digest)
	fmt.Fprintf(w, "archive %d bytes\n", res.Size)
	fmt.Fprintf(w, "files   %d\n", len(res.Files))
	for _, file := range res.Files {
		if file.Script {
			fmt.Fprintf(w, "  %s  [script]\n", file.Path)
		} else {
			fmt.Fprintf(w, "  %s\n", file.Path)
		}
	}
	if res.ScriptBearing {
		fmt.Fprintln(w, "script-bearing: registered scripts: sandboxed")
	}
	for _, warning := range res.Warnings {
		fmt.Fprintf(w, "warning %s: %s\n", warning.Field, warning.Message)
	}
}

// replaceTopLevel swaps one top-level member's value, or appends the member, leaving every other byte unchanged.
func replaceTopLevel(data []byte, key string, value []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("instance file must be a JSON object")
	}
	empty := true
	for dec.More() {
		empty = false
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		after := int(dec.InputOffset())
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		if tok != key {
			continue
		}
		end := int(dec.InputOffset())
		start := bytes.Index(data[after:end], raw)
		if start < 0 {
			return nil, errors.New("could not locate " + key)
		}
		start += after
		return slices.Concat(data[:start], value, data[start+len(raw):]), nil
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	closing := int(dec.InputOffset()) - 1
	last := bytes.LastIndexFunc(data[:closing], func(r rune) bool { return !unicode.IsSpace(r) })
	member := []byte(fmt.Sprintf("\n  %q: %s", key, value))
	if !empty {
		member = append([]byte(","), member...)
	}
	return slices.Concat(data[:last+1], member, []byte("\n"), data[closing:]), nil
}

func writeFilePreservingMode(path string, data []byte) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

type cappedBuffer struct {
	bytes.Buffer
	over bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 4096 {
		b.over = true
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// resolveSkillQuery runs the instance's skill_resolver for a catalog name. Only skill add calls it; claims never do.
func (a *app) resolveSkillQuery(ctx context.Context, cfg instance.Config, query string) (string, error) {
	if cfg.SkillResolver == nil {
		return "", usagef("%q is not owner/repo//path@ref and no skill_resolver is configured", query)
	}
	if query == "" || len(query) > 256 || !utf8.ValidString(query) || strings.IndexFunc(query, unicode.IsControl) >= 0 {
		return "", usagef("invalid skill catalog name")
	}
	ctx, cancel := context.WithTimeout(ctx, skillResolverTimeout)
	defer cancel()
	argv := cfg.SkillResolver.Command
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	hidden := map[string]bool{"METRONOME_SKILL_QUERY": true}
	for _, source := range cfg.SkillSources {
		if source.TokenEnv != "" {
			hidden[source.TokenEnv] = true
		}
	}
	cmd.Env = append(slices.DeleteFunc(githubapp.WithoutCredentials(withoutMetronomeCredentials(a.inheritedEnviron())), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return hidden[name]
	}), "METRONOME_SKILL_QUERY="+query)
	out := &cappedBuffer{}
	cmd.Stdout, cmd.Stderr = out, io.Discard
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("skill_resolver timed out")
		}
		return "", fmt.Errorf("skill_resolver failed: %v", err)
	}
	line := strings.TrimSpace(out.String())
	if out.over || line == "" || strings.ContainsAny(line, "\r\n") {
		return "", errors.New("skill_resolver must print exactly one owner/repo//path@ref line")
	}
	return line, nil
}
