//go:build unix

package cli

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func makeFifo(path string) error { return unix.Mkfifo(path, 0600) }

func terminateSelf() error { return syscall.Kill(os.Getpid(), syscall.SIGTERM) }
