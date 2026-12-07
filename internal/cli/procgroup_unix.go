//go:build unix

package cli

import (
	"os"
	"os/exec"
	"syscall"
)

func startInOwnGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func signalGroup(cmd *exec.Cmd, sig os.Signal) error {
	return syscall.Kill(-cmd.Process.Pid, sig.(syscall.Signal))
}

func stopGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if err := syscall.Kill(-cmd.Process.Pid, sig); err != syscall.ESRCH {
		return err
	}
	return os.ErrProcessDone
}

func groupAlive(cmd *exec.Cmd) bool {
	return syscall.Kill(-cmd.Process.Pid, 0) != syscall.ESRCH
}

func killGroup(cmd *exec.Cmd) error {
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

func probeProcess(cmd *exec.Cmd) error {
	return cmd.Process.Signal(syscall.Signal(0))
}

func signalProcess(cmd *exec.Cmd, sig os.Signal) error {
	return cmd.Process.Signal(sig)
}
