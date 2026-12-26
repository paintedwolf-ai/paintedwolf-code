package fseffect

// FinderFile is what Finder leaves in a folder it has shown.
const FinderFile = ".DS_Store"

func FinderMetadata(name string, regular bool) bool {
	return regular && name == FinderFile
}
