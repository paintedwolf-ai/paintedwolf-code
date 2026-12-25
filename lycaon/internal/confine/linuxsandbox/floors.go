package linuxsandbox

import (
	"path/filepath"
	"slices"
	"strings"
)

// NamedFloor protects every entry named Name below the directory Below, at any
// depth: a loader file such as AGENTS.md.
type NamedFloor struct {
	Below string `json:"below"`
	Name  string `json:"name"`
}

// creationFloors decides the name-creating calls the supervisor performs. A
// mount protects only an entry that exists at launch, and Landlock cannot
// refuse one name below a granted directory, so a protected location that does
// not exist yet is held here by name. Names and paths fold case, as the
// loaders do, so a case-insensitive directory cannot alias one.
type creationFloors struct {
	writeRoots []string
	writeFiles []string
	hidden     []string
	restored   []string
	// protected are write- and read-floor locations, existing or not.
	protected               []string
	pinned                  []string
	folders                 []string
	exactControlPlaneWrites []string
	// names are basenames protected at any depth below a directory.
	names []NamedFloor
	// grants are approved writes beneath a protected location.
	grants []string
	// sensitive holds, folded, every component name of a protected location
	// and every protected basename.
	sensitive map[string]bool
}

func newCreationFloors(fs Filesystem) creationFloors {
	f := creationFloors{
		writeRoots: append(append([]string(nil), fs.WriteRoots...), fs.Restored...),
		writeFiles: fs.WriteFiles,
		hidden:     fs.Hidden,
		restored:   fs.Restored,
		names:      fs.ReadOnlyNames, sensitive: map[string]bool{},
		pinned: fs.PinnedAncestors, folders: fs.HeldFolders,
	}
	f.protected = append(append(append(f.protected, fs.ReadOnly...), fs.Hidden...), fs.HeldNames...)
	f.grants = append(append(append(f.grants, fs.Restored...), fs.WriteFiles...), fs.WriteRoots...)
	for _, p := range f.protected {
		for _, component := range strings.Split(filepath.Clean(p), "/") {
			if component != "" {
				f.sensitive[strings.ToLower(component)] = true
			}
		}
	}
	for _, path := range slices.Concat(f.pinned, f.folders, f.exactControlPlaneWrites) {
		f.sensitive[strings.ToLower(filepath.Base(path))] = true
	}
	for _, n := range f.names {
		f.sensitive[strings.ToLower(n.Name)] = true
	}
	return f
}

// mayRefuseCreate reports whether creating an entry named base could be
// refused. An entry is refused only where it would be a protected location, a
// protected name, or below a protected location. The first two end in a
// sensitive name. The last needs that location to exist as a directory: one
// that existed at launch is covered by a read-only or empty mount, which the
// kernel refuses to create in except where a grant restores a subtree, which
// the floors admit too; and one that did not can come to exist only by
// creating, linking or moving an entry with its name, which the floors decide.
// So any other name is created as the caller asked.
func (f creationFloors) mayRefuseCreate(base string) bool {
	return f.sensitive[strings.ToLower(base)]
}

// creation is one name a call would create, link, or move.
type creation int

const (
	// createEntry makes a new entry that holds nothing yet: a file or node.
	createEntry creation = iota
	// createDirectory makes a new directory, which may lead toward a grant.
	createDirectory
	// renameSource moves an existing entry away from its path.
	renameSource
	// placeEntry gives its path to what already lies elsewhere: a moved entry
	// with everything beneath it, a symlink with everything it leads to, or
	// another name for either.
	placeEntry
)

// pinnedAncestorForMove identifies an ancestor entry a move or unlink would
// replace, or the pin carried by a destination directory that would be replaced.
func (f creationFloors) pinnedAncestorForMove(path string, destination bool) string {
	path = filepath.Clean(strings.TrimSuffix(path, " (deleted)"))
	for _, pin := range f.pinned {
		if strings.EqualFold(path, pin) {
			return pin
		}
	}
	if destination {
		for _, pin := range f.pinned {
			if atOrUnderFold(pin, path) {
				return pin
			}
		}
	}
	return ""
}

