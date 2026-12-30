//go:build unix && !darwin && !linux

package exec

import (
	"os/exec"

	"github.com/lycaon/lycaon/internal/sandboxmark"
)

// Native non-Darwin, non-Linux ownership settles through the existing run guard.
func waitWithLaunchMark(cmd *exec.Cmd, _ sandboxmark.Launch) (int, error, error) {
	return 0, nil, cmd.Wait()
}

// launchMark is empty: only the macOS sandbox marks a launch.
func launchMark(*exec.Cmd) sandboxmark.Launch { return sandboxmark.Launch{} }
