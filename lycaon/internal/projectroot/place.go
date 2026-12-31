package projectroot

import (
	"iter"
	"slices"
)

// Place is where a file lies in one attached folder. A file in none has an
// empty Root, and Rel holds its session address or its absolute path.
type Place struct {
	Root RootRef
	// Rel is the slash path in the folder, and Abs the slash path of the file
	// in the folder itself, after links.
	Rel, Abs string
	// Folder says that a folder lies there now.
	Folder bool
	// FoldsCase says that names differing only in case are one file there.
	FoldsCase bool
	// Link is the physical path of a link whose own name this place is. It is
	// empty for the file itself.
	Link string
}

// FilePlaces are the places of one file an action names.
type FilePlaces struct {
	Own []Place
	// Within yields the places of each file inside a folder the action moves,
	// removes or copies as a whole. It yields none for a folder it cannot read
	// through.
	Within iter.Seq[[]Place]
}

// Find returns the first file, of the named one and those inside it, that
// covers accepts. A folder that cannot be read through counts as covered.
func (f FilePlaces) Find(covers func(Place) bool) ([]Place, bool) {
	return f.FindFile(func(aliases []Place) bool { return slices.ContainsFunc(aliases, covers) })
}

// FindFile tests each entry together with all its names. Unread contents
// always count as covered, even when a named entry is exempt.
func (f FilePlaces) FindFile(covers func([]Place) bool) ([]Place, bool) {
	if covers(f.Own) {
		return f.Own, true
	}
	if f.Within != nil {
		for places := range f.Within {
			if len(places) == 0 {
				return f.Own, true
			}
			if covers(places) {
				return places, true
			}
		}
	}
	return nil, false
}
