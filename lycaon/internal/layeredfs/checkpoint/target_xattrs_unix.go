//go:build darwin || linux

package checkpoint

import (
	"bytes"
	"os"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"golang.org/x/sys/unix"
)

// targetFileIdentityAndLinks names the inode with its birth time or generation:
// a device and inode number alone match a new file that reused a freed number.
func targetFileIdentityAndLinks(file *os.File, info os.FileInfo) (string, uint64, error) {
	id, err := fspath.FileIdentity(file)
	if err != nil {
		return "", 0, err
	}
	links := uint64(1)
	if info != nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			links = uint64(st.Nlink)
		}
	}
	return id, links, nil
}

func applyFileXattrs(file *os.File, attrs map[string][]byte) error {
	current, err := layeredfs.FileXattrs(file)
	if err != nil {
		return err
	}
	for key := range current {
		if _, keep := attrs[key]; !keep {
			if err := unix.Fremovexattr(int(file.Fd()), key); err != nil {
				return err
			}
		}
	}
	for key, value := range attrs {
		if layeredfs.SystemXattr(key) {
			continue
		}
		if existing, ok := current[key]; ok && bytes.Equal(existing, value) {
			continue
		}
		if err := unix.Fsetxattr(int(file.Fd()), key, value, 0); err != nil {
			return err
		}
	}
	return nil
}
