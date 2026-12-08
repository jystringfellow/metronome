//go:build !unix

package secretenv

type Exec func(path string, argv, env []string) error

func Handoff(Snapshot, []string, func() (string, error), Exec) error { return ErrHandoff }

func Receive(string, []string, func(Snapshot) ([]string, bool)) (Snapshot, error) {
	return Snapshot{}, ErrReceive
}

func ExecutableAtStartup() func() (string, error) {
	return func() (string, error) { return "", ErrHandoff }
}
