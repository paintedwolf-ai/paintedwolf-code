// Package sensitivepath loads filesystem locations that require review.
package sensitivepath

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/securityoverlay"
)

// Mode identifies the action direction matched by a location.
type Mode string

const (
	// ModeRead matches read actions only.
	ModeRead Mode = "read"
	// ModeWrite matches write actions only.
	ModeWrite Mode = "write"
	// ModeAny matches both, for locations dangerous in either direction.
	ModeAny Mode = "any"
)

func (m Mode) valid() bool {
	switch m {
	case ModeRead, ModeWrite, ModeAny:
		return true
	}
	return false
}

// covers reports whether an entry declared for m applies to an action in actual.
func (m Mode) covers(actual Mode) bool { return m == ModeAny || m == actual }

// Location is one catalog entry. Paths are prefixes; names are basename globs.
type Location struct {
	ID    string   `yaml:"id"`
	Title string   `yaml:"title"`
	Mode  Mode     `yaml:"mode"`
	Paths []string `yaml:"paths"`
	Names []string `yaml:"names"`
	// GitHooks covers the folders from which Git runs hooks, whatever their name.
	GitHooks bool `yaml:"git_hooks"`
	// Protected entries ask even inside attached roots.
	Protected bool `yaml:"protected"`
	// UnlessPublic lets a named file pass that holds only certificates and
	// public keys.
	UnlessPublic bool `yaml:"unless_public"`
	// ExistingFallback applies to existing paths after specific path and name rules.
	ExistingFallback bool `yaml:"existing_fallback"`
	// ClosedToPrograms keeps the contents of the paths from sandboxed programs
	// while the approval gate would ask about reading them.
	ClosedToPrograms bool `yaml:"closed_to_programs"`
}

// catalogVersion rejects overlays with unknown shapes.
const catalogVersion = 1

type catalogFile struct {
	Version   int        `yaml:"version"`
	Locations []Location `yaml:"locations"`
}

// Match is a catalog hit.
type Match struct {
	ID    string
	Title string
	// Pattern is the matching path prefix or basename glob.
	Pattern string
	// Protected carries the entry's ask-inside-roots flag.
	Protected bool
	// Below reports that the place lies below the path, which is no such place.
	Below    bool
	fallback bool
	// readName is a name that asks before a read. With unlessPublic it asks
	// only for a file that holds more than public parts.
	readName, unlessPublic bool
}

// SaysNothingOf reports that only the name made the match and that what is at
// the absolute path is not such a file: a folder is judged by what is in it,
// and certificates and public keys are no secret.
func (m Match) SaysNothingOf(path string) bool {
	return m.readName && (isFolder(path) || m.unlessPublic && holdsOnlyPublicParts(path))
}

func isFolder(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// Catalog is the merged, home-expanded location set.
type Catalog struct {
	prefixes []prefixEntry
	names    []nameEntry
	gitHooks []Location
}

type prefixEntry struct {
	loc    Location
	prefix string
}

type nameEntry struct {
	loc  Location
	glob string
}

// Layer is a bundled catalog or host directory.
type Layer struct {
	bundled config.Rel
	dir     string
}

// Bundled is the stock catalog compiled into the binary.
func Bundled() Layer { return Layer{bundled: config.AskTriggerPathsDir} }

// Dir is a user or project overlay. Missing directories are empty layers.
func Dir(path string) Layer { return Layer{dir: strings.TrimSpace(path)} }

// Load merges layers and expands home-relative paths. An overlay adds
// locations under new IDs only: one that reuses a bundled or earlier ID is
// refused with a securityoverlay.CollisionError, so no overlay can replace a
// bundled location with fewer paths, a narrower mode or no protection.
func Load(layers ...Layer) (*Catalog, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("sensitivepath: home directory: %w", err)
	}
	var bundled []Location
	var overlays [][]Location
	for _, layer := range layers {
		locs, err := layer.read()
		if err != nil {
			return nil, err
		}
		if layer.bundled != "" {
			bundled = append(bundled, locs...)
		} else {
			overlays = append(overlays, locs)
		}
	}
	merged, err := securityoverlay.AddNew(config.AskTriggerPathsDir.String(), func(loc Location) string { return loc.ID }, bundled, overlays...)
	if err != nil {
		return nil, fmt.Errorf("sensitivepath: %w", err)
	}

	cat := &Catalog{}
	personal := fspath.PersonalFolders(home)
	for _, loc := range merged {
		if loc.GitHooks {
			cat.gitHooks = append(cat.gitHooks, loc)
		}
		for _, raw := range loc.Paths {
			if expanded := expand(raw, home); expanded != "" {
				cat.prefixes = append(cat.prefixes, prefixEntry{loc: loc, prefix: expanded})
			}
			if name, inHome := strings.CutPrefix(strings.TrimSpace(raw), "~/"); inHome && personal[name] != "" {
				cat.prefixes = append(cat.prefixes, prefixEntry{loc: loc, prefix: fspath.CanonicalPath(personal[name])})
			}
		}
		for _, glob := range loc.Names {
			if glob = strings.TrimSpace(glob); glob != "" {
				cat.names = append(cat.names, nameEntry{loc: loc, glob: glob})
			}
		}
	}
	// Longest prefix first, so the most specific statement about a path wins and
	// a card cites the entry that says the most.
	sort.SliceStable(cat.prefixes, func(i, j int) bool {
		a, b := cat.prefixes[i], cat.prefixes[j]
		if a.loc.ExistingFallback != b.loc.ExistingFallback {
			return !a.loc.ExistingFallback
		}
		return len(a.prefix) > len(b.prefix)
	})
	return cat, nil
}

