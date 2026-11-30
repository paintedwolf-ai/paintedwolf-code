package confine

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
)

// readOnlyScratchRoot checks the host-selected session directory. Within the
// state tree, canonicalization must retain the assigned name and scratch parent.
func readOnlyScratchRoot(path string) (string, error) {
	path = filepath.Clean(path)
	resolved := fspath.CanonicalPath(path)
	if !filepath.IsAbs(resolved) {
		return "", &WriteRootRefusalError{Path: path, Code: WriteRootCodeNotAbsolute}
	}
	state, err := configdir.Root()
	if err != nil {
		return "", err
	}
	canonicalState := fspath.CanonicalPath(state)
	expected := enginepaths.SessionScratchUnder(canonicalState, filepath.Base(path))
	// The root itself can have a platform alias. Compare the suffix below the
	// configured root before resolving the scratch parent or the session folder.
	for _, base := range []string{state, canonicalState} {
		if rel, e := filepath.Rel(base, path); e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if path != enginepaths.SessionScratchUnder(base, filepath.Base(path)) || resolved != expected {
				return "", &WriteRootRefusalError{Path: path, Code: WriteRootCodeControlPlane}
			}
			return resolved, nil
		}
	}
	// A non-state host workspace is subject to ordinary root validation. Do
	// not turn an external alias back into a protected session directory.
	if denied, code := AttachedWriteRootRefused(resolved); denied {
		return "", &WriteRootRefusalError{Path: path, Code: code}
	}
	if resolved != filepath.Join(fspath.CanonicalPath(filepath.Dir(path)), filepath.Base(path)) {
		return "", &WriteRootRefusalError{Path: path, Code: WriteRootCodeControlPlane}
	}
	return resolved, nil
}
