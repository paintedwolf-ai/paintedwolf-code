package layeredfs

import "io/fs"

// PathChange is the part of a tree comparison needed to describe a change.
// Kind identifies the former entry for a deletion. PreviousPath is present
// only when the journal recorded a rename.
type PathChange struct {
	Path         QualifiedPath
	PreviousPath *QualifiedPath
	Kind         EntryKind
	Deleted      bool
}

func ObservedKind(kind, base EntryKind, deleted bool) EntryKind {
	if deleted && (kind == EntryAbsent || kind == "") {
		return base
	}
	return kind
}

func KindFromMode(mode fs.FileMode) EntryKind {
	switch {
	case mode.IsRegular():
		return EntryRegular
	case mode.IsDir():
		return EntryDirectory
	case mode&fs.ModeSymlink != 0:
		return EntrySymlink
	default:
		return ""
	}
}
