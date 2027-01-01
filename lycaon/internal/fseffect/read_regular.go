package fseffect

import "io"

// ReadRegular refuses special files and directories instead of treating them as settings.
func ReadRegular(loc Location) ([]byte, error) {
	file, err := OpenRead(loc)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrInvalidPath
	}
	return io.ReadAll(file)
}
