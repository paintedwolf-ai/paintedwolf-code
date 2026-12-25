//go:build darwin || linux

package osprocess

import (
	"context"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// AwaitEnd blocks until the recorded process has ended, whoever started it. It
// returns an error when ctx ends first or the end cannot be observed.
func (inc Incarnation) AwaitEnd(ctx context.Context) error {
	if inc.PID <= 0 || inc.Start <= 0 {
		return errors.New("process has no recorded identity")
	}
	exit, err := openExit(inc.PID)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(exit) }()
	// Read after the process is held, so that a later one cannot take its place.
	if start, ok := StartTime(inc.PID); ok && start != inc.Start {
		return nil
	}
	wait := []unix.PollFd{{Fd: int32(exit), Events: unix.POLLIN}} //nolint:gosec // G115 — a descriptor fits
	if ctx.Done() != nil {
		canceled, cancel, err := os.Pipe()
		if err != nil {
			return err
		}
		defer func() { _ = canceled.Close() }()
		stop := context.AfterFunc(ctx, func() { _ = cancel.Close() })
		defer func() {
			if stop() {
				_ = cancel.Close()
			}
		}()
		wait = append(wait, unix.PollFd{Fd: int32(canceled.Fd()), Events: unix.POLLIN}) //nolint:gosec // G115 — a descriptor fits
	}
	for {
		if _, err := unix.Poll(wait, -1); errors.Is(err, unix.EINTR) {
			continue
		} else if err != nil {
			return err
		}
		if wait[0].Revents&unix.POLLIN != 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("the end of the process cannot be observed")
	}
}
