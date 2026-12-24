//go:build darwin

package exec

import (
	"os/exec"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// waitWithLaunchMark reaps cmd and settles its launch mark. It returns how many
// processes that ended, what it could not end, and the wait's own error.
func waitWithLaunchMark(cmd *exec.Cmd) (ended int, stopErr, waitErr error) {
	value, ok := preparedLifecycles.Load(cmd)
	if !ok {
		return 0, nil, cmd.Wait()
	}
	mark := value.(*preparedLifecycle).launchMark
	if mark.Path() == "" || cmd.Process == nil {
		return 0, nil, cmd.Wait()
	}
	if !osprocess.Exited(cmd.Process.Pid) {
		// A failed observation cannot authorize settling a still-running launch.
		waitErr = cmd.Wait()
		ended, stopErr = mark.Settle()
		return ended, stopErr, waitErr
	}
	// Release inherited output descriptors before native Wait starts draining.
	ended, stopErr = mark.Settle()
	return ended, stopErr, cmd.Wait()
}
