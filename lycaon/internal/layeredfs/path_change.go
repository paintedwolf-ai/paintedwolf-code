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
	Added        bool
}

func ObservedKind(kind, base EntryKind, deleted bool) EntryKind {
	if deleted && (kind == EntryAbsent || kind == "") {
		return base
	}
	return kind
}

func KindFromMode(mode fs.FileMode) EntryKind {
	switch mode.Type() {
	case 0:
		return EntryRegular
	case fs.ModeDir:
		return EntryDirectory
	case fs.ModeNamedPipe:
		return EntryFIFO
	case fs.ModeSocket:
		return EntrySocket
	case fs.ModeSymlink:
		return EntrySymlink
	default:
		return ""
	}
}

// ReplacesDirectory reports a change between a directory and another
// existing kind. Creation and deletion have their own journal entries.
func ReplacesDirectory(before, after EntryKind) bool {
	return before != EntryAbsent && after != EntryAbsent && (before == EntryDirectory) != (after == EntryDirectory)
}
