package adapter

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// CheckMountHelper checks that path is a program this user can start. One that is missing or not
// executable is refused; one whose state could not be read is not.
func CheckMountHelper(path string) error {
	info, err := os.Stat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check mount helper: %w", err)
	}
	if err != nil {
		return fmt.Errorf("%w: mount helper %s is missing", ErrRefused, path)
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		return fmt.Errorf("%w: mount helper %s is not executable", ErrRefused, path)
	}
	return nil
}
