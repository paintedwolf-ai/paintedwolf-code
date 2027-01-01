//go:build linux

package fseffect

import "time"

// modifyTimeMovesBirth is false on Linux, where no call changes a birth time.
func modifyTimeMovesBirth(int, time.Time) (bool, error) { return false, nil }
