//go:build unix

package cli

import (
	"os"

	"golang.org/x/sys/unix"
)

type noticeDir struct{ fd int }

func openNoticeDir(path string) (noticeDir, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	return noticeDir{fd: fd}, err
}

func (dir noticeDir) openState() (*os.File, error) {
	fd, err := unix.Openat(dir.fd, "state", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "state"), nil
}

func (dir noticeDir) Close() error { return unix.Close(dir.fd) }
