//go:build !darwin

package main

import (
	"context"
	"fmt"
	"runtime"
)

func readPlatformFDOutput(context.Context, int) (string, error) {
	return "", fmt.Errorf("process descriptor measurement is unsupported on %s", runtime.GOOS)
}
