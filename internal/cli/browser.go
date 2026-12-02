package cli

import (
	"errors"
	"os/exec"
	"slices"

	"github.com/jystringfellow/metronome/internal/githubapp"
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
		cmd := exec.Command(name, target)
		cmd.Env = withoutMetronomeCredentials(githubapp.WithoutAppSettings(slices.Clone(environ())))
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { _ = cmd.Wait() }()
		return nil
	}
}
