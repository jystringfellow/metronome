package secretenv

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestGrowPipe(t *testing.T) {
	var fds [2]int
	if err := openPipe(fds[:]); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fds[0])
	defer unix.Close(fds[1])
	fd := uintptr(fds[1])
	if _, err := unix.FcntlInt(fd, unix.F_SETPIPE_SZ, os.Getpagesize()); err != nil {
		t.Fatal(err)
	}
	const size = 48 * 1024
	if err := growPipe(fds[1], size, func(fd uintptr, cmd, arg int) (int, error) {
		if cmd == unix.F_SETPIPE_SZ {
			return 0, unix.EPERM
		}
		return unix.FcntlInt(fd, cmd, arg)
	}); err != ErrHandoff {
		t.Fatalf("pipe growth refusal: %v", err)
	}
	if err := ensurePipeCapacity(fds[1], size); err != nil {
		t.Fatal(err)
	}
	if capacity, err := unix.FcntlInt(fd, unix.F_GETPIPE_SZ, 0); err != nil || capacity < size {
		t.Fatalf("pipe capacity %d, error %v", capacity, err)
	}
}
