package cli

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Darwin's siginfo_t is 104 bytes on both supported architectures. Keep the
// unused native fields opaque and eight-byte aligned.
type commandSiginfo struct {
	signo, errno, code, _ int32
	_                     [11]uint64
}

// x/sys has no Darwin Waitid binding. WNOWAIT leaves Cmd.Wait as the sole reaper.
func commandExited(pid int) (bool, error) {
	for {
		var info commandSiginfo
		_, _, err := syscall.Syscall6(unix.SYS_WAITID, 1 /* P_PID */, uintptr(pid), uintptr(unsafe.Pointer(&info)), unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, 0, 0)
		if err == unix.EINTR {
			continue
		}
		if err == unix.ECHILD {
			return true, nil
		}
		if err != 0 {
			return false, err
		}
		// Darwin can report stopped/trapped children even with WEXITED
		// (golang/go#19314). Only terminal CLD codes prove an exit.
		const (
			cldExited = 1
			cldKilled = 2
			cldDumped = 3
		)
		return info.signo != 0 && (info.code == cldExited || info.code == cldKilled || info.code == cldDumped), nil
	}
}
