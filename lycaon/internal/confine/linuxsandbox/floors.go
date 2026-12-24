package linuxsandbox

import (
	"path/filepath"
	"slices"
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

// creationFloors decides the name-creating calls the supervisor performs. A
// mount protects only an entry that exists at launch, and Landlock cannot
// refuse one name below a granted directory, so a protected location that does
// not exist yet is held here by name. Paths are compared as a directory that
// folds names would look them up, whether or not the one at hand does.
type creationFloors struct {
	writeRoots []string
	writeFiles []string
	// protected are write- and read-floor locations, existing or not, by
	// their folded path.
	protected map[string]bool
	// above are the folded names whose entry leads to a protected location.
	above  map[string]bool
	pinned []string
	// names are basenames protected at any depth below a directory.
	names []NamedFloor
	// grants are approved writes beneath a protected location, folded.
	grants []string
	// unreadable are the read-floor locations decided when something is opened,
	// folded.
	unreadable []string
}

func newCreationFloors(fs Filesystem) creationFloors {
	f := creationFloors{
		writeRoots: append(append([]string(nil), fs.WriteRoots...), fs.Restored...),
		writeFiles: fs.WriteFiles, pinned: fs.PinnedAncestors,
		protected: map[string]bool{}, above: map[string]bool{},
	}
	for _, p := range slices.Concat(fs.ReadOnly, fs.Hidden, fs.HeldNames) {
		p = foldPath(p)
		f.protected[p] = true
		for ; p != "/"; p = filepath.Dir(p) {
			f.above[p] = true
		}
	}
	for _, p := range fs.HeldFolders {
		f.above[foldPath(p)] = true
	}
	for _, n := range fs.ReadOnlyNames {
		f.names = append(f.names, NamedFloor{Below: foldPath(n.Below), Name: foldName(n.Name)})
	}
	for _, g := range slices.Concat(fs.Restored, fs.WriteFiles, fs.WriteRoots) {
		f.grants = append(f.grants, foldPath(g))
	}
	for _, p := range fs.readsDecidedAtOpen() {
		f.unreadable = append(f.unreadable, foldPath(p))
	}
	return f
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
		if foldPath(path) == foldPath(pin) {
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
	path = foldPath(strings.TrimSuffix(path, " (deleted)"))
	for p := path; ; p = filepath.Dir(p) {
		if f.protected[p] && !f.granted(path, p) && (kind != createDirectory || !f.leadsToGrant(path, p)) {
			return true
		}
		if p == "/" {
			break
		}
	}
	for _, n := range f.names {
		if filepath.Base(path) == n.Name && path != n.Below && atOrUnder(path, n.Below) && !slices.Contains(f.grants, path) {
			return true
		}
	}
	// Above a protected location the entry would place whatever it holds or
	// leads to there, unreviewed.
	return kind == placeEntry && f.above[path]
}

// granted reports an approved write at or above path inside protected p.
func (f creationFloors) granted(path, p string) bool {
	return slices.ContainsFunc(f.grants, func(g string) bool { return atOrUnder(g, p) && atOrUnder(path, g) })
}

// leadsToGrant reports a directory on the way to a grant inside protected p.
// Everything else created in it stays held.
func (f creationFloors) leadsToGrant(path, p string) bool {
	return slices.ContainsFunc(f.grants, func(g string) bool { return atOrUnder(g, p) && atOrUnder(g, path) })
}

// exactGrant reports a grant of this very path.
func (f creationFloors) exactGrant(path string) bool {
	return slices.Contains(f.grants, foldPath(path))
}

// atOrUnder reports whether a folded path is root or below it.
func atOrUnder(path, root string) bool {
	return path == root || root == "/" || strings.HasPrefix(path, root+"/")
}

// atOrUnderFold is atOrUnder for paths as they are spelled.
func atOrUnderFold(path, root string) bool { return atOrUnder(foldPath(path), foldPath(root)) }

// foldPath folds every component of an absolute path.
func foldPath(path string) string {
	parts := strings.Split(filepath.Clean(path), "/")
	for i, part := range parts {
		if folded := foldName(part); folded != "" {
			parts[i] = folded
		}
	}
	return strings.Join(parts, "/")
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

// readsDecidedAtOpen lists the hidden locations a write root's read grant
// covers. A mask holds the object that was there at launch, but the floor holds
// the name, whatever another program puts there while this one runs.
func (fs Filesystem) readsDecidedAtOpen() []string {
	var out []string
	for _, hidden := range fs.Hidden {
		if slices.ContainsFunc(fs.WriteRoots, func(root string) bool { return atOrUnderFold(hidden, root) }) {
			out = append(out, hidden)
		}
	}
	return out
}

// refusesRead reports whether the floors hold the content at path.
func (f creationFloors) refusesRead(path string) bool {
	path = filepath.Clean(strings.TrimSuffix(path, " (deleted)"))
	return slices.ContainsFunc(f.unreadable, func(p string) bool { return atOrUnderFold(path, p) && !f.granted(path, p) })
}
