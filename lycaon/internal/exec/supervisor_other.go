//go:build !linux

package exec

import (
	"os"
	"os/exec"

	"github.com/lycaon/lycaon/internal/osprocess"
)

func superviseCommand(cmd *exec.Cmd, cleanup func(), _ ProcessPriority) (*exec.Cmd, func(), error) {
	if err := ensureReaper(); err != nil {
		cleanup()
		return nil, nil, err
	}
	return cmd, cleanup, nil
}
func commandSupervisor(*exec.Cmd) bool                   { return false }
func runsSupervisor(osprocess.Incarnation) (bool, error) { return false, nil }
func signalSupervisor(int, int64, bool) bool             { return false }

func supervisorLaunch(*exec.Cmd) (int, func(*os.ProcessState) (osprocess.Ended, error), error) {
	return 0, nil, nil
}

func launchTarget(cmd *exec.Cmd) string { return cmd.Path }
