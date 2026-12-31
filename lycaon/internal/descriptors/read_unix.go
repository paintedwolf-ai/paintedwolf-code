//go:build unix

package descriptors

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// Tests act strictly after the context checks of waitFDReadable, just before it
// blocks in poll(2), and see what woke it.
var (
	testHookBeforePoll func()
	testHookAfterPoll  func([]unix.PollFd)
)

// pollWait blocks until a descriptor is ready.
func pollWait(fds []unix.PollFd) error {
	if testHookBeforePoll != nil {
		testHookBeforePoll()
	}
	_, err := unix.Poll(fds, -1)
	if testHookAfterPoll != nil && err == nil {
		testHookAfterPoll(fds)
	}
	return err
}

func pollFD(fd uintptr) (int32, error) {
	if fd > math.MaxInt32 {
		return 0, syscall.EBADF
	}
	return int32(fd), nil
}

// fdReadable reports whether fd has bytes ready or has reached EOF/hangup
// without consuming any bytes. Both FileReady and ReadFileContext use it.
func fdReadable(fd int32) (bool, error) {
	for {
		ready := []unix.PollFd{{Fd: fd, Events: unix.POLLIN}}
		count, err := unix.Poll(ready, 0)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return false, err
		}
		return count > 0, nil
	}
}

// FileReady reports whether f has bytes buffered or has reached EOF/hangup
// without consuming any bytes.
func FileReady(f *os.File) bool {
	raw, err := f.SyscallConn()
	if err != nil {
		return false
	}
	var ready bool
	if ctrlErr := raw.Control(func(fd uintptr) {
		pfd, perr := pollFD(fd)
		if perr != nil {
			return
		}
		ready, _ = fdReadable(pfd)
	}); ctrlErr != nil {
		return false
	}
	return ready
}

// ReadFileContext reads from f without blocking uninterruptibly on a pipe
// whose open file description was switched to blocking mode by os/exec.
// It checks readability via poll(2) before calling syscall.Read so a canceled
// ctx interrupts a waiting read without closing f or consuming any bytes.
func ReadFileContext(ctx, scopeCtx context.Context, f *os.File, b []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(b) == 0 {
		return 0, nil
	}
	raw, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}
	var n int
	var readErr error
	ctrlErr := raw.Control(func(fd uintptr) {
		pfd, perr := pollFD(fd)
		if perr != nil {
			readErr = perr
			return
		}
		n, readErr = pollAndReadFD(ctx, scopeCtx, pfd, b)
	})
	if ctrlErr != nil {
		return 0, ctrlErr
	}
	return n, readErr
}

func pollAndReadFD(ctx, scopeCtx context.Context, fd int32, b []byte) (int, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if scopeCtx != nil && scopeCtx.Err() != nil {
			return 0, io.EOF
		}
		// Fast path: if bytes or EOF are already buffered, read immediately
		// without allocating a wakeup pipe.
		ready, err := fdReadable(fd)
		if err != nil {
			return 0, err
		}
		if !ready {
			if err := waitFDReadable(ctx, scopeCtx, fd); err != nil {
				return 0, err
			}
		}
		n, rerr := syscall.Read(int(fd), b)
		if rerr != nil {
			if errors.Is(rerr, syscall.EINTR) || errors.Is(rerr, syscall.EAGAIN) {
				continue
			}
			return n, rerr
		}
		if n == 0 {
			return 0, io.EOF
		}
		return n, nil
	}
}

func waitFDReadable(ctx, scopeCtx context.Context, fd int32) error {
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() {
		_ = wakeR.Close()
		_ = wakeW.Close()
	}()
	var wakeOnce sync.Once
	wake := func() {
		wakeOnce.Do(func() {
			_, _ = wakeW.Write([]byte{0})
		})
	}
	if ctx.Done() != nil {
		stop := context.AfterFunc(ctx, wake)
		defer stop()
	}
	if scopeCtx != nil && scopeCtx.Done() != nil {
		stop := context.AfterFunc(scopeCtx, wake)
		defer stop()
	}
	wakeRaw, err := wakeR.SyscallConn()
	if err != nil {
		return err
	}
	var waitErr error
	ctrlErr := wakeRaw.Control(func(wakeFD uintptr) {
		wfd, werr := pollFD(wakeFD)
		if werr != nil {
			waitErr = werr
			return
		}
		fds := []unix.PollFd{
			{Fd: fd, Events: unix.POLLIN},
			{Fd: wfd, Events: unix.POLLIN},
		}
		for {
			if err := ctx.Err(); err != nil {
				waitErr = err
				return
			}
			if scopeCtx != nil && scopeCtx.Err() != nil {
				waitErr = io.EOF
				return
			}
			perr := pollWait(fds)
			if perr != nil {
				if errors.Is(perr, syscall.EINTR) {
					continue
				}
				waitErr = perr
				return
			}
			if fds[1].Revents != 0 {
				if err := ctx.Err(); err != nil {
					waitErr = err
					return
				}
				waitErr = io.EOF
				return
			}
			if fds[0].Revents != 0 {
				return
			}
		}
	})
	if ctrlErr != nil {
		return ctrlErr
	}
	return waitErr
}
