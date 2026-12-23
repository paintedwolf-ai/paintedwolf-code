package main

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
)

func readPlatformFDOutput(ctx context.Context, pid int) (string, error) {
	out, err := exec.CommandContext(ctx, "lsof", "-a", "-p", strconv.Itoa(pid), "-Ff").Output() //nolint:gosec // PID belongs to the runner's child.
	if err != nil {
		return "", fmt.Errorf("measure process descriptors: %w", err)
	}
	return string(out), nil
}
