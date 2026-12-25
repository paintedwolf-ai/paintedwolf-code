//go:build darwin

package exec

import (
	"os/exec"
	"syscall"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
)

// waitWithLaunchMark reaps cmd and ends what still runs under its launch mark. It
// returns how many processes that were, what it could not end, and the wait's own
// error.
func waitWithLaunchMark(cmd *exec.Cmd) (ended int, stopErr, waitErr error) {
	mark := launchMark(cmd)
	if mark == (sandboxmark.Launch{}) || cmd.Process == nil {
		return 0, nil, cmd.Wait()
	}
	if !osprocess.Exited(cmd.Process.Pid) {
		// A failed observation cannot authorize settling a still-running launch.
		waitErr = cmd.Wait()
		ended, stopErr = defaultReaperOps().endMarked(mark)
		return ended, stopErr, waitErr
	}
	// Release inherited output descriptors before native Wait starts draining.
	ended, stopErr = defaultReaperOps().endMarked(mark)
	return ended, stopErr, cmd.Wait()
}

// launchMark is the sandbox mark that cmd was launched with, if any.
func launchMark(cmd *exec.Cmd) sandboxmark.Launch {
	if value, ok := preparedLifecycles.Load(cmd); ok {
		return value.(*preparedLifecycle).launchMark
	}
	return sandboxmark.Launch{}
}

// endMarked ends what runs under mark, within the time any end has.
func (ops reaperOps) endMarked(mark sandboxmark.Launch) (int, error) {
	killed := map[osprocess.Incarnation]bool{}
	signal := ops.signalProcess
	ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		err := signal(inc, sig)
		if err == nil {
			killed[inc] = true
		}
		return err
	}
	err := awaitEnd([]func() error{func() error { return ops.killMarked(mark) }}, ops.endLimit)
	return len(killed), err
}
