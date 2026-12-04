package secretenv

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func openPipe(fds []int) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	if err := unix.Pipe(fds); err != nil {
		return err
	}
	for _, fd := range fds {
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
			_ = unix.Close(fds[0])
			_ = unix.Close(fds[1])
			return err
		}
	}
	return nil
}

func ensurePipeCapacity(_, _ int) error { return nil }

func ExecutableAtStartup() func() (string, error) {
	path, err := os.Executable()
	var initial unix.Stat_t
	if err == nil {
		err = unix.Stat(path, &initial)
	}
	return func() (string, error) {
		var current unix.Stat_t
		if err != nil || unix.Stat(path, &current) != nil || current.Dev != initial.Dev || current.Ino != initial.Ino ||
			current.Size != initial.Size || current.Mtim != initial.Mtim {
			return "", ErrHandoff
		}
		return path, nil
	}
}
