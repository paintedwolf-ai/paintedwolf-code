package settings

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// PathPatternCovers reports whether a pattern written in a project's rules or
// workflows covers target, a path in the folder root or an absolute one.
//
// `*` and `**` cover every path. A path covers itself and everything below it,
// and a glob covers the paths it matches. Both are read from root unless they
// are absolute. A pattern without a slash also covers files of that name in
// any folder.
func PathPatternCovers(root, pattern, target string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	slashed := filepath.ToSlash(pattern)
	hasSlash := strings.Contains(slashed, "/")
	pattern = path.Clean(slashed)
	if pattern == "*" || pattern == "**" || pattern == "/" {
		return true
	}
	if !hasSlash && pathglob.Match(pattern, path.Base(filepath.ToSlash(target))) {
		return true
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(root, target)
	}
	if patternCovers(root, pattern, target) {
		return true
	}
	// Folders and files may be spelled through links.
	return patternCovers(fspath.CanonicalPath(root), canonicalPattern(pattern), fspath.CanonicalPath(target))
}

func patternCovers(root, pattern, target string) bool {
	if path.IsAbs(pattern) {
		return filepath.IsAbs(target) && pathglob.Covers(pattern, target)
	}
	rel, err := filepath.Rel(root, target)
	return err == nil && pathglob.Covers(pattern, rel)
}

// canonicalPattern resolves the folders an absolute pattern names before its
// first wildcard.
func canonicalPattern(pattern string) string {
	if !path.IsAbs(pattern) {
		return pattern
	}
	literal, wild := pattern, ""
	if at := strings.IndexAny(pattern, "*?["); at >= 0 {
		slash := strings.LastIndexByte(pattern[:at], '/')
		literal, wild = pattern[:slash+1], pattern[slash+1:]
	}
	return path.Join(filepath.ToSlash(fspath.CanonicalPath(literal)), wild)
}
