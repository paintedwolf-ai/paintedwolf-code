package main

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

func currentFDCount(ctx context.Context, pid int) (int, error) {
	out, err := exec.CommandContext(ctx, "lsof", "-a", "-p", strconv.Itoa(pid), "-Fn").Output() //nolint:gosec // PID belongs to the runner's child.
	if err != nil {
		return 0, fmt.Errorf("measure process descriptors: %w", err)
	}
	return parseFDCount(string(out))
}

func parseFDCount(output string) (int, error) {
	count := 0
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		value := strings.TrimPrefix(scanner.Text(), "f")
		if value != scanner.Text() && isDecimal(value) {
			count++
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("read process descriptor measurement: %w", err)
	}
	if count == 0 {
		return 0, fmt.Errorf("process descriptor measurement has no numeric descriptors")
	}
	return count, nil
}

func isDecimal(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}
