//go:build linux

package exec

import (
	"os/exec"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
)

func waitWithLaunchMark(cmd *exec.Cmd, _ sandboxmark.Launch) (ended osprocess.Ended, stopErr, waitErr error) {
	waitErr = cmd.Wait()
	return confine.SettledProcesses(cmd), nil, waitErr
}

// launchMark is empty: only the macOS sandbox marks a launch.
func launchMark(*exec.Cmd) sandboxmark.Launch { return sandboxmark.Launch{} }
