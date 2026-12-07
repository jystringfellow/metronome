//go:build unix

package secretenv

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/jystringfellow/metronome/internal/buildinfo"
	"golang.org/x/sys/unix"
)

type Exec func(path string, argv, env []string) error

func Handoff(snapshot Snapshot, argv []string, executable func() (string, error), exec Exec) error {
	payload := Payload{Snapshot: snapshot, Build: buildinfo.Get(), Argv: ArgvDigest(argv)}
	if _, err := rand.Read(payload.Nonce[:]); err != nil {
		return ErrHandoff
	}
	wire, err := Encode(payload)
	if err != nil {
		return err
	}
	var fds [2]int
	if err := openPipe(fds[:]); err != nil {
		return ErrHandoff
	}
	reader, writer := fds[0], fds[1]
	defer func() {
		if reader >= 0 {
			_ = unix.Close(reader)
		}
	}()
	defer func() {
		if writer >= 0 {
			_ = unix.Close(writer)
		}
	}()
	if ensurePipeCapacity(writer, len(wire)) != nil || unix.SetNonblock(writer, true) != nil {
		return ErrHandoff
	}
	if size, err := unix.Write(writer, wire); err != nil || size != len(wire) {
		return ErrHandoff
	}
	err = unix.Close(writer)
	writer = -1
	if err != nil || reader <= 2 {
		return ErrHandoff
	}
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		_, captured := snapshot.Entries[name]
		return captured || name == Marker
	})
	env = append(env, fmt.Sprintf("%s=%d:%x", Marker, reader, payload.Nonce))
	syscall.ForkLock.Lock()
	defer func() {
		_ = unix.Close(reader)
		reader = -1
		syscall.ForkLock.Unlock()
	}()
	if _, err := unix.FcntlInt(uintptr(reader), unix.F_SETFD, 0); err != nil {
		return ErrHandoff
	}
	if path, err := executable(); err == nil {
		_ = exec(path, argv, env)
	}
	return ErrHandoff
}

func Receive(marker string, argv []string, expected func(Snapshot) ([]string, bool)) (Snapshot, error) {
	fdText, nonceText, found := strings.Cut(marker, ":")
	fd, err := strconv.ParseInt(fdText, 10, 32)
	var nonce [16]byte
	if !found || err != nil || fd <= 2 || strconv.FormatInt(fd, 10) != fdText || len(nonceText) != hex.EncodedLen(len(nonce)) {
		return Snapshot{}, ErrReceive
	}
	if _, err := hex.Decode(nonce[:], []byte(nonceText)); err != nil || hex.EncodeToString(nonce[:]) != nonceText {
		return Snapshot{}, ErrReceive
	}
	wire, err := readPipe(int(fd))
	if err != nil {
		return Snapshot{}, ErrReceive
	}
	payload, err := Decode(wire)
	build := buildinfo.Get()
	if err != nil || payload.Nonce != nonce || payload.Argv != ArgvDigest(argv) ||
		payload.Build.Version != build.Version || payload.Build.Commit != build.Commit ||
		modifiedByte(payload.Build.Modified) != modifiedByte(build.Modified) {
		return Snapshot{}, ErrReceive
	}
	names, ok := expected(payload.Snapshot)
	if !ok || len(names) != len(payload.Entries) {
		return Snapshot{}, ErrReceive
	}
	for _, name := range names {
		if _, exists := payload.Entries[name]; !exists {
			return Snapshot{}, ErrReceive
		}
		if _, exists := syscall.Getenv(name); exists {
			return Snapshot{}, ErrReceive
		}
	}
	if os.Unsetenv(Marker) != nil {
		return Snapshot{}, ErrReceive
	}
	return payload.Snapshot, nil
}

func readPipe(fd int) ([]byte, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFIFO {
		return nil, ErrReceive
	}
	defer unix.Close(fd)
	if unix.SetNonblock(fd, true) != nil {
		return nil, ErrReceive
	}
	return readBounded(func(buffer []byte) (int, error) { return unix.Read(fd, buffer) })
}

func readBounded(read func([]byte) (int, error)) ([]byte, error) {
	wire := make([]byte, Limit+1)
	for used := 0; used < len(wire); {
		size, err := read(wire[used:])
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return nil, ErrReceive
		}
		if size == 0 {
			return wire[:used], nil
		}
		used += size
	}
	return nil, ErrReceive
}
