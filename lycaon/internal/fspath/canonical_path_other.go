//go:build !darwin && !linux

package fspath

import "path/filepath"

// canonicalizeExisting resolves the symlink chain.
func canonicalizeExisting(path string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(path)
	return resolved, err == nil
}

// NamesIgnoreCase is unknown here, so names that differ only in case count as one.
const NamesIgnoreCase = true
