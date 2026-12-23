package validation

import (
	"path/filepath"
	"strings"
)

// ProjectRelativePath cleans a path a workflow names relative to its project
// and reports whether it stays inside the project without naming the project
// itself.
func ProjectRelativePath(rel string) (string, bool) {
	rel = strings.TrimSpace(rel)
	if rel == "" || filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") {
		return "", false
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || !filepath.IsLocal(clean) {
		return "", false
	}
	return clean, true
}
