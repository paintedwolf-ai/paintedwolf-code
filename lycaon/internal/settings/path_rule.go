package settings

import (
	"cmp"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// PathRule is a path pattern of a person's rule or a workflow, bound to the
// folders it holds in.
//
// `*` and `**` cover every file. A path covers itself and everything below it,
// and a glob covers the paths it matches. Both are read from the folder unless
// they are absolute or start with a folder's @label. A pattern without a slash
// covers every file and folder of that name, and what lies below such a folder.
type PathRule struct {
	// within limits the rule to the files of one folder; empty holds everywhere.
	within  string
	all     bool
	name    string
	anchors []pathAnchor
}

// pathAnchor is the pattern as it reads from one folder.
type pathAnchor struct {
	rootID   string
	rel, abs string
}

// PathRuleEverywhere binds pattern to every attached folder.
func PathRuleEverywhere(pattern string, folders []projectroot.RootRef) PathRule {
	return newPathRule(pattern, folders)
}

// PathRuleIn binds pattern to the files of one folder.
func PathRuleIn(pattern string, folder projectroot.RootRef) PathRule {
	rule := newPathRule(pattern, []projectroot.RootRef{folder})
	rule.within = folder.ID
	return rule
}

func newPathRule(pattern string, folders []projectroot.RootRef) PathRule {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return PathRule{}
	}
	slashed := filepath.ToSlash(pattern)
	hasSlash := strings.Contains(slashed, "/")
	pattern = path.Clean(slashed)
	if pattern == ".." || strings.HasPrefix(pattern, "../") {
		return PathRule{}
	}
	if !hasSlash && (pattern == "*" || pattern == "**") || pattern == "/" {
		return PathRule{all: true}
	}
	if path.IsAbs(pattern) {
		return PathRule{anchors: []pathAnchor{{abs: resolvePattern(pattern)}}}
	}
	if label, rest, _ := strings.Cut(pattern, "/"); strings.HasPrefix(label, "@") {
		for _, folder := range folders {
			if folder.Label != "" && strings.EqualFold(label[1:], folder.Label) {
				return PathRule{anchors: []pathAnchor{anchorIn(folder, path.Clean(rest))}}
			}
		}
	}
	var rule PathRule
	if !hasSlash {
		rule.name = pattern
	}
	// A place in no folder carries the session address the pattern may name.
	rule.anchors = append(rule.anchors, pathAnchor{rel: pattern})
	for _, folder := range folders {
		rule.anchors = append(rule.anchors, anchorIn(folder, pattern))
	}
	return rule
}

func anchorIn(folder projectroot.RootRef, pattern string) pathAnchor {
	return pathAnchor{rootID: folder.ID, rel: pattern, abs: resolvePattern(path.Join(filepath.ToSlash(folder.Path), pattern))}
}

// resolvePattern follows the links a pattern names before its first wildcard.
func resolvePattern(pattern string) string {
	literal, wild := pattern, ""
	if at := strings.IndexAny(pattern, "*?["); at >= 0 {
		slash := strings.LastIndexByte(pattern[:at], '/')
		literal, wild = pattern[:slash+1], pattern[slash+1:]
	}
	return path.Join(filepath.ToSlash(fspath.CanonicalPath(filepath.FromSlash(literal))), wild)
}

// anyFile is a name that only a wildcard matches.
const anyFile = "\x00any"

// Covers reports whether the rule covers the file at place. A folder is covered
// when every file put in it would be.
func (r PathRule) Covers(place projectroot.Place) bool {
	if !place.Folder {
		return r.coversFile(place)
	}
	if place.Rel != "" || place.Root.ID != "" {
		place.Rel = path.Join(place.Rel, anyFile)
	}
	place.Abs = path.Join(place.Abs, anyFile)
	return r.coversFile(place)
}

func (r PathRule) coversFile(place projectroot.Place) bool {
	if r.within != "" && place.Root.ID != r.within {
		return false
	}
	if r.all {
		return true
	}
	fold := func(s string) string {
		if place.FoldsCase {
			return fspath.FoldName(s)
		}
		return s
	}
	if r.name != "" {
		// A name holds at any depth, for what lies below it too. In a folder the
		// depth counts from there.
		names := strings.Split(cmp.Or(place.Rel, place.Abs), "/")
		if slices.ContainsFunc(names, func(name string) bool { return pathglob.Match(fold(r.name), fold(name)) }) {
			return true
		}
	}
	// `./*` and `./**` read from a folder, so they hold for nothing outside one.
	outside := place.Root.ID == "" && (place.Rel == "" || path.IsAbs(place.Rel) || strings.HasPrefix(place.Rel, "@"))
	for _, anchor := range r.anchors {
		if outside && (anchor.rel == "*" || anchor.rel == "**") && anchor.rootID == "" {
			continue
		}
		if anchor.rel != "" && anchor.rootID == place.Root.ID && pathglob.Covers(fold(anchor.rel), fold(place.Rel)) {
			return true
		}
		if anchor.abs != "" && pathglob.Covers(fold(anchor.abs), fold(place.Abs)) {
			return true
		}
	}
	return false
}
