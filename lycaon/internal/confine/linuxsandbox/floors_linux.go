//go:build linux

package linuxsandbox

import "slices"

// crossesNamedFloor reports whether moving oldPath to newPath crosses the
// boundary of any NamedFloor.
func (f creationFloors) crossesNamedFloor(oldPath, newPath string) bool {
	for _, n := range f.names {
		if atOrUnderFold(oldPath, n.Below) != atOrUnderFold(newPath, n.Below) {
			return true
		}
	}
	return false
}

// isNamedFloorBase reports whether name matches any NamedFloor basename.
func (f creationFloors) isNamedFloorBase(name string) bool {
	name = foldName(name)
	return slices.ContainsFunc(f.names, func(n NamedFloor) bool { return n.Name == name })
}

// refusesCall reports whether the floors hold path against a call that makes
// or removes one name.
func (f creationFloors) refusesCall(op, path string) bool {
	switch op {
	case callUnlink:
		return f.pinnedAncestorForMove(path, false) != "" || f.refuses(renameSource, path)
	case callMkdir:
		return f.refuses(createDirectory, path)
	case callSymlink:
		return f.refuses(placeEntry, path)
	default:
		return f.refuses(createEntry, path)
	}
}