// ProtectedPaths returns the already-expanded authoritative path prefixes
// declared on entries with protected: true (excluding basename globs).
func (c *Catalog) ProtectedPaths() []string {
	if c == nil || len(c.prefixes) == 0 {
		return nil
	}
	out := make([]string, 0, len(c.prefixes))
	for _, entry := range c.prefixes {
		if entry.loc.Protected && entry.prefix != "" {
			out = append(out, entry.prefix)
		}
	}
	return out
}

// PathsClosedToPrograms returns the expanded paths of the entries that stay
// closed to sandboxed programs while reading them would ask.
func (c *Catalog) PathsClosedToPrograms() []string {
	if c == nil {
		return nil
	}
	var out []string
	for _, entry := range c.prefixes {
		if entry.loc.ClosedToPrograms && !slices.Contains(out, entry.prefix) {
			out = append(out, entry.prefix)
		}
	}
	slices.Sort(out)
	return out
}

func (l Layer) read() ([]Location, error) {
	var files map[string][]byte
	var err error
	if l.bundled != "" {
		files, err = readBundled(l.bundled)
	} else if l.dir != "" {
		files, err = readDir(l.dir)
	}
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(files))
	for name := range files {
		paths = append(paths, name)
	}
	sort.Strings(paths)

	var out []Location
	for _, name := range paths {
		var parsed catalogFile
		if err := config.DecodeYAML(files[name], &parsed); err != nil {
			return nil, fmt.Errorf("sensitivepath: %s: %w", name, err)
		}
		if parsed.Version != catalogVersion {
			return nil, fmt.Errorf("sensitivepath: %s: catalog version %d is not supported (want %d)",
				name, parsed.Version, catalogVersion)
		}
		for _, loc := range parsed.Locations {
			loc.ID = strings.TrimSpace(loc.ID)
			loc.Title = strings.TrimSpace(loc.Title)
			if loc.ID == "" || loc.Title == "" {
				return nil, fmt.Errorf("sensitivepath: %s: every location needs an id and a title", name)
			}
			if !loc.Mode.valid() {
				return nil, fmt.Errorf("sensitivepath: %s: %s: mode must be read, write, or any", name, loc.ID)
			}
			trimmedPaths := make([]string, 0, len(loc.Paths))
			for _, raw := range loc.Paths {
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					trimmedPaths = append(trimmedPaths, trimmed)
				}
			}
			trimmedNames := make([]string, 0, len(loc.Names))
			for _, glob := range loc.Names {
				if trimmed := strings.TrimSpace(glob); trimmed != "" {
					trimmedNames = append(trimmedNames, trimmed)
				}
			}
			loc.Paths = trimmedPaths
			loc.Names = trimmedNames
			if len(loc.Paths) == 0 && len(loc.Names) == 0 && !loc.GitHooks {
				return nil, fmt.Errorf("sensitivepath: %s: %s: needs paths, names or git_hooks", name, loc.ID)
			}
			if loc.GitHooks && loc.Mode != ModeWrite {
				return nil, fmt.Errorf("sensitivepath: %s: %s: git_hooks applies only to writes", name, loc.ID)
			}
			if loc.ExistingFallback && (loc.Protected || len(loc.Names) != 0 || loc.Mode != ModeRead) {
				return nil, fmt.Errorf("sensitivepath: %s: %s: existing_fallback applies only to ordinary read paths", name, loc.ID)
			}
			if loc.ClosedToPrograms && (loc.Protected || loc.ExistingFallback || len(loc.Paths) == 0 || !loc.Mode.covers(ModeRead)) {
				return nil, fmt.Errorf("sensitivepath: %s: %s: closed_to_programs applies only to ordinary read paths", name, loc.ID)
			}
			out = append(out, loc)
		}
	}
	return out, nil
}

