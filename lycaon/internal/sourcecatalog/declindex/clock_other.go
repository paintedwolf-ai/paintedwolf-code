//go:build !linux

package declindex

import "time"

func kernelClockNow() (time.Time, bool) {
	return time.Now(), true
}
