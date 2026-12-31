//go:build linux

package linuxsandbox

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// ERESTARTSYS reaches the program itself when the kernel did not choose the
// calling thread for the signal, so it answers only where that is certain, and
// another thread gets the time to handle a signal to the process.
func TestInterruptionRestartsOnlyTheThreadThatHandlesTheSignal(t *testing.T) {
	const none, term = "0000000000000000", "0000000000004000"
	for _, c := range []struct {
		name, threads, own, shared, blocked string
		first, later                        unix.Errno
	}{
		{"no signal", "1", none, none, none, 0, 0},
		{"signal to the thread", "4", term, none, none, errRestart, errRestart},
		{"signal to a process of one thread", "1", none, term, none, errRestart, errRestart},
		{"signal to a process of several threads", "4", none, term, none, 0, unix.EINTR},
		{"blocked signals", "1", term, term, term, 0, 0},
	} {
		status := []byte("Name:\tprobe\nThreads:\t" + c.threads + "\nSigPnd:\t" + c.own + "\nShdPnd:\t" + c.shared + "\nSigBlk:\t" + c.blocked + "\n")
		var waiting interruption
		start := time.Unix(1, 0)
		first, later := waiting.of(status, start), waiting.of(status, start.Add(interruptionCheck))
		if first != c.first || later != c.later {
			t.Errorf("%s: %v then %v, want %v then %v", c.name, first, later, c.first, c.later)
		}
	}
}
