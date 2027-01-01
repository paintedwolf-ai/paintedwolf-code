//go:build darwin

package fseffect

import (
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fspath"
)

// RestoreNativeTrash consumes an exact OS-returned Trash location. macOS permits
// relocating that entry while denying directory handles to the private Trash.
// The destination stays descriptor-relative, jailed, and exclusive.
func RestoreNativeTrash(source string, destination Location, expected string) error {
	if !filepath.IsAbs(source) || expected == "" {
		return fmt.Errorf("invalid native Trash receipt")
	}
	identity, err := fspath.EntryIdentity(source)
	if err != nil {
		return err
	}
	if !fspath.SameEntryAcrossRestart(expected, identity) {
		return ErrPostcondition
	}
	parent, err := openParent(destination, makeParent, 0o755)
	if err != nil {
		return err
	}
	defer parent.close()
	if err := renameNoReplace(unix.AT_FDCWD, source, parent.fd, parent.name); err != nil {
		parent.removeMade()
		return err
	}
	return syncParentFD(parent.fd)
}
