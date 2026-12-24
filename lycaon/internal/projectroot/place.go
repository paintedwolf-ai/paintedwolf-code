package projectroot

// Place is where a file lies in one attached folder. A file in none has an
// empty Root, and Rel holds its session address or its absolute path.
type Place struct {
	Root RootRef
	// Rel is the slash path in the folder, and Abs the slash path of the file
	// in the folder itself, after links.
	Rel, Abs string
	// FoldsCase says that names differing only in case are one file there.
	FoldsCase bool
}
