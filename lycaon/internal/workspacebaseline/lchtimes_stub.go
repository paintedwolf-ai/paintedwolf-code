//go:build !darwin && !linux

package workspacebaseline

import (
	"os"
	"time"
)

// lchtimes leaves symlink timestamps alone where the platform has no call for it.
func lchtimes(*os.Root, string, time.Time) error { return nil }
