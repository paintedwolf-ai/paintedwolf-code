// Package fspath resolves filesystem path identity.
package fspath

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// CanonicalPath resolves aliases while preserving a missing path tail.
// It returns empty when link resolution exceeds its bound.
func CanonicalPath(path string) string {
	if path == "" {
		return ""
	}
	cleaned := filepath.Clean(path)
	// Relative paths retain their relative identity.
	if !filepath.IsAbs(cleaned) {
		return compareForm(cleaned)
	}
	var missing []string
	cur := cleaned
	links := 0
	for {
		if resolved, ok := canonicalizeExisting(cur); ok {
			out := resolved
			for i := len(missing) - 1; i >= 0; i-- {
				out = filepath.Join(out, missing[i])
			}
			return compareForm(out)
		}
		// Resolve dangling links before appending the missing tail. A relative
		// target is read from the directory the link is in, not its spelling.
		if target, err := os.Readlink(cur); err == nil {
			links++
			if links > 40 {
				return ""
			}
			if !filepath.IsAbs(target) {
				parent, ok := canonicalizeExisting(filepath.Dir(cur))
				if !ok {
					return ""
				}
				target = filepath.Join(parent, target)
			}
			cur = filepath.Clean(target)
			continue
		}
		dir := filepath.Dir(cur)
		base := filepath.Base(cur)
		if dir == cur {
			return compareForm(cleaned)
		}
		missing = append(missing, base)
		cur = dir
	}
}

// CanonicalExistingPath resolves an existing absolute path. It does not
// preserve a missing tail or accept a dangling link.
func CanonicalExistingPath(path string) (string, bool) {
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "", false
	}
	resolved, ok := canonicalizeExisting(filepath.Clean(path))
	if !ok {
		return "", false
	}
	return compareForm(resolved), true
}

// CanonicalPathOrMissing is CanonicalPath for a decision that must not outlive a
// failed resolution: only a missing name is preserved. Anything else that stops
// resolution, such as a denied or non-directory component, refuses.
func CanonicalPathOrMissing(path string) (string, bool) {
	return canonicalPathOrMissingWith(path, os.Stat, filepath.EvalSymlinks)
}

func canonicalPathOrMissingWith(
	path string,
	statFn func(string) (fs.FileInfo, error),
	evalFn func(string) (string, error),
) (string, bool) {
	if path == "" || strings.ContainsRune(path, 0) {
		return "", false
	}
	if _, err := statFn(path); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return "", false
		}
		return canonicalMissingPath(path)
	}
	resolved, err := evalFn(path)
	if err == nil {
		out := CanonicalPath(resolved)
		return out, out != ""
	}
	if errors.Is(err, fs.ErrNotExist) {
		return canonicalMissingPath(path)
	}
	return "", false
}

func canonicalMissingPath(path string) (string, bool) {
	if filepath.IsAbs(path) && hasDotDotSegment(path) {
		return canonicalAbsOrMissingWithDotDot(path)
	}
	resolved := CanonicalPath(path)
	return resolved, resolved != ""
}

func hasDotDotSegment(path string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(path), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// canonicalAbsOrMissingWithDotDot resolves an absolute path containing ".."
// segments left-to-right so symlinks are expanded before ".." is applied.
func canonicalAbsOrMissingWithDotDot(path string) (string, bool) {
	vol := filepath.VolumeName(path)
	rest := filepath.ToSlash(path[len(vol):])
	cur := vol + "/"
	var missing []string
	queue := strings.Split(rest, "/")
	links := 0
	for len(queue) > 0 {
		seg := queue[0]
		queue = queue[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(missing) > 0 {
				missing = missing[:len(missing)-1]
				continue
			}
			info, err := os.Stat(cur)
			if err != nil || !info.IsDir() {
				return "", false
			}
			cur = filepath.Dir(cur)
			continue
		}
		if len(missing) > 0 {
			missing = append(missing, seg)
			continue
		}
		next := filepath.Join(cur, seg)
		if resolved, ok := canonicalizeExisting(next); ok {
			cur = resolved
			continue
		}
		if target, err := os.Readlink(next); err == nil {
			links++
			if links > 40 {
				return "", false
			}
			targetVol := filepath.VolumeName(target)
			targetSegs := strings.Split(filepath.ToSlash(target[len(targetVol):]), "/")
			if filepath.IsAbs(target) {
				cur = targetVol + "/"
			}
			queue = append(targetSegs, queue...)
			continue
		}
		if _, err := os.Lstat(next); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return "", false
		}
		missing = append(missing, seg)
	}
	out := cur
	for _, seg := range missing {
		out = filepath.Join(out, seg)
	}
	return compareForm(out), true
}

// compareForm normalizes separators without trimming the root.
func compareForm(path string) string {
	path = filepath.ToSlash(filepath.Clean(path))
	if path == "/" {
		return path
	}
	return strings.TrimSuffix(path, "/")
}
