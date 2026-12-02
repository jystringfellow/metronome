package cli

import (
	"errors"
	"net/url"
	"os/exec"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/oidc"
)

func browserCommand(goos string) (string, bool) {
	switch goos {
	case "darwin":
		return "open", true
	case "linux":
		return "xdg-open", true
	default:
		return "", false
	}
}

func browserOpener(goos string, environ func() []string) func(string) error {
	return func(target string) error {
		name, supported := browserCommand(goos)
		if !supported {
			return errors.New("no browser launcher for this OS")
		}
		env := slices.Clone(environ())
		if goos == "linux" && !hasGraphicalDisplay(env) {
			return errors.New("no graphical display")
		}
		cmd := exec.Command(name, target)
		cmd.Env = withoutMetronomeCredentials(githubapp.WithoutAppSettings(env))
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { _ = cmd.Wait() }()
		return nil
	}
}

func hasGraphicalDisplay(env []string) bool {
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if (name == "DISPLAY" || name == "WAYLAND_DISPLAY") && value != "" {
			return true
		}
	}
	return false
}

func opensInBrowser(uri, issuer string) bool {
	u, err := url.Parse(uri)
	if err != nil || !oidc.SecureURL(uri) {
		return false
	}
	return u.Scheme == "https" || strings.HasPrefix(issuer, "http://")
}
