//go:build unix

package cli_test

import (
	"os"
	"syscall"
)

func tryLockShared(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
}

func tryLockExclusive(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func makeTestFifo(path string) error { return syscall.Mkfifo(path, 0600) }
