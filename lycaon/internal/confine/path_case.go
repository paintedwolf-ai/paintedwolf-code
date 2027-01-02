package confine

import (
	"cmp"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
)

// pathFoldCache memoizes case behavior by directory.
var pathFoldCache sync.Map // string -> bool

// nearestDirCache memoizes the deepest existing ancestor per input path. The
// fold answer is a volume property, so a cached ancestor answers identically;
// paths with no existing ancestor stay uncached so later creation re-walks.
var nearestDirCache sync.Map // string -> string

// FoldsCase reports whether path's filesystem folds filename case.
// Unknown behavior is treated as folded for protected paths.
func FoldsCase(path string) bool {
	if strings.TrimSpace(path) == "" {
		return true
	}
	p := filepath.Clean(path)
	if p == "" || p == "." {
		return true
	}
	if dir, ok := nearestDirCache.Load(p); ok {
		return foldsForDir(dir.(string))
	}
	dir := nearestExistingDir(p)
	if dir != "" {
		nearestDirCache.Store(p, dir)
	}
	return foldsForDir(dir)
}

func foldsForDir(dir string) bool {
	if dir == "" {
		return true
	}
	if cached, ok := pathFoldCache.Load(dir); ok {
		return cached.(bool)
	}
	folds := volumeFoldsCase(dir)
	pathFoldCache.Store(dir, folds)
	return folds
}

// PathEqual reports whether a and b name the same location.
func PathEqual(a, b string) bool {
	x, y := normalizeForCompare(a), normalizeForCompare(b)
	if x == "" || y == "" {
		return false
	}
	if x == y {
		return true
	}
	return FoldsCase(b) && fspath.FoldName(x) == fspath.FoldName(y)
}

// PathAtOrUnder reports whether path is root or sits inside it.
func PathAtOrUnder(path, root string) bool {
	p, r := normalizeForCompare(path), normalizeForCompare(root)
	if p == "" || r == "" {
		return false
	}
	_, ok := RelUnder(p, r)
	return ok
}

// RelUnder returns the slash path from root to path, or "." for root itself. It
// keeps path's spelling and compares the way root's filesystem does.
func RelUnder(path, root string) (string, bool) {
	p, r := filepath.ToSlash(filepath.Clean(path)), filepath.ToSlash(filepath.Clean(root))
	if atOrUnderExact(p, r) {
		return cmp.Or(strings.TrimPrefix(strings.TrimPrefix(p, r), "/"), "."), true
	}
	if !FoldsCase(root) {
		return "", false
	}
	below, above := strings.Split(p, "/"), strings.Split(r, "/")
	if len(below) < len(above) {
		return "", false
	}
	for i, name := range above {
		if fspath.FoldName(name) != fspath.FoldName(below[i]) {
			return "", false
		}
	}
	return cmp.Or(strings.Join(below[len(above):], "/"), "."), true
}

// PathStrictlyUnder reports whether path sits inside root without being root.
func PathStrictlyUnder(path, root string) bool {
	return PathAtOrUnder(path, root) && !PathEqual(path, root)
}

// NameContains applies the context filesystem's case behavior.
func NameContains(contextPath, haystack, needle string) bool {
	if strings.Contains(haystack, needle) {
		return true
	}
	if !FoldsCase(contextPath) {
		return false
	}
	return strings.Contains(fspath.FoldName(haystack), fspath.FoldName(needle))
}

// GlobMatchesName applies the context filesystem's case behavior.
func GlobMatchesName(contextPath, glob, base string) bool {
	if ok, err := filepath.Match(glob, base); err == nil && ok {
		return true
	}
	if !FoldsCase(contextPath) {
		return false
	}
	ok, err := filepath.Match(fspath.FoldName(glob), fspath.FoldName(base))
	return err == nil && ok
}

func atOrUnderExact(path, root string) bool {
	if path == root {
		return true
	}
	if root == "/" {
		return strings.HasPrefix(path, "/")
	}
	return len(path) > len(root) && path[len(root)] == '/' && strings.HasPrefix(path, root)
}

// normalizeForCompare cleans paths for identity checks without trimming edge whitespace.
func normalizeForCompare(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	clean := filepath.ToSlash(filepath.Clean(path))
	if clean == "." {
		return ""
	}
	if clean == "/" {
		return clean
	}
	return strings.TrimSuffix(clean, "/")
}

// nearestExistingDir returns the deepest existing ancestor.
func nearestExistingDir(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	p := filepath.Clean(path)
	if p == "" || p == "." {
		return ""
	}
	for {
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			return ""
		}
		p = parent
	}
}
