package lineage

import (
	"errors"
	"io/fs"
)

// DescentHidden reports whether the host keeps a live process's descriptors
// from this user, so no walk can say which launch it descends from. A process
// of this user that shut itself off is hidden like one of another user.
func DescentHidden(pid int) bool { return errors.Is(openDescriptors(pid), fs.ErrPermission) }
