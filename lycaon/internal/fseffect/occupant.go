package fseffect

import (
	"errors"
	"os"
)

// Occupant is what a name held when it was last looked at. The zero value is a
// free name.
type Occupant struct {
	Exists bool
	// Type is the entry's file type; a regular file has none.
	Type os.FileMode
	// SHA256 is the digest of a regular file's content or of a link's text.
	SHA256 string
	// stamp identifies an entry whose content cannot be read.
	stamp string
}

var (
	// errStagedGone ends a publication whose staged entry another save replaced.
	errStagedGone = errors.New("the prepared file was replaced before it was published")
	// errKeptAside reports an entry that stays at the staged name because the
	// host could neither return it nor tell that it is only a copy of its own.
	errKeptAside = errors.New("another program saved the file while it was being replaced, and both versions were kept")
)
