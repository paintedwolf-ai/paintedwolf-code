//go:build !darwin

package main

import (
	"context"
	"fmt"
	"runtime"
)

func currentFDCount(context.Context, int) (int, error) {
	return 0, fmt.Errorf("process descriptor measurement is unsupported on %s", runtime.GOOS)
}
