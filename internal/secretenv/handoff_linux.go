package secretenv

import "golang.org/x/sys/unix"

func openPipe(fds []int) error { return unix.Pipe2(fds, unix.O_CLOEXEC) }

func ensurePipeCapacity(fd, size int) error {
	return growPipe(fd, size, unix.FcntlInt)
}

func growPipe(fd, size int, fcntl func(uintptr, int, int) (int, error)) error {
	capacity, err := fcntl(uintptr(fd), unix.F_GETPIPE_SZ, 0)
	if err != nil || capacity >= size {
		return err
	}
	capacity, err = fcntl(uintptr(fd), unix.F_SETPIPE_SZ, size)
	if err != nil || capacity < size {
		return ErrHandoff
	}
	return nil
}

func ExecutableAtStartup() func() (string, error) {
	return func() (string, error) { return "/proc/self/exe", nil }
}
