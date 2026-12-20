//go:build agent && !unix

package agent

import "os/exec"

// setProcessGroup has no process groups to set up here.
func setProcessGroup(cmd *exec.Cmd) {}

// signalGroup can only kill the process itself on this platform.
func signalGroup(cmd *exec.Cmd, kill bool) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
