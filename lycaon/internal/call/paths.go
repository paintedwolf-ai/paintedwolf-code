package call

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/sandbox"
)

// NormalizeRelativePath returns a clean repo-relative path or error when invalid.
func NormalizeRelativePath(raw string) (string, error) {
	if raw == "" {
		return "", ErrPathEscape
	}
	rel := filepath.ToSlash(filepath.Clean(raw))
	if rel == "." || sandbox.HasParentTraversal(rel) || filepath.IsAbs(rel) {
		return "", ErrPathEscape
	}
	return rel, nil
}
