//go:build !darwin && !linux

package fseffect

import "os"

func MkdirApproved(Location, string, os.FileMode) (string, func(), error) {
	return "", nil, ErrUnsupported
}

func CreateApprovedFile(Location, string, os.FileMode) (string, func(), error) {
	return "", nil, ErrUnsupported
}

func OpenApprovedFileRead(Location, string, string) (*os.File, error) {
	return nil, ErrUnsupported
}
