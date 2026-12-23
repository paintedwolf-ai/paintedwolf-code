package projectroot

import (
	"path/filepath"
	"slices"
	"strings"
)

// BindRecordedPath resolves a path another component recorded to the one root
// that holds it. An absolute path binds to its most specific root and an
// @label path to that root. A plain relative path names no root: bare is true,
// rel is its clean form, and the caller knows whose it is. A path that escapes,
// is ambiguous, or names no file returns nothing.
func BindRecordedPath(roots []RootRef, raw string) (rootID, rel string, bare bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.Contains(raw, "\x00") {
		return "", "", false
	}
	if filepath.IsAbs(raw) {
		root, rel, ok := MatchRoot(roots, raw)
		if !ok || !namesFile(root.ID, rel) || sharesDepth(roots, root.ID, raw, rel) {
			return "", "", false
		}
		return root.ID, rel, false
	}
	slash := filepath.ToSlash(raw)
	if strings.HasPrefix(slash, "@") {
		root, rel, ok := ParseBaselinePath(roots, raw)
		if !ok || !namesFile(root.ID, rel) {
			return "", "", false
		}
		return root.ID, rel, false
	}
	clean := filepath.ToSlash(filepath.Clean(slash))
	if clean == "." || !baselineRelSafe(clean) {
		return "", "", false
	}
	return "", clean, true
}

func namesFile(rootID, rel string) bool {
	return strings.TrimSpace(rootID) != "" && rel != "" && rel != "."
}

// sharesDepth reports whether a second root holds abs exactly as deep as rootID.
func sharesDepth(roots []RootRef, rootID, abs, rel string) bool {
	return slices.ContainsFunc(roots, func(other RootRef) bool {
		if other.ID == rootID {
			return false
		}
		_, otherRel, ok := MatchRoot([]RootRef{other}, abs)
		return ok && len(otherRel) == len(rel)
	})
}
