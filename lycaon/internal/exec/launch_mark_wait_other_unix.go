//go:build unix && !darwin && !linux

package exec

import "os/exec"

// Native non-Darwin, non-Linux ownership settles through the existing run guard.
func waitWithLaunchMark(cmd *exec.Cmd) (int, error, error) { return 0, nil, cmd.Wait() }

// launchMark is empty: only the macOS sandbox marks a launch.
func launchMark(*exec.Cmd) string { return "" }
