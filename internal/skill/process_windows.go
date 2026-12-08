package skill

import (
	"os"
	"os/exec"
	"strconv"
)

func isolateGitProcess(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		// Git for Windows launches transport helpers. Terminate the whole tree.
		kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
		kill.Env = []string{"SystemRoot=" + os.Getenv("SystemRoot"), "PATH=" + os.Getenv("PATH")}
		_ = kill.Run()
		return cmd.Process.Kill()
	}
}