// refuses reports whether the floors hold path against the creation.
func (f creationFloors) refuses(kind creation, path string) bool {
	path = filepath.Clean(strings.TrimSuffix(path, " (deleted)"))
	if kind == renameSource || kind == placeEntry {
		for _, exact := range f.exactControlPlaneWrites {
			if strings.EqualFold(path, exact) {
				return true
			}
		}
	}
	for _, p := range f.protected {
		if !atOrUnderFold(path, p) {
			continue
		}
		if f.granted(path, p) || (kind == createDirectory && f.leadsToGrant(path, p)) {
			continue
		}
		return true
	}
	for _, n := range f.names {
		if path != n.Below && atOrUnderFold(path, n.Below) && strings.EqualFold(filepath.Base(path), n.Name) && !f.exactGrant(path) {
			return true
		}
	}
	if kind != placeEntry && kind != renameSource {
		return false
	}
	// At an ancestor of a protected location the entry would place whatever it
	// holds or leads to there, or move the protected location away, unreviewed.
	for _, folder := range f.folders {
		if strings.EqualFold(path, folder) {
			return true
		}
	}
	if kind != placeEntry {
		return false
	}
	for _, p := range f.protected {
		if atOrUnderFold(p, path) {
			return true
		}
	}
	return false
}

// granted reports an approved write at or above path inside protected p.
func (f creationFloors) granted(path, p string) bool {
	for _, g := range f.grants {
		if atOrUnderFold(g, p) && atOrUnderFold(path, g) {
			return true
		}
	}
	return false
}

// leadsToGrant reports a directory on the way to a grant inside protected p.
// Everything else created in it stays held.
func (f creationFloors) leadsToGrant(path, p string) bool {
	for _, g := range f.grants {
		if atOrUnderFold(g, p) && atOrUnderFold(g, path) {
			return true
		}
	}
	return false
}

func (f creationFloors) exactGrant(path string) bool {
	for _, g := range f.grants {
		if strings.EqualFold(filepath.Clean(g), path) {
			return true
		}
	}
	return false
}

// hidesReadPath reports whether path lies inside a read-denied location without
// a more specific restoration or write root beneath that location.
func (fs Filesystem) hidesReadPath(path string) bool {
	return hidesReadPath(path, fs.Hidden, fs.Restored, fs.WriteRoots)
}

func (f creationFloors) hidesReadPath(path string) bool {
	return hidesReadPath(path, f.hidden, f.restored, f.writeRoots)
}

func hidesReadPath(path string, hidden, restored, writeRoots []string) bool {
	path = filepath.Clean(strings.TrimSuffix(path, " (deleted)"))
	if !filepath.IsAbs(path) {
		return false
	}
	for _, h := range hidden {
		hc := filepath.Clean(h)
		if !atOrUnderFold(path, hc) {
			continue
		}
		allowed := false
		for _, r := range restored {
			rc := filepath.Clean(r)
			if atOrUnderFold(rc, hc) && atOrUnderFold(path, rc) {
				allowed = true
				break
			}
		}
		if !allowed {
			for _, w := range writeRoots {
				wc := filepath.Clean(w)
				if len(wc) > len(hc) && atOrUnderFold(wc, hc) && atOrUnderFold(path, wc) {
					allowed = true
					break
				}
			}
		}
		if !allowed {
			return true
		}
	}
	return false
}

// atOrUnderFold reports whether path is root or below it, comparing each
// component without case.
func atOrUnderFold(path, root string) bool {
	path, root = filepath.Clean(path), filepath.Clean(root)
	if len(path) < len(root) || !strings.EqualFold(path[:len(root)], root) {
		return false
	}
	return len(path) == len(root) || root == "/" || path[len(root)] == '/'
}
