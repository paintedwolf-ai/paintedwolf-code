// Package sensitivepath loads filesystem locations that require review.
package sensitivepath

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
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
	// Protected entries ask even inside attached roots.
	Protected bool `yaml:"protected"`
	// ExistingFallback applies to existing paths after specific path and name rules.
	ExistingFallback bool `yaml:"existing_fallback"`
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
	fallback  bool
}

// Catalog is the merged, home-expanded location set.
type Catalog struct {
	prefixes []prefixEntry
	names    []nameEntry
}

type prefixEntry struct {
	loc    Location
	prefix string
}

type nameEntry struct {
	loc  Location
	glob string
}

// Layer is the bundled catalog or one overlay file.
type Layer struct {
	bundled config.Rel
	file    string
	data    []byte
}

// Bundled is the stock catalog compiled into the binary.
func Bundled() Layer { return Layer{bundled: config.AskTriggerPathsDir} }

// File is one overlay file with its name.
func File(name string, data []byte) Layer { return Layer{file: name, data: data} }

// LoadForDevice merges the person's own files into the bundled catalog.
func LoadForDevice(files *securityoverlay.DeviceFiles) (*Catalog, error) {
	layers := []Layer{Bundled()}
	catalog, err := Load(layers...)
	if err != nil {
		return nil, err
	}
	files.ReadFolder(securityoverlay.SensitiveLocations, func(name string, data []byte) error {
		next := append(slices.Clone(layers), File(name, data))
		merged, err := Load(next...)
		if err == nil {
			layers, catalog = next, merged
		}
		return err
	})
	return catalog, nil
}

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
		return nil, fmt.Errorf("sensitivepath: %w", securityoverlay.AtCollision(err, "locations"))
	}

	cat := &Catalog{}
	for _, loc := range merged {
		for _, raw := range loc.Paths {
			if expanded := expand(raw, home); expanded != "" {
				cat.prefixes = append(cat.prefixes, prefixEntry{loc: loc, prefix: expanded})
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

func (l Layer) read() ([]Location, error) {
	files := map[string][]byte{l.file: l.data}
	if l.bundled != "" {
		var err error
		if files, err = readBundled(l.bundled); err != nil {
			return nil, err
		}
	}
	var out []Location
	for _, name := range slices.Sorted(maps.Keys(files)) {
		locations, err := parseLocations(files[name])
		if err != nil {
			return nil, fmt.Errorf("sensitivepath: %s: %w", name, err)
		}
		out = append(out, locations...)
	}
	return out, nil
}

func parseLocations(data []byte) ([]Location, error) {
	var parsed catalogFile
	if err := config.DecodeYAML(data, &parsed); err != nil {
		return nil, err
	}
	if parsed.Version != catalogVersion {
		return nil, &securityoverlay.EntryError{At: []any{"version"},
			Err: fmt.Errorf("catalog version %d is not supported (want %d)", parsed.Version, catalogVersion)}
	}
	for i := range parsed.Locations {
		loc := &parsed.Locations[i]
		loc.ID, loc.Title = strings.TrimSpace(loc.ID), strings.TrimSpace(loc.Title)
		if err := loc.validate(); err != nil {
			return nil, &securityoverlay.EntryError{At: []any{"locations", i}, Err: err}
		}
	}
	return parsed.Locations, nil
}

func (l Location) validate() error {
	switch {
	case l.ID == "" || l.Title == "":
		return errors.New("every location needs an id and a title")
	case !l.Mode.valid():
		return fmt.Errorf("%s: mode must be read, write, or any", l.ID)
	case len(l.Paths) == 0 && len(l.Names) == 0:
		return fmt.Errorf("%s: needs paths or names", l.ID)
	case l.ExistingFallback && (l.Protected || len(l.Names) != 0 || l.Mode != ModeRead):
		return fmt.Errorf("%s: existing_fallback applies only to ordinary read paths", l.ID)
	}
	return nil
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
		return entry.match(), true
	}
	return Match{}, false
}

// Match reports the most specific path or name entry covering path.
func (c *Catalog) Match(path string, mode Mode) (Match, bool) {
	if c == nil {
		return Match{}, false
	}
	clean := fspath.CanonicalPath(path)
	if clean == "" {
		return Match{}, false
	}
	var fallback Match
	for _, entry := range c.prefixes {
		if !entry.loc.Mode.covers(mode) || !confine.PathAtOrUnder(clean, entry.prefix) {
			continue
		}
		if !entry.loc.ExistingFallback {
			return entry.match(), true
		}
		if !pathAbsent(clean) {
			fallback = entry.match()
		}
		break
	}
	base := filepath.Base(clean)
	for _, entry := range c.names {
		if !entry.loc.Mode.covers(mode) {
			continue
		}
		if confine.GlobMatchesName(clean, entry.glob, base) {
			return Match{ID: entry.loc.ID, Title: entry.loc.Title, Pattern: entry.glob, Protected: entry.loc.Protected}, true
		}
	}
	return fallback, fallback.ID != ""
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
