//go:build !darwin && !linux

package fseffect

func MkdirApproved(Location, string) (string, func(), error) {
	return "", nil, ErrUnsupported
}

func CreateApprovedFile(Location, string) (string, error) {
	return "", ErrUnsupported
}
