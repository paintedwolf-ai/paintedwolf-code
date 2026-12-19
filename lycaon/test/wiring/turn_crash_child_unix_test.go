//go:build unix

package wiring

import (
	"os/exec"
	"syscall"
)

func configureCrashChildProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func signalCrashChildQuit(pid int) {
	if pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGQUIT)
	}
}

func killCrashChildProcessGroup(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}
