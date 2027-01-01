//go:build linux

package osprocess

import (
	"errors"
	"io/fs"
	"slices"
	"syscall"
	"testing"
)

// The table names a process it could not read, unless that process is gone or
// hidden, and keeps every one it could.
func TestAnUnreadableProcessCostsTheTableNoOther(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		missing bool
	}{
		"readable":             {},
		"vanished before open": {err: fs.ErrNotExist},
		"vanished during read": {err: syscall.ESRCH},
		"another user's":       {err: fs.ErrPermission},
		"read failed":          {err: syscall.EIO, missing: true},
		"no descriptor left":   {err: syscall.EMFILE, missing: true},
		"not a stat record":    {err: ErrInvalidLinuxStat, missing: true},
	} {
		t.Run(name, func(t *testing.T) {
			table, err := linuxTable([]int{501, 502, 503}, func(pid int) (LinuxStat, error) {
				if pid == 502 && tc.err != nil {
					return LinuxStat{}, tc.err
				}
				return LinuxStat{PID: pid}, nil
			})
			if (err != nil) != tc.missing || tc.missing && !errors.Is(err, tc.err) {
				t.Errorf("the table reported %v, want an error: %t", err, tc.missing)
			}
			var pids []int
			for _, record := range table {
				pids = append(pids, record.PID)
			}
			want := []int{501, 502, 503}
			if tc.err != nil {
				want = []int{501, 503}
			}
			if !slices.Equal(pids, want) {
				t.Errorf("the table holds %v, want %v", pids, want)
			}
		})
	}
}
