//go:build linux

package linuxsandbox

import "golang.org/x/sys/unix"

const maxInterruptedUnlinks = 64

type unlinkTarget struct {
	path   string
	flags  uint64
	dirDev uint64
	dirIno uint64
}

// interruptedUnlinks tracks an unlink that succeeded before its caller was
// interrupted (e.g. by Go's SIGURG async preemption), so the kernel's
// restarted unlinkat does not report ENOENT for the already-removed entry.
type interruptedUnlinks struct {
	byThread map[int]unlinkTarget
}

func unlinkThreadKey(call pathCall) int {
	if call.Thread > 0 {
		return call.Thread
	}
	return call.Caller
}

func unlinkTargetOf(call pathCall, slots []int) (unlinkTarget, bool) {
	if call.Op != callUnlink {
		return unlinkTarget{}, false
	}
	target := unlinkTarget{path: call.Path, flags: call.Flags}
	if len(slots) > 0 && slots[0] >= 0 {
		var st unix.Stat_t
		if err := unix.Fstat(slots[0], &st); err != nil {
			return unlinkTarget{}, false
		}
		target.dirDev, target.dirIno = st.Dev, st.Ino
	}
	return target, true
}

func (u *interruptedUnlinks) consume(tid int, target unlinkTarget, isUnlink bool) bool {
	if tid <= 0 || len(u.byThread) == 0 {
		return false
	}
	prev, ok := u.byThread[tid]
	if !ok {
		return false
	}
	delete(u.byThread, tid)
	return isUnlink && prev == target
}

func (u *interruptedUnlinks) record(tid int, target unlinkTarget) {
	if tid <= 0 {
		return
	}
	if u.byThread == nil {
		u.byThread = make(map[int]unlinkTarget)
	}
	if len(u.byThread) >= maxInterruptedUnlinks {
		clear(u.byThread)
	}
	u.byThread[tid] = target
}
