//go:build !linux

package declindex

import "time"

func kernelClockNow() time.Time {
	return time.Now()
}
