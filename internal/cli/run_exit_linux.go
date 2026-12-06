package cli

import (
	"errors"

	"golang.org/x/sys/unix"
)

// Observe without consuming the status that Cmd.Wait must reap.
func commandExited(pid int) (bool, error) {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.ECHILD) {
			return true, nil // Cmd.Wait may have reaped concurrently.
		}
		return info.Signo != 0, err
	}
}
