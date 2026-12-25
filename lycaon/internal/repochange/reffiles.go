package repochange

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"syscall"
)

// refFiles is what is known about one set of Git files: the shared ones of a
// repository or the own ones of a checkout.
type refFiles struct {
	surfaces refSurfaces
	openFile func(string) (*os.File, error)
	readDir  func(string) ([]os.DirEntry, error)
	states   map[string]refFileState
	// unread holds the files whose last read failed and proved nothing. The
	// state from before stays.
	unread map[string]struct{}
	// listed holds the folders whose entries are known, unlisted those whose
	// entries are not. Only a listing moves a folder from one to the other.
	listed, unlisted map[string]struct{}
}

func (r *repositoryWatches) files(surfaces refSurfaces) refFiles {
	return refFiles{
		surfaces: surfaces, openFile: r.openFile, readDir: r.readDir,
		states: map[string]refFileState{}, unread: map[string]struct{}{},
		listed: map[string]struct{}{}, unlisted: map[string]struct{}{},
	}
}

func (f *refFiles) isUnlisted(folder string) bool {
	_, unlisted := f.unlisted[folder]
	return unlisted
}

func (f *refFiles) complete() bool { return len(f.unread) == 0 && len(f.unlisted) == 0 }

// changed reads one file and returns what its difference from the last known
// state means, or zero. It leaves path unlisted when the answer shows that the
// files below are not known, so the caller compares them next.
func (f *refFiles) changed(path string) Kind {
	kind := f.surfaces.decides(path)
	if kind == 0 {
		return 0
	}
	current, err := f.surfaces.read(path, f.openFile)
	if err != nil && !absent(err) {
		f.unread[path] = struct{}{}
		return 0
	}
	_, wasUnread := f.unread[path]
	delete(f.unread, path)
	if f.surfaces.mayHoldFiles(path) {
		// A folder came, or the one that was listed is gone with its files.
		if _, listed := f.listed[path]; listed != errors.Is(err, syscall.EISDIR) {
			delete(f.listed, path)
			f.unlisted[path] = struct{}{}
		}
	}
	previous, hadState := f.states[path]
	if current == (refFileState{}) {
		delete(f.states, path)
	} else {
		f.states[path] = current
	}
	switch {
	case wasUnread && !hadState:
		return kind
	case previous == current:
		return 0
	case previous.own != current.own:
		return kind
	}
	return RefsChanged
}

// list returns the entries of a folder, or false if a file may be in its place.
func (f *refFiles) list(folder string) (entries []fs.DirEntry, isFolder bool) {
	entries, err := f.readDir(folder)
	delete(f.listed, folder)
	delete(f.unlisted, folder)
	switch {
	case err == nil:
		f.listed[folder] = struct{}{}
	case !absent(err):
		f.unlisted[folder] = struct{}{}
	}
	return entries, !errors.Is(err, syscall.ENOTDIR)
}

// known returns the files at and below path that were read or could not be
// read, and forgets the folders there: the caller lists them again.
func (f *refFiles) known(path string) map[string]struct{} {
	files := map[string]struct{}{}
	for file := range f.states {
		if pathWithin(path, file) {
			files[file] = struct{}{}
		}
	}
	for file := range f.unread {
		if pathWithin(path, file) {
			files[file] = struct{}{}
		}
	}
	below := func(folder string, _ struct{}) bool { return pathWithin(path, folder) }
	maps.DeleteFunc(f.listed, below)
	maps.DeleteFunc(f.unlisted, below)
	return files
}
