//go:build linux

package linuxsandbox

import (
	"errors"
	"runtime"
	"strconv"
	"sync"

	"golang.org/x/sys/unix"
)

// Opening a FIFO waits until another program opens its other end, which may
// need the performer for that. So the performer never waits for one in its
// loop: a fifoOpen is decided there and completed on a thread of its own.

// fifoOpen is an open that has been decided and may wait.
type fifoOpen struct {
	// handle pins the FIFO without opening it.
	handle   int
	flags    int
	dev, ino uint64
}

// openOrWait opens path, or returns what to wait for.
func openOrWait(dirfd int, path string, how *unix.OpenHow) (int, *fifoOpen, error) {
	if mayWait(how.Flags) {
		pin := unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC | how.Flags&(unix.O_NOFOLLOW|unix.O_DIRECTORY), Resolve: how.Resolve}
		if handle, err := unix.Openat2(dirfd, path, &pin); err == nil {
			var st unix.Stat_t
			if unix.Fstat(handle, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFIFO {
				flags := int(how.Flags &^ (unix.O_CREAT | unix.O_TRUNC | unix.O_NOFOLLOW))
				return -1, &fifoOpen{handle: handle, flags: flags, dev: uint64(st.Dev), ino: st.Ino}, nil
			}
			_ = unix.Close(handle)
		}
	}
	fd, err := unix.Openat2(dirfd, path, how)
	return fd, nil, err
}

// mayWait reports whether an open with these flags waits when it meets a FIFO.
func mayWait(flags uint64) bool {
	const exclusive = unix.O_CREAT | unix.O_EXCL
	return flags&(unix.O_NONBLOCK|unix.O_PATH) == 0 && flags&exclusive != exclusive && flags&unix.O_ACCMODE != unix.O_RDWR
}

