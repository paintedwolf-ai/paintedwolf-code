//go:build unix && !darwin && !linux

package exec

import "os/exec"

// Native non-Darwin, non-Linux ownership settles through the existing run guard.
func waitWithLaunchMark(cmd *exec.Cmd) (int, error) { return 0, cmd.Wait() }
