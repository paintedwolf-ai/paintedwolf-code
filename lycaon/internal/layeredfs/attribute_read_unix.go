//go:build linux || darwin

package layeredfs

import (
	"bytes"
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// FileXattrs reads the worker-visible attributes of the same open file used for its bytes.
func FileXattrs(file *os.File) (map[string][]byte, error) {
	defer runtime.KeepAlive(file)
	return listXattrFD(int(file.Fd()))
}

func listXattrFD(fd int) (map[string][]byte, error) {
	return readAttributes(func(buf []byte) (int, error) { return unix.Flistxattr(fd, buf) }, func(name string, buf []byte) (int, error) { return unix.Fgetxattr(fd, name, buf) })
}

func readAttributes(list func([]byte) (int, error), get func(string, []byte) (int, error)) (map[string][]byte, error) {
	n, err := list(nil)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
		return nil, nil
	}
	if err != nil || n == 0 {
		return nil, err
	}
	buf := make([]byte, n)
	n, err = list(buf)
	if err != nil {
		return nil, attributeError(err)
	}
	if n != len(buf) {
		return nil, ErrSourceChangedDuringCapture
	}
	attrs := make(map[string][]byte)
	for _, raw := range bytes.Split(buf, []byte{0}) {
		name := string(raw)
		if name == "" || SystemXattr(name) {
			continue
		}
		size, err := get(name, nil)
		if err != nil {
			return nil, attributeError(err)
		}
		value := make([]byte, size)
		got, err := get(name, value)
		if err != nil {
			return nil, attributeError(err)
		}
		if got != size {
			return nil, ErrSourceChangedDuringCapture
		}
		attrs[name] = value
	}
	if len(attrs) == 0 {
		return nil, nil
	}
	return attrs, nil
}

func attributeError(err error) error {
	if errors.Is(err, unix.ERANGE) || errors.Is(err, missingAttribute) {
		return ErrSourceChangedDuringCapture
	}
	return err
}
