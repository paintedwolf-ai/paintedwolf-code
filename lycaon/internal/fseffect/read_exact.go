package fseffect

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// exactReadRelative validates representation without collapsing components.
// The contained descriptor walk handles dot/dotdot after resolving symlinks.
func exactReadRelative(rel string) (string, error) {
	if rel == "" {
		return ".", nil
	}
	if filepath.IsAbs(rel) || strings.IndexByte(rel, 0) >= 0 {
		return "", fmt.Errorf("%w: exact relative read required", ErrInvalidPath)
	}
	return rel, nil
}

// OpenReadChild opens one name under a held directory without following a link.
// A rename may change which version is opened, so inspect only the returned file.
func OpenReadChild(parent *os.Root, name string) (*os.File, error) {
	if name == "." || !filepath.IsLocal(name) || strings.ContainsAny(name, `/\`) {
		return nil, ErrInvalidPath
	}
	dir, err := parent.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return openReadChild(dir, name)
}
