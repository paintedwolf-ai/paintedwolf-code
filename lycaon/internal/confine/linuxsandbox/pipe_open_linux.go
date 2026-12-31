//go:build linux

package linuxsandbox

import (
	"errors"
	"os"
	"strconv"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The performer serves every name change of the sandbox on one thread, so it
// must not wait where an open of a named pipe does: for the other end. It holds
// such an open aside, retries it between calls, and answers it when the other
// end comes or the caller has a signal to handle.

// pipeRetry is how often a held open looks for the other end.
const pipeRetry = 10 * time.Millisecond

// errPipeWaits marks an open whose other end nobody has opened.
var errPipeWaits = errors.New("no process has the pipe's other end open")

// pipeOpen is one open that waits for a pipe's other end.
type pipeOpen struct {
	call pathCall
	// pin is the pipe a writer opens again on each try; the open was decided on
	// it, whatever its name leads to by then.
	pin int
	// reader is the read end a reader already holds, as the kernel counts a
	// waiting reader, so a writer can come.
	reader       int
	interruption interruption
}

// openOrWait opens name, or returns the held open when it would wait for a
// pipe's other end.
func openOrWait(dirfd int, name string, how unix.OpenHow) (int, *pipeOpen, error) {
	pin := waitingPipe(dirfd, name, how)
	if pin < 0 {
		fd, err := unix.Openat2(dirfd, name, &how)
		return fd, nil, err
	}
	how.Flags |= unix.O_NONBLOCK
	fd, err := unix.Openat2(dirfd, name, &how)
	switch {
	case errors.Is(err, unix.ENXIO):
		return -1, &pipeOpen{pin: pin, reader: -1}, nil
	case err == nil && how.Flags&unix.O_ACCMODE == unix.O_RDONLY && isPipe(fd):
		_ = unix.Close(pin)
		return -1, &pipeOpen{pin: -1, reader: fd}, nil
	case err == nil:
		fd, err = waitAgain(fd)
	}
	_ = unix.Close(pin)
	return fd, nil, err
}

// waitingPipe pins the pipe an open could wait on, or returns -1.
func waitingPipe(dirfd int, name string, how unix.OpenHow) int {
	const exclusive = unix.O_CREAT | unix.O_EXCL
	if how.Flags&(unix.O_NONBLOCK|unix.O_PATH|unix.O_DIRECTORY) != 0 || how.Flags&exclusive == exclusive || how.Flags&unix.O_ACCMODE == unix.O_RDWR {
		return -1
	}
	fd, err := unix.Openat2(dirfd, name, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC | how.Flags&unix.O_NOFOLLOW, Resolve: how.Resolve})
	if err != nil {
		return -1
	}
	if !isPipe(fd) {
		_ = unix.Close(fd)
		return -1
	}
	return fd
}

func isPipe(fd int) bool {
	var st unix.Stat_t
	return unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFIFO
}

// waitAgain takes O_NONBLOCK, which the caller did not ask for, off fd.
func waitAgain(fd int) (int, error) {
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err == nil {
		_, err = unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags&^unix.O_NONBLOCK)
	}
	if err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// try returns the opened end once the other one is there, or errPipeWaits.
func (p *pipeOpen) try() (int, error) {
	fd := p.reader
	if fd < 0 {
		const once = unix.O_CREAT | unix.O_TRUNC | unix.O_NOFOLLOW
		var err error
		fd, err = unix.Open("/proc/self/fd/"+strconv.Itoa(p.pin), int(p.call.Flags)&^once|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENXIO) {
			return -1, errPipeWaits
		}
		if err != nil {
			return -1, err
		}
	} else if !writerCame(fd) {
		return -1, errPipeWaits
	}
	p.reader = -1
	return waitAgain(fd)
}

// writerCame reports whether a writer has the pipe open or has had it open since
// fd was. An empty pipe with a writer and one without look alike to poll;
// tee tells them apart and takes no data out.
func writerCame(fd int) bool {
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	if n, err := unix.Poll(poll, 0); err == nil && n > 0 {
		return true
	}
	var scratch [2]int
	if err := unix.Pipe2(scratch[:], unix.O_CLOEXEC); err != nil {
		return false
	}
	defer func() { _, _ = unix.Close(scratch[0]), unix.Close(scratch[1]) }()
	n, err := unix.Tee(fd, scratch[1], 1, unix.SPLICE_F_NONBLOCK)
	return n > 0 || errors.Is(err, unix.EAGAIN)
}

func (p *pipeOpen) close() {
	for _, fd := range []int{p.pin, p.reader} {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}
}

// settle tries the open again and answers its caller once it has a result. It
// reports whether the open is over, also because its caller ended.
func (p *pipeOpen) settle(listener int) bool {
	id := p.call.Notification
	if ioctlPtr(listener, unix.SECCOMP_IOCTL_NOTIF_ID_VALID, unsafe.Pointer(&id)) != nil {
		p.close()
		return true
	}
	opened, err := p.try()
	if errors.Is(err, errPipeWaits) {
		// The caller's thread as the sandbox's own /proc numbers it.
		status, readErr := os.ReadFile("/proc/" + strconv.Itoa(p.call.Thread) + "/status")
		if readErr != nil {
			return false
		}
		errno := p.interruption.of(status, time.Now())
		if errno == 0 {
			return false
		}
		err = errno
	}
	answerKernel(listener, p.call, errnoResult(err), opened)
	if opened >= 0 {
		_ = unix.Close(opened)
	}
	p.close()
	return true
}