func (o *fifoOpen) open(flags int) (int, error) {
	for {
		fd, err := unix.Open("/proc/self/fd/"+strconv.Itoa(o.handle), flags|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

func (o *fifoOpen) writes() bool { return o.flags&unix.O_ACCMODE == unix.O_WRONLY }

func (o *fifoOpen) sameFIFO(other *fifoOpen) bool { return o.dev == other.dev && o.ino == other.ino }

// partnered reports whether the FIFO's other end is open, or has left data,
// for the end o opened as fd.
func (o *fifoOpen) partnered(fd int) bool {
	if o.writes() {
		probe, err := o.open(unix.O_WRONLY | unix.O_NONBLOCK)
		if err == nil {
			_ = unix.Close(probe)
		}
		return err == nil
	}
	ready := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	if _, err := unix.Poll(ready, 0); err != nil {
		return true
	}
	return ready[0].Revents&unix.POLLIN != 0 || ready[0].Revents&unix.POLLHUP == 0
}

// fifoWait is one calling thread's open that has not reached it yet.
type fifoWait struct {
	*fifoOpen
	call pathCall
	// opened is an end that is open while its caller restarts the call, or -1.
	opened int
	// released is set when the performer, not a partner, let the open return.
	released  bool
	abandoned bool
	// releaser is the end that lets an abandoned open return, or -1.
	releaser int
	// ended wakes the watch on the caller.
	ended int
}

// fifoWaits are the opens under way, by calling thread: a thread is in one
// call at a time.
type fifoWaits struct {
	mu      sync.Mutex
	threads map[int]*fifoWait
	// releasing are abandoned waits whose open has not returned yet; settled
	// announces each one that has.
	releasing map[*fifoWait]struct{}
	settled   *sync.Cond
	// reply answers a call and reports whether its caller was still in it.
	reply func(call pathCall, result pathResult, opened int) bool
}

func newFIFOWaits(reply func(pathCall, pathResult, int) bool) *fifoWaits {
	w := &fifoWaits{threads: map[int]*fifoWait{}, releasing: map[*fifoWait]struct{}{}, reply: reply}
	w.settled = sync.NewCond(&w.mu)
	return w
}

// begin waits for o on behalf of call, whose process is caller, or -1.
func (w *fifoWaits) begin(call pathCall, o *fifoOpen, caller int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if wait := w.threads[call.Thread]; wait != nil {
		// A signal made the thread restart its call, which goes on waiting.
		interrupted := wait.call
		wait.call = call
		_ = unix.Close(o.handle)
		if caller >= 0 {
			_ = unix.Close(caller)
		}
		w.reply(interrupted, pathResult{Errno: int(unix.EINTR)}, -1)
		if wait.opened >= 0 {
			w.deliver(wait, wait.opened)
		}
		return
	}
	ended, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
	if err != nil {
		if caller >= 0 {
			_ = unix.Close(caller)
		}
		_ = unix.Close(o.handle)
		w.reply(call, errnoResult(err), -1)
		return
	}
	wait := &fifoWait{fifoOpen: o, call: call, opened: -1, releaser: -1, ended: ended}
	w.threads[call.Thread] = wait
	go w.watch(wait, caller)
	go w.run(wait)
}

// supersede ends the wait of a thread that has gone on to another call.
func (w *fifoWaits) supersede(call pathCall, next *fifoOpen) {
	w.mu.Lock()
	defer w.mu.Unlock()
	wait := w.threads[call.Thread]
	if wait != nil && (next == nil || !wait.sameFIFO(next) || wait.flags != next.flags) {
		w.abandon(wait)
	}
}

// close ends every wait.
func (w *fifoWaits) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, wait := range w.threads {
		w.abandon(wait)
	}
}

// watch abandons the wait when its caller has exited. Its thread holds no
// capability and ends with it.
func (w *fifoWaits) watch(wait *fifoWait, caller int) {
	runtime.LockOSThread()
	defer func() {
		_ = unix.Close(wait.ended)
		if caller >= 0 {
			_ = unix.Close(caller)
		}
	}()
	if err := clearCapabilities(); err != nil {
		return
	}
	fds := []unix.PollFd{{Fd: int32(caller), Events: unix.POLLIN}, {Fd: int32(wait.ended), Events: unix.POLLIN}}
	for {
		if _, err := unix.Poll(fds, -1); !errors.Is(err, unix.EINTR) {
			break
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.threads[wait.call.Thread] == wait {
		w.abandon(wait)
	}
}

// run opens the FIFO. Its thread holds no capability and ends with it.
func (w *fifoWaits) run(wait *fifoWait) {
	runtime.LockOSThread()
	defer func() { _ = unix.Close(wait.handle) }()
	if err := clearCapabilities(); err != nil {
		w.finish(wait, -1, unix.EACCES)
		return
	}
	for {
		fd, err := wait.open(wait.flags)
		if w.finish(wait, fd, err) {
			return
		}
	}
}

// finish hands an open's outcome to the caller. It reports false for an open
// that only the performer let return, and which has to wait again.
func (w *fifoWaits) finish(wait *fifoWait, fd int, err error) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for !wait.abandoned && wait.released && w.isReleasing(wait.fifoOpen) {
		w.settled.Wait()
	}
	if wait.abandoned {
		if err == nil {
			_ = unix.Close(fd)
		}
		if wait.releaser >= 0 {
			_ = unix.Close(wait.releaser)
		}
		delete(w.releasing, wait)
		w.settled.Broadcast()
		return true
	}
	if err != nil {
		w.remove(wait)
		w.reply(wait.call, errnoResult(err), -1)
		return true
	}
	if wait.released && !wait.partnered(fd) {
		wait.released = false
		_ = unix.Close(fd)
		return false
	}
	w.deliver(wait, fd)
	return true
}

func (w *fifoWaits) isReleasing(o *fifoOpen) bool {
	for wait := range w.releasing {
		if wait.sameFIFO(o) {
			return true
		}
	}
	return false
}

// deliver gives the caller its open end, or keeps it for the call that a
// signal has made the caller restart.
func (w *fifoWaits) deliver(wait *fifoWait, fd int) {
	if !w.reply(wait.call, pathResult{}, fd) {
		wait.opened = fd
		return
	}
	wait.opened = -1
	_ = unix.Close(fd)
	w.remove(wait)
}

// abandon drops a wait nobody is left to have. An open that is under way
// returns only when the other end is open, so the performer holds that end
// until it has. The FIFO's other waits return too and look for a real partner.
func (w *fifoWaits) abandon(wait *fifoWait) {
	wait.abandoned = true
	w.remove(wait)
	w.reply(wait.call, pathResult{Errno: int(unix.EINTR)}, -1)
	if wait.opened >= 0 {
		_ = unix.Close(wait.opened)
		return
	}
	// A write end alone can't be opened before the reader is in its open.
	flags := unix.O_RDWR
	if wait.writes() {
		flags = unix.O_RDONLY
	}
	fd, err := wait.open(flags | unix.O_NONBLOCK)
	if err != nil {
		w.settled.Broadcast()
		return
	}
	wait.releaser = fd
	for _, other := range w.threads {
		if other.opened < 0 && other.sameFIFO(wait.fifoOpen) {
			other.released = true
		}
	}
	w.releasing[wait] = struct{}{}
	w.settled.Broadcast()
}

func (w *fifoWaits) remove(wait *fifoWait) {
	delete(w.threads, wait.call.Thread)
	one := [8]byte{1}
	_, _ = unix.Write(wait.ended, one[:])
}
