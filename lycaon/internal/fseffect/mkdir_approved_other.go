//go:build !darwin && !linux

package fseffect

import (
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
)

func MkdirApproved(Location, string) (string, func(), error) {
	return "", nil, ErrUnsupported
}

func CreateApprovedFile(Location, string, os.FileMode) (string, func(), error) {
	return "", nil, ErrUnsupported
}

func OpenApprovedFileRead(Location, string, string) (*os.File, error) {
	return nil, ErrUnsupported
}

func InspectApprovedDirectory(dir string) (string, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return "", ErrInvalidPath
	}
	f, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", ErrPostcondition
	}
	return fspath.FileIdentity(f)
}

func InspectApprovedCreationParent(parent string) (string, error) {
	return InspectApprovedDirectory(parent)
}
