// Package pathgrant defines canonical path identity and coverage matching for
// filesystem access grants.
package pathgrant

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
)

// Access is the filesystem operation class a path grant permits.
type Access string

const (
	// AccessRead permits reading the covered path(s).
	AccessRead Access = "read"
	// AccessWrite permits writing and reading the covered path(s).
	AccessWrite Access = "write"
)

// Valid reports whether a is a recognized access level.
func (a Access) Valid() bool {
	return a == AccessRead || a == AccessWrite
}

// Permits reports whether holding a satisfies a request for want.
// Write access implies read access.
func (a Access) Permits(want Access) bool {
	if !want.Valid() {
		return false
	}
	return a == AccessWrite || a == want
}

// Path is the canonical subject of one filesystem access grant.
type Path struct {
	Path   string `json:"path" yaml:"path"`
	Access Access `json:"access" yaml:"access"`
	Tree   bool   `json:"tree" yaml:"tree"`
	// Rules are the patterns of the person's ask rules that the card for this
	// grant named. A rule that is not among them, such as a newer one, still asks.
	Rules []string `json:"rules,omitempty,omitzero" yaml:"rules,omitempty"`
}

// Answers reports whether the card for the grant named every one of rules.
func (p Path) Answers(rules []string) bool {
	return !slices.ContainsFunc(rules, func(rule string) bool { return !slices.Contains(p.Rules, rule) })
}

// Equal reports two grants of the same access, named for the same rules.
func (p Path) Equal(other Path) bool {
	return p.Path == other.Path && p.Access == other.Access && p.Tree == other.Tree && slices.Equal(p.Rules, other.Rules)
}

// Canonical reduces an absolute path (or ~/... home-relative path) to its
// canonical spelling by resolving the deepest existing ancestor through
// symlinks and preserving any missing suffix components.
// Non-absolute, empty, or unresolvable paths return "".
func Canonical(path string) string {
	path = absoluteSpelling(path)
	if path == "" {
		return ""
	}
	resolved, ok := fspath.CanonicalPathOrMissing(path)
	if !ok {
		return ""
	}
	return resolved
}

// NamedLink returns the physical path of the link that spelled names when it
// leads to the canonical path target. It is empty when spelled names the file
// itself, in whatever spelling.
func NamedLink(spelled, target string) string {
	spelled = absoluteSpelling(spelled)
	if spelled == "" || target == "" {
		return ""
	}
	if named := strings.TrimRight(spelled, string(filepath.Separator)); named != "" {
		spelled = named
	}
	if entry := fspath.EntryPath(spelled); !confine.PathEqual(entry, target) {
		return entry
	}
	return ""
}

// LeadsOutside returns the physical path that abs reaches when it is spelled
// inside one of roots and a link on the way leaves all of them, else "". A
// change of the link itself stays where the link is.
func LeadsOutside(abs string, roots []string, write bool) string {
	within := func(path string) bool {
		return path == "" || slices.ContainsFunc(roots, func(root string) bool {
			return confine.PathAtOrUnder(path, root) || confine.PathAtOrUnder(path, Canonical(root))
		})
	}
	if !filepath.IsAbs(abs) || !within(abs) || write && within(Canonical(filepath.Dir(filepath.Clean(abs)))) {
		return ""
	}
	if reached := Canonical(abs); !within(reached) {
		return reached
	}
	return ""
}

// absoluteSpelling expands a home-relative path. It returns "" for a path that
// is not absolute.
func absoluteSpelling(path string) string {
	if strings.TrimSpace(path) == "" || strings.ContainsRune(path, 0) {
		return ""
	}
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~"+string(filepath.Separator)) {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return ""
		}
		if path == "~" {
			path = home
		} else {
			path = strings.TrimRight(home, string(filepath.Separator)) + string(filepath.Separator) + path[2:]
		}
	}
	if !filepath.IsAbs(path) {
		return ""
	}
	return path
}

// Covers reports whether grant permits access to target. Both grant.Path and
// target are canonicalised before comparison. A file grant (Tree=false) matches
// with confine.PathEqual; a tree grant (Tree=true) matches with
// confine.PathAtOrUnder; write access covers reads. Case sensitivity follows
// the volume through confine.
func Covers(grant Path, target string, access Access) bool {
	if !grant.Access.Permits(access) {
		return false
	}
	return CoversCanonicalTarget(grant, Canonical(target), access)
}

// CoversCanonicalTarget is Covers for callers that already canonicalised
// target once via Canonical(target) before iterating over a set of grants.
// grant.Path is still canonicalised so grants stored before UA03 match.
func CoversCanonicalTarget(grant Path, canonicalTarget string, access Access) bool {
	if !grant.Access.Permits(access) || canonicalTarget == "" {
		return false
	}
	grantPath := Canonical(grant.Path)
	if grantPath == "" {
		return false
	}
	if grant.Tree {
		return confine.PathAtOrUnder(canonicalTarget, grantPath)
	}
	return confine.PathEqual(canonicalTarget, grantPath)
}
