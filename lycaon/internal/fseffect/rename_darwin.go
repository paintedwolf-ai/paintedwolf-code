//go:build darwin

package fseffect

import (
	"errors"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func renameNoReplace(from int, name string, to int, dest string) error {
	return renameExclusive(from, name, to, dest)
}

func renameExclusive(from int, name string, to int, dest string) error {
	err := unix.RenameatxNp(from, name, to, dest, unix.RENAME_EXCL)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) {
		return errors.Join(ErrUnsupported, err)
	}
	return err
}

// renameExchange is the kernel call; a test stands in a filesystem without
// atomic exchange.
var renameExchange = func(from int, name string, to int, dest string) error {
	return unix.RenameatxNp(from, name, to, dest, unix.RENAME_SWAP)
}

// utimeOmit leaves one timestamp unchanged in utimensat (sys/stat.h).
const utimeOmit = -2

func platformAccessTime(info os.FileInfo) (time.Time, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(st.Atimespec.Sec, st.Atimespec.Nsec), true
}
