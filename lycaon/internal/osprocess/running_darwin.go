//go:build darwin

package osprocess

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// Running lists every process that can still run its own code.
func Running() ([]Incarnation, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	running := make([]Incarnation, 0, len(procs))
	for i := range procs {
		if pid := int(procs[i].Proc.P_pid); pid > 0 && procs[i].Proc.P_stat != darwinZombie {
			running = append(running, Incarnation{PID: pid, Start: darwinStart(&procs[i])})
		}
	}
	return running, nil
}
