//go:build darwin || linux

package adapter

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

func isXattrUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, errors.ErrUnsupported)
}

func readPathXattrs(p string) (map[string][]byte, error) {
	if readPathXattrsHook != nil {
		if err := readPathXattrsHook(p); err != nil {
			return nil, err
		}
	}
	return layeredfs.LowerXattrs(filepath.Dir(p), filepath.Base(p))
}

func writePathXattrs(p string, xattrs map[string][]byte) error {
	names := make([]string, 0, len(xattrs))
	for k := range xattrs {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		v := xattrs[k]
		if writePathXattrsHook != nil {
			if err := writePathXattrsHook(p, k, v); err != nil {
				return fmt.Errorf("write xattr %q on %q: %w", k, p, err)
			}
		}
		if err := unix.Lsetxattr(p, k, v, 0); err != nil {
			return fmt.Errorf("write xattr %q on %q: %w", k, p, err)
		}
	}
	return nil
}

func removePathXattr(p, name string) error {
	if err := unix.Lremovexattr(p, name); err != nil {
		return fmt.Errorf("remove xattr %q on %q: %w", name, p, err)
	}
	return nil
}
