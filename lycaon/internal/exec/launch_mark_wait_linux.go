//go:build linux

package exec

import (
	"os/exec"

	"github.com/lycaon/lycaon/internal/confine"
)

func waitWithLaunchMark(cmd *exec.Cmd) (ended int, stopErr, waitErr error) {
	waitErr = cmd.Wait()
	return confine.SettledProcesses(cmd), nil, waitErr
}
