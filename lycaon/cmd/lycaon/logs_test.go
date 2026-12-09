package main

import (
	"errors"
	"os"
	"testing"
)

// The test binary has no log viewer installed beside it.
func TestLogsSiblingMissingBesideTheHost(t *testing.T) {
	if _, err := resolveLogsSibling(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resolve = %v, want a missing log viewer", err)
	}
}
