//go:build unix

package exec

import (
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// terminatingSignal names the signal that ended a stage, or is empty when the
// stage exited. Launch supervisors re-raise it, so the wait status is exact.
func terminatingSignal(err error) string {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return ""
	}
	if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return unix.SignalName(ws.Signal())
	}
	return ""
}

// killedBySIGPIPE identifies the signal, independently of what caused it.
func killedBySIGPIPE(err error) bool { return terminatingSignal(err) == "SIGPIPE" }
