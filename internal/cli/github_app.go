package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/secretenv"
	"github.com/jystringfellow/metronome/internal/supervise"
)

type appAuth struct {
	once         sync.Once
	getenv       func(string) string
	customGetenv bool
	source       *githubapp.Source
	err          error
	log          io.Writer
}

func (a *app) loadGitHubApp() error {
	if a.auth == nil {
		return nil
	}
	a.auth.once.Do(func() {
		a.auth.source, a.auth.err = githubapp.Load(a.auth.getenv, os.ReadFile)
		if a.auth.err != nil {
			a.auth.err = usagef("%s", a.auth.err)
		}
		if a.auth.source != nil {
			a.auth.source.Log = a.auth.log
		}
	})
	return a.auth.err
}

func (a *app) githubEnv(ctx context.Context, target string, base []string) ([]string, error) {
	return a.githubEnvFor(ctx, target, githubapp.Full, a.withAmbientGitHub(a.withoutCaptured(slices.Clone(base))))
}

func (a *app) withAmbientGitHub(base []string) []string {
	if a.startup == nil {
		return base
	}
	for _, name := range secretenv.GitHubNames() {
		entry := a.startup.snapshot.Entries[name]
		if entry.Set && !slices.ContainsFunc(base, func(item string) bool { return strings.HasPrefix(item, name+"=") }) {
			base = append(base, name+"="+entry.Value)
		}
	}
	return base
}

func (a *app) githubEnvFor(ctx context.Context, target string, kind githubapp.Kind, base []string) ([]string, error) {
	return a.githubEnvFrom(ctx, target, kind, a.secretFileEnv(base))
}

func (a *app) githubEnvFrom(ctx context.Context, target string, kind githubapp.Kind, base []string) ([]string, error) {
	if err := a.loadGitHubApp(); err != nil {
		return nil, err
	}
	base = withoutMetronomeCredentials(base)
	if a.auth == nil || a.auth.source == nil {
		return base, nil
	}
	return a.auth.source.EnvironFor(ctx, target, kind, base)
}

func githubKind(setting string) githubapp.Kind {
	if setting == "write" {
		return githubapp.Full
	}
	return githubapp.ReadOnly
}

func (a *app) childEnv(ctx context.Context, owner string, kind githubapp.Kind, args []string, extra ...string) ([]string, error) {
	base := a.secretFileEnv(a.withAmbientGitHub(a.inheritedEnviron()))
	if err := a.loadGitHubApp(); err != nil {
		return nil, err
	}
	if a.auth != nil && a.auth.source != nil && owner == "" && a.auth.source.Discovering() {
		owners := commandOwners(args)
		switch len(owners) {
		case 0:
			return a.extendChildEnv(githubapp.WithoutCredentials(withoutMetronomeCredentials(base)), extra...), nil
		case 1:
			owner = owners[0]
		default:
			return nil, fmt.Errorf("command names GitHub owners %s; a command gets one owner's token; split it or set github_owner", strings.Join(owners, " and "))
		}
	}
	env, err := a.githubEnvFrom(ctx, owner, kind, base)
	if err != nil {
		return nil, fmt.Errorf("github app token: %w", err)
	}
	return a.extendChildEnv(env, extra...), nil
}

func (a *app) providerChildEnv(ctx context.Context, owner string, kind githubapp.Kind, args []string, provider string, extra ...string) ([]string, error) {
	if provider != "" && provider != "github" {
		return a.extendChildEnv(githubapp.WithoutCredentials(withoutMetronomeCredentials(a.secretFileEnv(a.inheritedEnviron()))), extra...), nil
	}
	return a.childEnv(ctx, owner, kind, args, extra...)
}

// ownerChildEnv returns the child environment, the owners and targets to hold, and
// the held targets that were not yet checked against their owner's installation.
func (a *app) ownerChildEnv(ctx context.Context, owner string, kind githubapp.Kind, args []string, provider string, targets []string, extra ...string) ([]string, []string, []string, error) {
	if !githubapp.IsRepoOwner(owner) || (provider != "" && provider != "github") {
		env, err := a.providerChildEnv(ctx, owner, kind, args, provider, extra...)
		return env, nil, nil, err
	}
	base := withoutMetronomeCredentials(a.secretFileEnv(a.withAmbientGitHub(a.inheritedEnviron())))
	if err := a.loadGitHubApp(); err != nil {
		return nil, nil, nil, err
	}
	if a.auth == nil || a.auth.source == nil {
		return a.extendChildEnv(base, extra...), nil, nil, nil
	}
	env, missing, unchecked, err := a.auth.source.EnvironForOwners(ctx, targets, kind, base)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("github app token: %w", err)
	}
	return a.extendChildEnv(env, extra...), missing, unchecked, nil
}

const maxOwnerNotes = 3

