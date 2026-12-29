//go:build linux

package osprocess

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"testing"
)

// The session scan tells a vanished process from an unreadable one by ESRCH.
func TestLinuxSessionOfReportsOnlyVanishedProcessesAsGone(t *testing.T) {
	stat := func(pid, sid int) []byte {
		return fmt.Appendf(nil, "%d (sleep) S 1 %d %d 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 12345 0 0", pid, sid, sid)
	}
	for name, tc := range map[string]struct {
		raw     []byte
		err     error
		wantSID int
		wantErr error
	}{
		"readable":              {raw: stat(501, 500), wantSID: 500},
		"vanished before open":  {err: os.ErrNotExist, wantErr: syscall.ESRCH},
		"vanished during read":  {err: syscall.ESRCH, wantErr: syscall.ESRCH},
		"another user's":        {err: os.ErrPermission, wantErr: os.ErrPermission},
		"read failed":           {err: syscall.EIO, wantErr: syscall.EIO},
		"not a stat record":     {raw: []byte("corrupt"), wantErr: errInvalidProcStat},
		"record of another PID": {raw: stat(502, 500), wantErr: errInvalidProcStat},
	} {
		t.Run(name, func(t *testing.T) {
			sid, err := linuxSessionOf(func(int) ([]byte, error) { return tc.raw, tc.err }, 501)
			if sid != tc.wantSID || !errors.Is(err, tc.wantErr) {
				t.Fatalf("session = %d, %v; want %d, %v", sid, err, tc.wantSID, tc.wantErr)
			}
		})
	}
}
