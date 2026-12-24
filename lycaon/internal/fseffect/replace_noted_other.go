//go:build !darwin && !linux

package fseffect

import (
	"errors"
	"os"
	"syscall"
)

// Noted is what stood at a name when a caller began to compare it.
type Noted struct{ present, directory bool }

// Present reports whether there was an entry.
func (n Noted) Present() bool { return n.present }

// Directory reports whether the entry was a directory.
func (n Noted) Directory() bool { return n.directory }

// Note looks at a name beneath root.
func Note(root *os.Root, rel string) (Noted, error) {
	info, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return Noted{}, nil
	}
	return Noted{present: err == nil, directory: err == nil && info.IsDir()}, err
}

// ReplaceNoted publishes a staged entry. This platform has no exchange of names
// to find a save in between with.
func ReplaceNoted(root *os.Root, staged, rel string, noted Noted, _ string) error {
	if !noted.present {
		return RenameToFree(root, staged, rel)
	}
	return root.Rename(staged, rel)
}

// SettleExchange has nothing to do where names are not exchanged.
func SettleExchange(Location, string, []string, []string) error { return nil }

// RemoveNoted removes an entry.
func RemoveNoted(root *os.Root, rel string, _ Noted, _ string) error { return root.Remove(rel) }
