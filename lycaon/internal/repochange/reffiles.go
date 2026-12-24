package repochange

import (
	"io/fs"
	"os"
)

// refFiles is what is known about one set of Git files: the shared ones of a
// repository or the own ones of a checkout.
type refFiles struct {
	surfaces refSurfaces
	readFile func(string) ([]byte, error)
	readDir  func(string) ([]os.DirEntry, error)
	states   map[string]refFileState
	// unread holds the paths whose last read failed and proved nothing, with
	// true for a folder that could not be listed. The state from before stays.
	unread map[string]bool
}

func (r *repositoryWatches) files(surfaces refSurfaces) refFiles {
	return refFiles{
		surfaces: surfaces, readFile: r.readFile, readDir: r.readDir,
		states: map[string]refFileState{}, unread: map[string]bool{},
	}
}

// changed reads one file and returns what its difference from the last known
// state means, or zero.
func (f *refFiles) changed(path string) Kind {
	kind := f.surfaces.decides(path)
	if kind == 0 {
		return 0
	}
	current, err := f.surfaces.read(path, f.readFile)
	if err != nil {
		f.unread[path] = false
		return 0
	}
	if !f.unread[path] {
		delete(f.unread, path)
	}
	previous := f.states[path]
	if current == (refFileState{}) {
		delete(f.states, path)
	} else {
		f.states[path] = current
	}
	switch {
	case previous == current:
		return 0
	case previous.own != current.own:
		return kind
	}
	return RefsChanged
}

func (f *refFiles) list(folder string) []fs.DirEntry {
	entries, err := f.readDir(folder)
	if err != nil && !absent(err) {
		f.unread[folder] = true
	}
	return entries
}

// known returns the files at and below path that were read or could not be
// read. The caller lists the folders there again, so their failures are dropped.
func (f *refFiles) known(path string) map[string]struct{} {
	files := map[string]struct{}{}
	for file := range f.states {
		if pathWithin(path, file) {
			files[file] = struct{}{}
		}
	}
	for file, folder := range f.unread {
		if !pathWithin(path, file) {
			continue
		}
		if folder {
			delete(f.unread, file)
		}
		files[file] = struct{}{}
	}
	return files
}
