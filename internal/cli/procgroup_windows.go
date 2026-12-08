package cli

import (
	"os"
	"os/exec"
	"syscall"
)

func startInOwnGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// Windows cannot deliver SIGTERM or SIGINT to another process, so every
// forwarded signal stops the child, and its own children keep running.
func signalGroup(cmd *exec.Cmd, _ os.Signal) error {
	return cmd.Process.Kill()
}

func stopGroup(cmd *exec.Cmd, _ syscall.Signal) error {
	return cmd.Process.Kill()
}

func groupAlive(*exec.Cmd) bool { return false }

func killGroup(cmd *exec.Cmd) error { return cmd.Process.Kill() }

func probeProcess(*exec.Cmd) error { return nil }

func signalProcess(cmd *exec.Cmd, _ os.Signal) error {
	return cmd.Process.Kill()
}
