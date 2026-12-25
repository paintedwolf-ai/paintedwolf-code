//go:build linux

package privategit

import (
	"io/fs"
	"math"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

func fillLowerIdentity(le *layeredfs.LowerEntry, info fs.FileInfo) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		le.Dev = st.Dev
		le.Ino = st.Ino
		le.UID = st.Uid
		le.GID = st.Gid
		if st.Nlink > math.MaxUint32 {
			le.Nlink = math.MaxUint32
		} else {
			le.Nlink = uint32(st.Nlink)
		}
	}
}
