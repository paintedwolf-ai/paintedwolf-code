package archlint

import (
	"go/token"
	"path/filepath"
)

// Root is a module root normalized to its canonical path when it exists.
// Module membership checks and relative finding positions both derive from it.
type Root struct {
	path string
}

// OpenRoot resolves dir to an absolute path, evaluating symlinks when dir exists.
func OpenRoot(dir string) (Root, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Root{}, err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return Root{path: abs}, nil
}

// Path returns the normalized root directory path.
func (r Root) Path() string { return r.path }

// Rel reports whether filename lies strictly within r and returns its path
// relative to r. Ordinary paths under r take the lexical fast path without
// touching the filesystem; symlink aliases are resolved only on miss.
func (r Root) Rel(filename string) (string, bool) {
	if filename == "" {
		return "", false
	}
	if rel, ok := localRel(r.path, filename); ok {
		return rel, true
	}
	if !filepath.IsAbs(filename) {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(filename)
	if err != nil {
		return "", false
	}
	return localRel(r.path, resolved)
}

// Pos formats pos with a root-relative filename when it belongs to r,
// leaving external, missing, and synthetic positions unchanged.
func (r Root) Pos(pos token.Position) string {
	if rel, ok := r.Rel(pos.Filename); ok {
		pos.Filename = rel
	}
	return pos.String()
}

func localRel(root, filename string) (string, bool) {
	rel, err := filepath.Rel(root, filename)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
}
