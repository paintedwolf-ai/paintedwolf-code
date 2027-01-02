//go:build linux

package linuxsandbox

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The filter lets only a fatal signal end the wait for a call the supervisor
// has received, so no signal makes the kernel run a finished call again. Two
// calls can wait for something that never comes, a connect whose peer does not
// answer and an open of a pipe whose other end nobody opens. As they would
// unconfined, they still let their caller handle a signal.

// beyondDescriptors is a descriptor number no process can have: the kernel lets
// no limit on open files reach it.
const beyondDescriptors = 1<<31 - 1

// holdCaller makes sure that no signal but a fatal one ends the caller's wait
// any more, before its call is performed. It reports false for a call that
// already ended, which must not be performed.
//
// Any descriptor sent to the caller makes it wait anew, and by then only a fatal
// signal ends the wait. This one the kernel refuses in the caller, with EBADF,
// so nothing is installed. An open needs none: its descriptor does the same
// before its answer, and one that failed can fail again.
func holdCaller(target *targetProcess, n seccompNotif) bool {
	if args, ok := pathArgsOf(uint32(n.Nr)); ok && args.op == callOpen {
		return true
	}
	add := seccompNotifAddfd{ID: n.ID, Flags: unix.SECCOMP_ADDFD_FLAG_SETFD, SrcFD: uint32(target.listener), NewFD: beyondDescriptors}
	_, _ = ioctlAddFD(target.listener, &add)
	return target.valid()
}

// restartsAnsweredCalls reports whether the kernel may restart a call whose
// answer arrives just as a signal wakes its caller. Linux 6.18 has the fix,
// "seccomp: Fix a race with WAIT_KILLABLE_RECV if the tracer replies too fast".
// Some older kernels have it too, but their version does not tell.
var restartsAnsweredCalls = sync.OnceValue(func() bool {
	var name unix.Utsname
	return unix.Uname(&name) != nil || olderThan618(unix.ByteSliceToString(name.Release[:]))
})

// olderThan618 reads a kernel release; one it cannot read counts as older.
func olderThan618(release string) bool {
	var major, minor int
	if _, err := fmt.Sscanf(release, "%d.%d", &major, &minor); err != nil {
		return true
	}
	return major < 6 || major == 6 && minor < 18
}

// interruptionCheck is how long a connect waits before its caller's signals are
// looked at, and how often after that.
const interruptionCheck = 50 * time.Millisecond

// errRestart is the kernel's ERESTARTSYS: a caller with a signal to handle
// handles it, then restarts the call or sees EINTR as its handler asked for.
const errRestart = unix.Errno(512)

// letSignalsInterrupt ends a pending connect once its caller has a signal to
// handle. The connect goes on in the socket meanwhile, as after an interrupted
// connect outside the sandbox.
func letSignalsInterrupt(listener int, n seccompNotif) {
	var waiting interruption
	var check func()
	check = func() {
		id := n.ID
		if ioctlPtr(listener, unix.SECCOMP_IOCTL_NOTIF_ID_VALID, unsafe.Pointer(&id)) != nil {
			return
		}
		status, err := os.ReadFile("/proc/" + strconv.Itoa(int(n.PID)) + "/status")
		if err != nil {
			return
		}
		if errno := waiting.of(status, time.Now()); errno != 0 {
			resp := seccompNotifResp{ID: n.ID, Error: -int32(errno)}
			_ = ioctlPtr(listener, unix.SECCOMP_IOCTL_NOTIF_SEND, unsafe.Pointer(&resp))
			return
		}
		time.AfterFunc(interruptionCheck, check)
	}
	time.AfterFunc(interruptionCheck, check)
}

// interruption decides when a waiting thread's call ends for a signal.
type interruption struct {
	// sharedSince is when a signal to a process of several threads was first
	// seen pending, or zero.
	sharedSince time.Time
}

// of reads the thread's status and returns the errno that ends its call for a
// pending signal it does not block, or zero. The kernel takes ERESTARTSYS back
// only from a thread it chose to handle the signal; another one would see that
// number itself. Which of several threads it chose for a signal to the process
// is not visible. A free thread handles it at once, so one that stays pending
// waits for a thread like this one, and the answer is EINTR.
func (i *interruption) of(status []byte, now time.Time) unix.Errno {
	var own, shared, blocked uint64
	threads := 0
	for _, line := range bytes.Split(status, []byte{'\n'}) {
		key, value, _ := bytes.Cut(line, []byte{':'})
		text := string(bytes.TrimSpace(value))
		switch string(key) {
		case "Threads":
			threads, _ = strconv.Atoi(text)
		case "SigPnd":
			own, _ = strconv.ParseUint(text, 16, 64)
		case "ShdPnd":
			shared, _ = strconv.ParseUint(text, 16, 64)
		case "SigBlk":
			blocked, _ = strconv.ParseUint(text, 16, 64)
		}
	}
	switch {
	case own&^blocked != 0, shared&^blocked != 0 && threads == 1:
		return errRestart
	case shared&^blocked == 0:
		i.sharedSince = time.Time{}
	case i.sharedSince.IsZero():
		i.sharedSince = now
	case now.Sub(i.sharedSince) >= interruptionCheck:
		return unix.EINTR
	}
	return 0
}
