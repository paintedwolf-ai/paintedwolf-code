package linuxsandbox

import (
	"path/filepath"
	"regexp"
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
	// unreadable are the read-floor locations decided when something is opened.
	unreadable []string
	hidden     hiddenNames
}

func newCreationFloors(fs Filesystem) creationFloors {
	f := creationFloors{
		writeRoots: append(append([]string(nil), fs.WriteRoots...), fs.Restored...),
		writeFiles: fs.WriteFiles,
		names:      fs.ReadOnlyNames, sensitive: map[string]bool{},
		pinned: fs.PinnedAncestors, unreadable: fs.unmaskedReads(), hidden: compileHiddenNames(fs.HiddenNames),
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

// mayRefuse reports whether a change to the entry base of the directory dir
// could be refused: the entry would be a protected location or carry a
// protected name, both of which end in a sensitive name, or dir is at or below
// a protected location. A mount covers such a dir only if it existed at launch;
// one that another process has created since is held here. Any other entry is
// changed as the caller asked.
func (f creationFloors) mayRefuse(dir, base string) bool {
	dir = strings.TrimSuffix(dir, " (deleted)")
	if f.sensitive[strings.ToLower(base)] || f.hidden.hold(filepath.Join(dir, base)) {
		return true
	}
	return slices.ContainsFunc(f.protected, func(p string) bool { return atOrUnderFold(dir, p) })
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

// unmaskedReads lists the hidden locations a write root's read grant
// covers. A mask holds the object that was there at launch, but the floor holds
// the name, whatever another program puts there while this one runs.
func (fs Filesystem) unmaskedReads() []string {
	var out []string
	for _, hidden := range fs.Hidden {
		if slices.ContainsFunc(fs.WriteRoots, func(root string) bool { return atOrUnderFold(hidden, root) }) {
			out = append(out, hidden)
		}
	}
	return out
}

// hiddenNames is a compiled HiddenNames.
type hiddenNames struct {
	below, open []string
	patterns    []*regexp.Regexp
}

// compileHiddenNames holds every file below the folders for a pattern it
// cannot compile.
func compileHiddenNames(names HiddenNames) hiddenNames {
	out := hiddenNames{below: names.Below, open: names.Open}
	for _, pattern := range names.Patterns {
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			compiled = regexp.MustCompile("")
		}
		out.patterns = append(out.patterns, compiled)
	}
	return out
}

// hold reports whether a regular file at path is hidden by its name.
func (h hiddenNames) hold(path string) bool {
	within := func(root string) bool { return atOrUnderFold(path, root) }
	return len(h.patterns) > 0 && slices.ContainsFunc(h.below, within) && !slices.ContainsFunc(h.open, within) &&
		slices.ContainsFunc(h.patterns, func(p *regexp.Regexp) bool { return p.MatchString(path) })
}

// refusesRead reports whether the floors hold the content at path.
func (f creationFloors) refusesRead(path string, regular bool) bool {
	path = filepath.Clean(strings.TrimSuffix(path, " (deleted)"))
	if regular && f.hidden.hold(path) {
		return true
	}
	return slices.ContainsFunc(f.unreadable, func(p string) bool { return atOrUnderFold(path, p) && !f.granted(path, p) })
}
