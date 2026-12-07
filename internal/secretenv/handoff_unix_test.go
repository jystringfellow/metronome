//go:build unix

package secretenv

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestFailedExecClosesPipe(t *testing.T) {
	var reader int
	var pipe unix.Stat_t
	err := Handoff(samplePayload().Snapshot, []string{"metronome", "serve"}, ExecutableAtStartup(), func(_ string, _ []string, env []string) error {
		for _, item := range env {
			if marker, ok := strings.CutPrefix(item, Marker+"="); ok {
				fd, _, _ := strings.Cut(marker, ":")
				reader, _ = strconv.Atoi(fd)
			}
		}
		if reader <= 2 || unix.Fstat(reader, &pipe) != nil {
			t.Error("exec did not get a valid pipe reader")
		} else if wire, err := readPipeForExec(reader); err != nil || len(wire) == 0 {
			t.Errorf("exec did not get a complete pipe with a closed writer: %v", err)
		}
		return errors.New("example exec failure")
	})
	var stat unix.Stat_t
	if err != ErrHandoff || reader <= 2 || (unix.Fstat(reader, &stat) == nil && stat.Dev == pipe.Dev && stat.Ino == pipe.Ino) {
		t.Fatalf("expected closed descriptors and fixed failure, got %v", err)
	}
}

func TestReadBounded(t *testing.T) {
	read := 0
	_, err := readBounded(func(buffer []byte) (int, error) {
		if len(buffer) != Limit+1-read || cap(buffer) != len(buffer) {
			t.Fatalf("read buffer exceeds remaining allowance: %d/%d after %d bytes", len(buffer), cap(buffer), read)
		}
		size := min(4096, len(buffer))
		read += size
		return size, nil
	})
	if read != Limit+1 || err != ErrReceive {
		t.Fatalf("oversize read: %d bytes, %v", read, err)
	}
}

func readPipeForExec(reader int) ([]byte, error) {
	if err := unix.SetNonblock(reader, true); err != nil {
		return nil, err
	}
	var buffer [Limit + 1]byte
	size, err := unix.Read(reader, buffer[:])
	if err != nil {
		return nil, err
	}
	if next, err := unix.Read(reader, buffer[size:]); err != nil || next != 0 {
		return nil, errors.New("expected EOF")
	}
	return buffer[:size], nil
}
