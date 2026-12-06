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
			if a.now != nil {
				a.auth.source.Now = a.now
			}
			if a.wait != nil {
				a.auth.source.Wait = a.wait
			}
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

func loopCommand(ctx context.Context, args []string, kind string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	if kind != "" {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		stop := syscall.SIGKILL
		if kind == "github" || kind == "ado" {
			stop = syscall.SIGTERM
		}
		cmd.Cancel = func() error {
			if err := syscall.Kill(-cmd.Process.Pid, stop); err != syscall.ESRCH {
				return err
			}
			return os.ErrProcessDone
		}
	}
	return cmd
}

func commandOwners(args []string) []string {
	var owners []string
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
		owner = strings.ToLower(owner)
		if !slices.Contains(owners, owner) {
			owners = append(owners, owner)
		}
	}
	return owners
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
	if a.credentials != nil {
		value = a.credentials.redact(value)
	}
	if a.auth != nil {
		return a.auth.source.Redact(value)
	}
	return githubapp.Redact(value)
}

func (a *app) holds(data []byte) bool {
	return a.auth != nil && a.auth.source != nil && a.auth.source.Holds(data)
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
