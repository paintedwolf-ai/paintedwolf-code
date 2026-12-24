//go:build !linux

package exec

import (
	"errors"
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
func commandSupervisor(*exec.Cmd) bool { return false }

func signalSupervisor(osprocess.Incarnation, bool) error { return errors.ErrUnsupported }

func supervisorLaunch(*exec.Cmd) (int, error) { return 0, nil }

func launchTarget(cmd *exec.Cmd) string { return cmd.Path }
