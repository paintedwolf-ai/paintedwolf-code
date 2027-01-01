//go:build darwin

package fseffect

import (
	"time"

	"golang.org/x/sys/unix"
)

// modifyTimeMovesBirth reports that setting this modification time also sets
// the entry's birth time back. macOS keeps birth at or before modification.
func modifyTimeMovesBirth(fd int, modify time.Time) (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, err
	}
	return modify.Before(time.Unix(st.Btim.Unix())), nil
}
