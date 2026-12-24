//go:build linux

package osprocess

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// Signal delivers sig to inc only if the kernel confirms that inc.PID still has
// start timestamp inc.Start. It answers os.ErrProcessDone only when inc has
// provably ended.
func Signal(inc Incarnation, sig syscall.Signal) error {
	return inc.whileHeld(func(pidfd int) error { return unix.PidfdSendSignal(pidfd, sig, nil, 0) })
}

// SignalGroup delivers sig to the process group led by leader under the same
// conditions as Signal. Once the leader is reaped or replaced, callers must
// signal surviving members individually.
func SignalGroup(leader Incarnation, sig syscall.Signal) error {
	return leader.whileHeld(func(int) error { return syscall.Kill(-leader.PID, sig) })
}

// whileHeld sends once inc is identified. Opening the pidfd before that pins the
// kernel task_struct, so the PID names no other process until send returns.
func (inc Incarnation) whileHeld(send func(pidfd int) error) error {
	if inc.PID <= 0 {
		return inc.refusal(PhaseUnknown)
	}
	pidfd, err := unix.PidfdOpen(inc.PID, 0)
	if err != nil {
		return delivery(err)
	}
	defer func() { _ = unix.Close(pidfd) }()
	if err := inc.refusal(inc.Phase()); err != nil {
		return err
	}
	return delivery(send(pidfd))
}
