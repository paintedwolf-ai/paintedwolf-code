//go:build darwin

package osprocess

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// zombieState is SZOMB of <sys/proc.h>.
const zombieState = 5

// GroupCommands names the running programs of a process group.
func GroupCommands(pgid int) ([]string, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return nil, fmt.Errorf("read process group: %w", err)
	}
	var names []string
	for i := range procs {
		if procs[i].Proc.P_stat != zombieState {
			names = append(names, unix.ByteSliceToString(procs[i].Proc.P_comm[:]))
		}
	}
	return names, nil
}
