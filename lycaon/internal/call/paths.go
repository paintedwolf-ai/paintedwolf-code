package call

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/sandbox"
)

// NormalizeRelativePath returns a clean repo-relative path or empty when invalid.
func NormalizeRelativePath(raw string) (string, error) {
	if raw == "" || strings.IndexByte(raw, 0) >= 0 {
		return "", ErrPathEscape
	}
	rel := filepath.ToSlash(filepath.Clean(raw))
	if rel == "." || sandbox.HasParentTraversal(rel) || filepath.IsAbs(rel) {
		return "", ErrPathEscape
	}
	return rel, nil
}
