//go:build linux || darwin

package fseffect

import (
	"os"
	"syscall"
)

// LinkedIdentity observes a contained regular file without opening contents.
func (r *ReadRoot) LinkedIdentity(rel string) (func(os.FileInfo) bool, error) {
	st, err := r.Stat(rel, true, nil)
	if err != nil || !st.Mode.IsRegular() || st.Links < 2 {
		return nil, err
	}
	return func(info os.FileInfo) bool {
		other, ok := info.Sys().(*syscall.Stat_t)
		return ok && uint64(other.Dev) == st.Device && uint64(other.Ino) == st.Inode
	}, nil
}