func readBundled(rel config.Rel) (map[string][]byte, error) {
	entries, err := config.List(rel)
	if err != nil {
		return nil, fmt.Errorf("sensitivepath: bundled catalog: %w", err)
	}
	out := map[string][]byte{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".yaml") {
			continue
		}
		raw, err := config.Read(rel.Join(name))
		if err != nil {
			return nil, fmt.Errorf("sensitivepath: %s: %w", name, err)
		}
		out[name] = raw
	}
	return out, nil
}

func readDir(dir string) (map[string][]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("sensitivepath: %s: %w", dir, err)
	}
	out := map[string][]byte{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		// #nosec G304 -- e.Name is a direct child returned by ReadDir.
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("sensitivepath: %s: %w", e.Name(), err)
		}
		out[e.Name()] = raw
	}
	return out, nil
}

// MatchCovering reports the nearest sensitive descendant of root.
func (c *Catalog) MatchCovering(root string, mode Mode) (Match, bool) {
	if c == nil {
		return Match{}, false
	}
	clean := fspath.CanonicalPath(root)
	if clean == "" || clean == "/" {
		return Match{}, false
	}
	for _, entry := range c.prefixes {
		if !entry.loc.Mode.covers(mode) {
			continue
		}
		if !confine.PathStrictlyUnder(entry.prefix, clean) {
			continue
		}
		if entry.loc.ExistingFallback && pathAbsent(entry.prefix) {
			continue
		}
		match := entry.match()
		match.Below = true
		return match, true
	}
	return Match{}, false
}

// Match reports the most specific path or name entry covering path.
func (c *Catalog) Match(path string, mode Mode) (Match, bool) {
	if c == nil {
		return Match{}, false
	}
	return c.MatchEntry(fspath.CanonicalPath(path), mode)
}

// MatchEntry is Match for the entry at a canonical path, whatever a link there
// points at.
func (c *Catalog) MatchEntry(clean string, mode Mode) (Match, bool) {
	if c == nil || clean == "" {
		return Match{}, false
	}
	match, ok := c.matchPlace(clean, mode)
	if ok && !match.fallback {
		return match, true
	}
	base := filepath.Base(clean)
	for _, entry := range c.names {
		if !entry.loc.Mode.covers(mode) {
			continue
		}
		if entry.matches(clean, base) {
			named := Match{
				ID: entry.loc.ID, Title: entry.loc.Title, Pattern: entry.glob, Protected: entry.loc.Protected,
				readName: mode == ModeRead, unlessPublic: entry.loc.UnlessPublic,
			}
			if named.SaysNothingOf(clean) {
				continue
			}
			return named, true
		}
	}
	if mode == ModeWrite && len(c.gitHooks) > 0 && gitrepo.RunsHooksFrom(clean) {
		loc := c.gitHooks[0]
		return Match{ID: loc.ID, Title: loc.Title, Pattern: clean, Protected: loc.Protected}, true
	}
	return match, ok
}

// MatchName reports the entry that speaks for showing a file's name and
// attributes: the place that holds the file, not what the file itself is. A
// relative path lies in the project, which no place speaks for.
func (c *Catalog) MatchName(path string, mode Mode) (Match, bool) {
	if c == nil || !filepath.IsAbs(path) {
		return Match{}, false
	}
	return c.matchPlace(fspath.CanonicalPath(filepath.Dir(path)), mode)
}

// matchPlace reports the most specific path entry covering a canonical path.
func (c *Catalog) matchPlace(clean string, mode Mode) (Match, bool) {
	for _, entry := range c.prefixes {
		if !entry.loc.Mode.covers(mode) || !confine.PathAtOrUnder(clean, entry.prefix) {
			continue
		}
		if !entry.loc.ExistingFallback {
			return entry.match(), true
		}
		if pathAbsent(clean) {
			break
		}
		return entry.match(), true
	}
	return Match{}, false
}

