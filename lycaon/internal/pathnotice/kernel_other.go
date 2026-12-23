//go:build !darwin && !linux

package pathnotice

import (
	"errors"
	"io/fs"

	"github.com/lycaon/lycaon/internal/descriptors"
)

type kernel struct{}

func newKernel() (*kernel, error) {
	return nil, errors.New("following single files is not supported on this system")
}

func (*kernel) add(string) (int, fs.FileInfo, *descriptors.Lease, error) {
	return 0, nil, nil, ErrLimit
}
func (*kernel) remove(int, *descriptors.Lease) {}
func (*kernel) stop()                          {}
func (*kernel) run(func(int, bool))            {}
