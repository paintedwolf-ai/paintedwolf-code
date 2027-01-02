//go:build darwin

package exec

import (
	"os/exec"
	"syscall"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
)

// waitWithLaunchMark reaps cmd and ends what still runs under its mark. It
// returns who that was beside those already noted, what it could not end, and the
// wait's own error.
func waitWithLaunchMark(cmd *exec.Cmd, mark sandboxmark.Launch, noted func(osprocess.Incarnation) bool) (ended osprocess.Ended, stopErr, waitErr error) {
	if mark == (sandboxmark.Launch{}) || cmd.Process == nil {
		return osprocess.Ended{}, nil, cmd.Wait()
	}
	if !osprocess.Exited(cmd.Process.Pid) {
		// A failed observation cannot authorize settling a still-running launch.
		waitErr = cmd.Wait()
		ended, stopErr = defaultReaperOps().endMarked(mark, noted)
		return ended, stopErr, waitErr
	}
	// Release inherited output descriptors before native Wait starts draining.
	ended, stopErr = defaultReaperOps().endMarked(mark, noted)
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
func (ops reaperOps) endMarked(mark sandboxmark.Launch, noted func(osprocess.Incarnation) bool) (osprocess.Ended, error) {
	var ended osprocess.Ended
	killed := map[osprocess.Incarnation]bool{}
	signal := ops.signalProcess
	ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		name, _ := osprocess.CommandName(inc.PID)
		err := signal(inc, sig)
		if err == nil && !killed[inc] && !noted(inc) {
			killed[inc] = true
			ended.Add(name)
		}
		return err
	}
	err := awaitEnd([]func() error{func() error { return ops.killMarked(mark) }}, ops.endLimit)
	return ended, err
}
