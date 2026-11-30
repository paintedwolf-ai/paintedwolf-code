//go:build unix && !darwin

package exec

import "os/exec"

// Native non-Darwin ownership settles through the existing run guard.
func waitWithLaunchMark(cmd *exec.Cmd) error { return cmd.Wait() }
