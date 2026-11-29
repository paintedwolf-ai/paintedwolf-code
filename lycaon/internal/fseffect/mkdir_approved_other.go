//go:build !darwin && !linux

package fseffect

import "os"

func MkdirApproved(Location, string) (string, func(), error) {
	return "", nil, ErrUnsupported
}

func CreateApprovedFile(Location, string) (string, error) {
	return "", ErrUnsupported
}

func OpenApprovedFileRead(Location, string, string) (*os.File, error) {
	return nil, ErrUnsupported
}
