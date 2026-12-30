package fspath

import (
	"path/filepath"
	"strings"
)

// RootMatcher matches paths that equal or lie beneath a normalized root
// directory, including its canonical alias resolved at construction time.
// Contains performs pure in-memory string comparison with no filesystem I/O
// and preserves significant whitespace bytes in directory names.
type RootMatcher struct {
	roots []string
}

// NewRootMatcher resolves root and its canonical alias once outside caller locks.
func NewRootMatcher(root string) RootMatcher {
	if root == "" {
		return RootMatcher{}
	}
	clean := filepath.Clean(root)
	if clean == "." {
		return RootMatcher{}
	}
	first := compareForm(clean)
	roots := []string{first}
	if canonical := CanonicalPath(clean); canonical != "" && canonical != first {
		roots = append(roots, canonical)
	}
	return RootMatcher{roots: roots}
}

// Empty reports whether the matcher has no valid root to match.
func (m RootMatcher) Empty() bool {
	return len(m.roots) == 0
}

// Contains reports whether any non-empty candidate equals or lies beneath one
// of the matcher's normalized roots on a strict path-separator boundary.
func (m RootMatcher) Contains(candidates ...string) bool {
	if len(m.roots) == 0 {
		return false
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		clean := filepath.Clean(candidate)
		if clean == "." {
			continue
		}
		cand := compareForm(clean)
		for _, root := range m.roots {
			if pathWithinRoot(cand, root) {
				return true
			}
		}
	}
	return false
}

func pathWithinRoot(candidate, root string) bool {
	candidate, root = filepath.ToSlash(candidate), filepath.ToSlash(root)
	if candidate == root {
		return true
	}
	if strings.HasSuffix(root, "/") {
		return strings.HasPrefix(candidate, root)
	}
	return strings.HasPrefix(candidate, root+"/")
}
