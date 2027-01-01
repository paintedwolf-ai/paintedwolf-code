//go:build unix && !darwin && !linux

package exec

import (
	"os/exec"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
)

// Native non-Darwin, non-Linux ownership settles through the existing run guard.
func waitWithLaunchMark(cmd *exec.Cmd, _ sandboxmark.Launch, _ func(osprocess.Incarnation) bool) (osprocess.Ended, error, error) {
	return osprocess.Ended{}, nil, cmd.Wait()
}

// launchMark is empty: only the macOS sandbox marks a launch.
func launchMark(*exec.Cmd) sandboxmark.Launch { return sandboxmark.Launch{} }
