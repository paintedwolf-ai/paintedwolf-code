package main

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
)

func currentFDCount(ctx context.Context, pid int) (int, error) {
	out, err := exec.CommandContext(ctx, "lsof", "-a", "-p", strconv.Itoa(pid), "-Fn").Output() //nolint:gosec // PID belongs to the runner's child.
	if err != nil {
		return 0, fmt.Errorf("measure process descriptors: %w", err)
	}
	return parseFDCount(string(out))
}