func notInstalledNotes(targets, missing, unchecked []string) []string {
	var notes []string
	seen := map[string]bool{}
	for _, target := range targets {
		key := strings.ToLower(target)
		if seen[key] || !ownerMissing(target, missing) {
			continue
		}
		seen[key] = true
		owner, _, _ := strings.Cut(key, "/")
		if slices.ContainsFunc(missing, func(m string) bool { return strings.EqualFold(m, owner) }) {
			notes = append(notes, fmt.Sprintf("owner %s: the GitHub App is not installed (install it in the org to publish for %s)", owner, target))
			continue
		}
		if slices.ContainsFunc(unchecked, func(u string) bool { return strings.EqualFold(u, target) }) {
			notes = append(notes, fmt.Sprintf("owner %s: %s is not yet checked against the GitHub App installation (it is checked in a later round; no action needed)", owner, target))
			continue
		}
		notes = append(notes, fmt.Sprintf("owner %s: the GitHub App installation does not cover %s (add the repository to the installation to publish for it)", owner, target))
	}
	return notes
}

func boundedOwnerNotes(notes []string) []string {
	if len(notes) <= maxOwnerNotes {
		return notes
	}
	more := len(notes) - maxOwnerNotes
	return append(slices.Clone(notes[:maxOwnerNotes]), fmt.Sprintf("the GitHub App is not installed for %d more target(s); the loop's standard error names each", more))
}

// ownerMissing reports whether missing names target's owner, or target itself when the
// owner's installation does not cover that repository.
func ownerMissing(target string, missing []string) bool {
	owner, _, _ := strings.Cut(target, "/")
	return slices.ContainsFunc(missing, func(m string) bool { return strings.EqualFold(m, owner) || strings.EqualFold(m, target) })
}

func (a *app) reportOwnerNotes(ctx context.Context, owner string, notes []string) {
	if !githubapp.IsRepoOwner(owner) {
		return
	}
	for _, note := range notes {
		fmt.Fprintf(a.errOut, "github app: %s\n", note)
	}
	supervise.ReporterFrom(ctx).SetNotes(boundedOwnerNotes(notes))
}

func loopCommand(ctx context.Context, args []string, kind string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	if kind != "" {
		startInOwnGroup(cmd)
		stop := syscall.SIGKILL
		if kind == "github" || kind == "ado" {
			stop = syscall.SIGTERM
		}
		cmd.Cancel = func() error { return stopGroup(cmd, stop) }
	}
	return cmd
}

func commandOwners(args []string) []string {
	var owners []string
	for _, target := range commandTargets(args) {
		owner, _, _ := strings.Cut(target, "/")
		owner = strings.ToLower(owner)
		if !slices.Contains(owners, owner) {
			owners = append(owners, owner)
		}
	}
	return owners
}

func commandTargets(args []string) []string {
	var targets []string
	for index := 1; index < len(args); index++ {
		flag, value, inline := strings.Cut(args[index], "=")
		if flag != "--repo" && flag != "--project" {
			continue
		}
		if !inline {
			if index+1 == len(args) {
				continue
			}
			index++
			value = args[index]
		}
		owner, name, ok := strings.Cut(value, "/")
		if !ok || name == "" || !githubapp.ValidOwner(owner) {
			continue
		}
		if flag == "--project" {
			value = owner
		}
		targets = append(targets, value)
	}
	return targets
}

func (a *app) environmentSecrets() []string {
	if a.envSecrets == nil {
		return environmentSecrets(os.Environ())
	}
	return a.envSecrets
}

func (a *app) redact(value string) string {
	return a.redactWithSecrets(value, a.environmentSecrets())
}

func (a *app) redactWithSecrets(value string, secrets []string) string {
	value = redactSecrets(value, secrets)
	value = a.dispatchSecrets.redact(value)
	if a.credentials != nil {
		value = a.credentials.redact(value)
	}
	if a.auth != nil {
		return a.auth.source.Redact(value)
	}
	return githubapp.Redact(value)
}

func (a *app) holds(data []byte) bool {
	return a.dispatchSecrets.holds(string(data)) || (a.auth != nil && a.auth.source != nil && a.auth.source.Holds(data))
}

type redactingOutput struct {
	writer     io.Writer
	redact     func(string) string
	onLine     func(string)
	pending    bytes.Buffer
	privateKey bool
}

func (w *redactingOutput) Write(data []byte) (int, error) {
	for _, line := range bytes.SplitAfter(data, []byte("\n")) {
		w.pending.Write(line)
		if bytes.HasSuffix(line, []byte("\n")) {
			if err := w.flush(); err != nil {
				return 0, err
			}
		}
	}
	return len(data), nil
}

func (w *redactingOutput) flush() error {
	if w.pending.Len() == 0 {
		return nil
	}
	value := w.pending.String()
	if strings.Contains(value, "-----BEGIN ") && strings.Contains(value, "PRIVATE KEY-----") && !strings.Contains(value, "-----END ") {
		w.privateKey = true
		value = "[redacted]\n"
	} else if w.privateKey {
		if strings.Contains(value, "-----END ") && strings.Contains(value, "PRIVATE KEY-----") {
			w.privateKey = false
		}
		value = ""
	}
	value = w.redact(value)
	if w.onLine != nil && value != "" {
		w.onLine(value)
	}
	_, err := io.WriteString(w.writer, value)
	w.pending.Reset()
	return err
}
