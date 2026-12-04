package main

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func oversizedReceiverPrefill(t *testing.T, writer *os.File, size int) int {
	t.Helper()
	conn, err := writer.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var capacity int
	if err := conn.Control(func(fd uintptr) {
		capacity, _ = unix.FcntlInt(fd, unix.F_SETPIPE_SZ, size)
	}); err != nil {
		t.Fatal(err)
	}
	if capacity >= size {
		return size
	}
	return 4096
}
