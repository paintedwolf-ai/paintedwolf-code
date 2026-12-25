//go:build darwin

package osprocess

import "syscall"

// Signal delivers sig to inc only if the kernel confirms that inc.PID still has
// start timestamp inc.Start. It answers os.ErrProcessDone only when inc has
// provably ended. macOS has no unprivileged pidfd equivalent, so the identity is
// read immediately before kill, which narrows the race to one pair of calls.
func Signal(inc Incarnation, sig syscall.Signal) error {
	if err := inc.refusal(inc.Phase()); err != nil {
		return err
	}
	return delivery(syscall.Kill(inc.PID, sig))
}

// SignalGroup delivers sig to the process group led by leader under the same
// conditions as Signal. Once the leader is reaped or replaced, callers must
// signal surviving members individually.
func SignalGroup(leader Incarnation, sig syscall.Signal) error {
	if err := leader.refusal(leader.Phase()); err != nil {
		return err
	}
	return delivery(syscall.Kill(-leader.PID, sig))
}
