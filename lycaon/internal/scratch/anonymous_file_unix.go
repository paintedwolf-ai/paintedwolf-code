//go:build darwin || linux

package scratch

import "os"

// OpenAnonymous creates a private scratch file with no reopenable payload name.
func OpenAnonymous(dir, pattern string) (*os.File, error) {
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	if err := os.Remove(file.Name()); err != nil { // #nosec G703 -- The name comes from the temporary file created above.
		_ = file.Close()
		return nil, err
	}
	return file, nil
}
