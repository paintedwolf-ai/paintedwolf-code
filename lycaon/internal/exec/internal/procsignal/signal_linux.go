//go:build linux

package procsignal

import (
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// Signal delivers sig to inc only if the kernel confirms that inc.PID still has
// start timestamp inc.Start. It answers os.ErrProcessDone only when inc has
// provably ended.
func Signal(inc osprocess.Incarnation, sig syscall.Signal) error {
	return whileHeld(inc, func(pidfd int) error { return unix.PidfdSendSignal(pidfd, sig, nil, 0) })
}

// SignalGroup delivers sig to the process group led by leader under the same
// conditions as Signal. It sends by number, so the caller must not have reaped the
// leader, which until then keeps the number from any other group. Afterwards
// surviving members are signalled individually.
func SignalGroup(leader osprocess.Incarnation, sig syscall.Signal) error {
	return whileHeld(leader, func(int) error { return syscall.Kill(-leader.PID, sig) })
}

// whileHeld sends once inc is identified. The pidfd is opened before that and keeps
// naming the same process, whoever gets the PID later.
func whileHeld(inc osprocess.Incarnation, send func(pidfd int) error) error {
	if inc.PID <= 0 {
		return refusal(inc, osprocess.PhaseUnknown)
	}
	pidfd, err := unix.PidfdOpen(inc.PID, 0)
	if err != nil {
		return delivery(err)
	}
	defer func() { _ = unix.Close(pidfd) }()
	if err := refusal(inc, inc.Phase()); err != nil {
		return err
	}
	return delivery(send(pidfd))
}
