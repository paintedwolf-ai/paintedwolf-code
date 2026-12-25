package fspath

import (
	"errors"
	"io/fs"
	"syscall"
)

// Gone reports that a read proved the path absent. No other failure does.
func Gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}