// matches reports whether the file at path carries the name. The example of a
// credential file holds no values.
func (e nameEntry) matches(path, base string) bool {
	return confine.GlobMatchesName(path, e.glob, base) && !protectedpath.IsCredentialTemplate(path)
}

func (e prefixEntry) match() Match {
	return Match{ID: e.loc.ID, Title: e.loc.Title, Pattern: e.prefix, Protected: e.loc.Protected, fallback: e.loc.ExistingFallback}
}

func pathAbsent(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

// ClassifyResolved checks the target and its sensitive descendants.
func (c *Catalog) ClassifyResolved(path string, mode Mode) (Match, bool) {
	match, ok := c.Match(path, mode)
	if !ok {
		return c.MatchCovering(path, mode)
	}
	if match.fallback {
		if descendant, ok := c.MatchCovering(path, mode); ok && !descendant.fallback {
			return descendant, true
		}
	}
	return match, true
}

// Locations returns the merged entries, for Settings and readiness.
func (c *Catalog) Locations() []Location {
	if c == nil {
		return nil
	}
	seen := map[string]struct{}{}
	out := []Location{}
	for _, e := range c.prefixes {
		if _, dup := seen[e.loc.ID]; !dup {
			seen[e.loc.ID] = struct{}{}
			out = append(out, e.loc)
		}
	}
	for _, e := range c.names {
		if _, dup := seen[e.loc.ID]; !dup {
			seen[e.loc.ID] = struct{}{}
			out = append(out, e.loc)
		}
	}
	for _, loc := range c.gitHooks {
		if _, dup := seen[loc.ID]; !dup {
			seen[loc.ID] = struct{}{}
			out = append(out, loc)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ProtectedPathRoots returns protected expanded prefixes.
// Basename rules require concrete path matching.
func (c *Catalog) ProtectedPathRoots(mode Mode) []string {
	if c == nil {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	for _, entry := range c.prefixes {
		if !entry.loc.Protected || !entry.loc.Mode.covers(mode) {
			continue
		}
		if _, duplicate := seen[entry.prefix]; duplicate {
			continue
		}
		seen[entry.prefix] = struct{}{}
		out = append(out, entry.prefix)
	}
	sort.Strings(out)
	return out
}

func expand(raw, home string) string {
	raw = strings.TrimSpace(raw)
	switch {
	case raw == "":
		return ""
	case raw == "~":
		return fspath.CanonicalPath(home)
	case strings.HasPrefix(raw, "~/"):
		return fspath.CanonicalPath(filepath.Join(home, raw[2:]))
	default:
		return fspath.CanonicalPath(raw)
	}
}

// Entries judges the entries of one directory without touching the filesystem.
type Entries struct {
	all   bool
	below []string
	names []nameEntry
}

// EntriesOf returns the judge for reads of what is in dir, a canonical path.
// Opened is the folder a person allowed for reading, or empty: a location that
// already covers opened was on the card, so it says nothing new about what is
// in it. ProtectedOnly leaves out the locations that attached folders suppress.
func (c *Catalog) EntriesOf(dir, opened string, protectedOnly bool) Entries {
	var out Entries
	if c == nil {
		return out
	}
	namesKnown := false
	for _, entry := range c.prefixes {
		if !entry.loc.Mode.covers(ModeRead) || protectedOnly && !entry.loc.Protected {
			continue
		}
		switch {
		case opened != "" && confine.PathAtOrUnder(opened, entry.prefix):
			// Inside a protected place, a file's name adds nothing.
			namesKnown = namesKnown || entry.loc.Protected
		case confine.PathAtOrUnder(dir, entry.prefix):
			out.all = true
		case confine.PathAtOrUnder(entry.prefix, dir):
			out.below = append(out.below, entry.prefix)
		}
	}
	if namesKnown {
		return out
	}
	for _, entry := range c.names {
		if entry.loc.Mode.covers(ModeRead) && (!protectedOnly || entry.loc.Protected) {
			out.names = append(out.names, entry)
		}
	}
	return out
}

// Match reports whether a location says something about the entry at path.
func (e Entries) Match(path string) bool {
	if e.all || slices.ContainsFunc(e.below, func(prefix string) bool { return confine.PathAtOrUnder(path, prefix) }) {
		return true
	}
	base := filepath.Base(path)
	return slices.ContainsFunc(e.names, func(entry nameEntry) bool { return entry.matches(path, base) })
}
