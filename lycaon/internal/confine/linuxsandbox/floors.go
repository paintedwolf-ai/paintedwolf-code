package linuxsandbox

import (
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/lycaon/lycaon/internal/fsname"
)

// NamedFloor protects every entry named Name below the directory Below, at any
// depth: a loader file such as AGENTS.md.
type NamedFloor struct {
	Below string `json:"below"`
	Name  string `json:"name"`
}

// creationFloors decides the name-creating, writing and attribute-changing
// calls the supervisor performs. A mount protects only an entry that exists at
// launch, and Landlock cannot refuse one name below a granted directory, so a
// protected location that does not exist yet, and a name protected at any
// depth, is held here. Names and paths fold case, as the
// loaders do, so a case-insensitive directory cannot alias one.
type creationFloors struct {
	writeRoots []string
	writeFiles []string
	// protected are write- and read-floor locations, existing or not.
	protected               []string
	pinned                  []string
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
		names:      fs.ReadOnlyNames, sensitive: map[string]bool{},
		pinned: fs.PinnedAncestors,
	}
	f.protected = append(append(f.protected, fs.ReadOnly...), fs.Hidden...)
	f.grants = append(append(append(f.grants, fs.Restored...), fs.WriteFiles...), fs.WriteRoots...)
	for _, p := range f.protected {
		for _, component := range strings.Split(filepath.Clean(p), "/") {
			if component != "" {
				f.sensitive[foldName(component)] = true
			}
		}
	}
	for _, path := range append(append([]string(nil), f.pinned...), f.exactControlPlaneWrites...) {
		f.sensitive[foldName(filepath.Base(path))] = true
	}
	for _, n := range f.names {
		f.sensitive[foldName(n.Name)] = true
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
	return f.sensitive[foldName(base)]
}

// creation is one name a call would create, link, or move.
type creation int

const (
	// createEntry makes a new entry: a file, directory, node, symlink, or link.
	createEntry creation = iota
	// createDirectory makes a new directory, which may lead toward a grant.
	createDirectory
	// renameSource moves an existing entry away from its path.
	renameSource
	// renameTarget moves an entry, with everything beneath it, to its path.
	renameTarget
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
	if kind == renameSource || kind == renameTarget {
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
	if f.heldByName(path) {
		return true
	}
	if kind != renameTarget {
		return false
	}
	// A directory moved onto an ancestor of a protected location would place
	// whatever it holds there, unreviewed.
	for _, p := range f.protected {
		if atOrUnderFold(p, path) {
			return true
		}
	}
	return false
}

// heldByName reports a file whose name is protected where it stands, unless a
// grant names that exact file.
func (f creationFloors) heldByName(path string) bool {
	for _, n := range f.names {
		if path != n.Below && atOrUnderFold(path, n.Below) && foldName(filepath.Base(path)) == foldName(n.Name) {
			return !f.exactGrant(path)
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

// foldName spells a name the way a filesystem that folds names would look it
// up: without case, respellings, or characters the comparison ignores.
func foldName(name string) string {
	name = fsname.CanonicalBasename(name)
	if strings.IndexFunc(name, func(r rune) bool { return r >= utf8.RuneSelf }) < 0 {
		return strings.ToLower(name)
	}
	kept := strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) {
			return -1
		}
		return r
	}, norm.NFD.String(name))
	return norm.NFD.String(cases.Fold().String(kept))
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
