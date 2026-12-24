package linuxsandbox

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/pathglob"
)

// NamedFloor protects every entry named Name below the directory Below, at any
// depth: a loader file such as AGENTS.md.
type NamedFloor struct {
	Below string `json:"below"`
	Name  string `json:"name"`
}

// RuledFiles protects the files below a directory that a rule's pattern names.
type RuledFiles struct {
	Below string `json:"below"`
	// Glob is relative to Below, as pathglob.Match reads it.
	Glob   string   `json:"glob"`
	Except []string `json:"except,omitempty"`
	// Reviewed files open through an exact write grant.
	Reviewed bool `json:"reviewed,omitempty"`
}

// relative returns path below the rule's directory, or empty when the rule
// does not reach it.
func (r RuledFiles) relative(path string) string {
	rel, ok := strings.CutPrefix(path, strings.TrimSuffix(r.Below, "/")+"/")
	if !ok {
		return ""
	}
	for _, except := range r.Except {
		if atOrUnderFold(path, except) {
			return ""
		}
	}
	return rel
}

// creationFloors decides the name-creating calls the supervisor performs. A
// mount protects only an entry that exists at launch, and Landlock cannot
// refuse one name below a granted directory, so a protected location that does
// not exist yet is held here by name. Names and paths fold case, as the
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
	// ruled are files a rule holds by pattern, existing or not.
	ruled []RuledFiles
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
		names:      fs.ReadOnlyNames, ruled: fs.RuledFiles, sensitive: map[string]bool{},
		pinned: fs.PinnedAncestors,
	}
	f.protected = append(append(f.protected, fs.ReadOnly...), fs.Hidden...)
	f.grants = append(append(append(f.grants, fs.Restored...), fs.WriteFiles...), fs.WriteRoots...)
	for _, p := range f.protected {
		for _, component := range strings.Split(filepath.Clean(p), "/") {
			if component != "" {
				f.sensitive[strings.ToLower(component)] = true
			}
		}
	}
	for _, path := range append(append([]string(nil), f.pinned...), f.exactControlPlaneWrites...) {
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
	if f.sensitive[strings.ToLower(base)] {
		return true
	}
	for _, r := range f.ruled {
		// The last segment of a pattern reads the entry itself, and the others
		// name the folders on the way.
		for _, segment := range strings.Split(r.Glob, "/") {
			if segment == "**" && !strings.HasSuffix(r.Glob, "**") {
				continue
			}
			if segment == "**" || pathglob.Match(segment, base) {
				return true
			}
		}
	}
	return false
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
	for _, n := range f.names {
		if path != n.Below && atOrUnderFold(path, n.Below) && strings.EqualFold(filepath.Base(path), n.Name) && !f.exactGrant(path) {
			return true
		}
	}
	if f.ruledFile(path) {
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

// ruledFile reports whether a rule holds path and no exact grant opens it.
func (f creationFloors) ruledFile(path string) bool {
	for _, r := range f.ruled {
		if rel := r.relative(path); rel != "" && pathglob.Match(r.Glob, rel) && (!r.Reviewed || !f.exactGrant(path)) {
			return true
		}
	}
	return false
}

// ruledDifferently returns the rules that may answer differently for a file
// below from once it lies at the same place below to.
func (f creationFloors) ruledDifferently(from, to string) []RuledFiles {
	var out []RuledFiles
	for _, r := range f.ruled {
		old, moved := r.relative(from), r.relative(to)
		same := old != "" && moved != "" && slices.Equal(pathglob.Under(r.Glob, old), pathglob.Under(r.Glob, moved)) &&
			!slices.ContainsFunc(r.Except, func(except string) bool { return atOrUnderFold(except, from) || atOrUnderFold(except, to) }) &&
			(!r.Reviewed || !slices.ContainsFunc(f.grants, func(grant string) bool { return atOrUnderFold(grant, from) || atOrUnderFold(grant, to) }))
		if !same && (old != "" || moved != "") {
			out = append(out, r)
		}
	}
	return out
}

// leadsToRuled reports a folder that a rule's pattern spells out on the way to
// its files. A symlink there would answer for them with other files.
func (f creationFloors) leadsToRuled(path string) bool {
	return slices.ContainsFunc(f.ruled, func(r RuledFiles) bool {
		rel := r.relative(path)
		return rel != "" && slices.ContainsFunc(pathglob.Folders(r.Glob), func(folder string) bool { return pathglob.Match(folder, rel) })
	})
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

// atOrUnderFold reports whether path is root or below it, comparing each
// component without case.
func atOrUnderFold(path, root string) bool {
	path, root = filepath.Clean(path), filepath.Clean(root)
	if len(path) < len(root) || !strings.EqualFold(path[:len(root)], root) {
		return false
	}
	return len(path) == len(root) || root == "/" || path[len(root)] == '/'
}
