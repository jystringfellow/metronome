package main

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func oversizedReceiverPrefill(t *testing.T, writer *os.File, size int) int {
	t.Helper()
	capacity, err := unix.FcntlInt(writer.Fd(), unix.F_SETPIPE_SZ, size)
	if err != nil || capacity < size {
		t.Fatalf("cannot prefill oversized receiver pipe: capacity %d, error %v", capacity, err)
	}
	return size
}
