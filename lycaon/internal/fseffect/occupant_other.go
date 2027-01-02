//go:build !darwin && !linux

package fseffect

import "os"

// ReplaceChild is unavailable without an exchange of names.
func ReplaceChild(*os.Root, string, string, Occupant) error { return ErrUnsupported }

// RemoveChild is unavailable without a rename that replaces nothing.
func RemoveChild(*os.Root, string, string, Occupant) error { return ErrUnsupported }

// publishLink puts a prepared link at the target's name.
func publishLink(parent *os.Root, staged, name string, check func() error) error {
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	return parent.Rename(staged, name)
}

// InjectAsideUnlinkFailureForTest is a no-op on platforms without Unix
// compared replacement.
func InjectAsideUnlinkFailureForTest() func() { return func() {} }
